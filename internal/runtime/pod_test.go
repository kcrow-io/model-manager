package runtime

import (
	"strings"
	"testing"

	api "github.com/kcrow-io/model-manager/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
)

func TestReservedArgs(t *testing.T) {
	for _, args := range [][]string{{"--port=9000"}, {"--tensor_parallel_size", "2"}, {"-tp", "2"}, {"--", "replacement"}, {"replacement"}, {"--no-trust-remote-code"}, {"--config=x"}, {"--host", "localhost"}, {"--revision=remote"}, {"--allowed_local_media_path=/"}, {"--download-dir=/tmp"}, {"--model-loader-extra-config={}"}, {"--tool-parser-plugin=bad.py"}, {"--no-trust-rem"}, {"--por=9000"}} {
		if ValidateExtraArgs(args) == nil {
			t.Errorf("accepted %v", args)
		}
	}
	if err := ValidateExtraArgs([]string{"--dtype", "bfloat16", "--enforce-eager", "--seed=42"}); err != nil {
		t.Fatal(err)
	}
}

func fixtureSpec() (api.ModelDeploySpec, api.ResolvedRuntime) {
	size := resource.MustParse("1Gi")
	return api.ModelDeploySpec{Runtime: api.RuntimeSpec{Engine: "vllm", Image: "ignored:tag"}, Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"vendor.test/gpu": resource.MustParse("2")}}, Scheduling: &api.SchedulingSpec{NodeSelector: map[string]string{"device": "custom"}}, SharedMemorySize: &size, Serving: api.ServingSpec{ServedModelName: "model"}}, api.ResolvedRuntime{ImageDigest: "example/engine@sha256:" + strings.Repeat("a", 64), ArtifactDigest: "sha256:artifact"}
}

func TestBuildPodAndRevision(t *testing.T) {
	spec, resolved := fixtureSpec()
	pod, err := BuildPodSpec(spec, resolved, "artifact-pvc")
	if err != nil {
		t.Fatal(err)
	}
	c := pod.Containers[0]
	if c.VolumeMounts[0].ReadOnly != true || c.StartupProbe == nil || c.ReadinessProbe == nil || c.LivenessProbe != nil {
		t.Fatal("mount/probe contract lost")
	}
	gpu := c.Resources.Limits["vendor.test/gpu"]
	if gpu.Cmp(resource.MustParse("2")) != 0 || pod.NodeSelector["device"] != "custom" {
		t.Fatal("native constraints lost")
	}
	if err := SetModelEntry(&pod, "sub/model"); err != nil {
		t.Fatal(err)
	}
	if pod.Containers[0].VolumeMounts[0].SubPath != "artifact/sub/model" {
		t.Fatal("wrong model entry")
	}
	if SetModelEntry(&pod, "../outside") == nil {
		t.Fatal("accepted traversal")
	}
	pod.NodeSelector["device"] = "changed"
	if spec.Scheduling.NodeSelector["device"] != "custom" {
		t.Fatal("aliased input")
	}
	a, _ := Revision(spec, resolved)
	if len(a) != 40 || len(validation.IsValidLabelValue(a)) != 0 {
		t.Fatalf("revision is not a bounded valid label: %q", a)
	}
	spec.Suspend = true
	spec.Runtime.RefreshNonce = "refresh"
	b, _ := Revision(spec, resolved)
	if a != b {
		t.Fatal("operational knobs changed revision")
	}
	resolved.ConfigSources = []api.ConfigSourceIdentity{{Ref: corev1.ObjectReference{ResourceVersion: "new-version"}}}
	resolved.Snapshots = []api.SnapshotReference{{Ref: corev1.ObjectReference{Name: "new-snapshot"}}}
	b, _ = Revision(spec, resolved)
	if a != b {
		t.Fatal("provenance changed content revision")
	}
	spec.Runtime.TrustRemoteCode = true
	b, _ = Revision(spec, resolved)
	if a == b {
		t.Fatal("runtime change did not change revision")
	}
	spec.Environment = []corev1.EnvVar{{Name: "HF_HUB_OFFLINE", Value: "0"}}
	if _, err := BuildPodSpec(spec, resolved, "pvc"); err == nil {
		t.Fatal("accepted reserved environment")
	}
}

func TestEngineAndConfig(t *testing.T) {
	spec, resolved := fixtureSpec()
	spec.Runtime.Engine = "vllm-omni"
	cmd, _, err := Command(spec)
	if err != nil || !strings.Contains(strings.Join(cmd, " "), "--omni") {
		t.Fatal("omni entrypoint missing")
	}
	spec.Runtime.ConfigFiles = []api.ConfigFile{{ConfigMapRef: api.LocalObjectReference{Name: "mutable"}, Key: "settings", MountPath: "/etc/engine/settings.json"}}
	if _, err := BuildPodSpec(spec, resolved, "pvc"); err == nil {
		t.Fatal("allowed mutable config without snapshot")
	}
	resolved.Snapshots = []api.SnapshotReference{{Ref: corev1.ObjectReference{Name: "immutable"}, Digest: "digest"}}
	pod, err := BuildPodSpec(spec, resolved, "pvc")
	if err != nil {
		t.Fatal(err)
	}
	if pod.Volumes[2].ConfigMap.Name != "immutable" {
		t.Fatal("mounted mutable ConfigMap")
	}
	for _, mount := range []string{"/model/override", "/control/launcher", "/var/run/secrets/token", "/usr/local/bin/vllm", "/proc/self/mem", "/config/plugin.py", "/usr/local/lib/python3.12/site-packages/boot.pth", "/usr/local/lib/python3.12/site-packages/plugin.pyc", "/config/plugin.pyo", "/config/plugin.so.1", "/etc/ld.so.preload", "/dev/shm", "/"} {
		spec.Runtime.ConfigFiles[0].MountPath = mount
		if _, err := BuildPodSpec(spec, resolved, "pvc"); err == nil {
			t.Errorf("allowed reserved config overlay %s", mount)
		}
	}
}
