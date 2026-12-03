package runtime

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"strconv"
	"strings"

	api "github.com/kcrow-io/model-manager/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const (
	EnginePort     int32 = 8000
	EnginePortName       = "http"
	ModelMountPath       = "/model"
)

// ValidateExtraArgs reserves every spelling of manager-owned arguments. Positional
// arguments and short aliases are forbidden because they can replace the model.
func ValidateExtraArgs(args []string) error {
	reserved := map[string]bool{}
	for _, k := range []string{"revision", "code-revision", "tokenizer", "tokenizer-revision", "tokenizer-mode", "download-dir", "download-ignore-patterns", "allowed-local-media-path", "allowed-media-domains", "model-loader-extra-config", "load-format", "pt-load-map-location", "config-format", "hf-config-path", "hf-overrides", "hf-token", "worker-cls", "worker-extension-cls", "model-impl", "io-processor-plugin", "logits-processor", "logits-processors", "middleware", "chat-template", "chat-template-content-format", "tool-parser-plugin", "reasoning-parser-plugin", "prompt-adapter", "enable-prompt-adapter", "lora-modules", "enable-lora", "lora-resolver-cache-dir", "kv-transfer-config", "ec-transfer-config", "omni", "model", "served-model-name", "host", "port", "api-server-count", "uds", "config", "trust-remote-code", "tensor-parallel-size", "pipeline-parallel-size", "data-parallel-size", "data-parallel-address", "data-parallel-rpc-port", "headless", "grpc", "ssl-keyfile", "ssl-certfile", "api-key", "root-path", "max-model-len", "max-num-seqs", "gpu-memory-utilization"} {
		reserved[k] = true
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "--") || a == "--" {
			return fmt.Errorf("extra argument %q must be a long option", a)
		}
		name, _, inline := strings.Cut(strings.TrimPrefix(a, "--"), "=")
		name = strings.ReplaceAll(strings.ToLower(name), "_", "-")
		// argparse accepts unambiguous long-option abbreviations; reject reserved prefixes too.
		conflict := reserved[name] || strings.HasPrefix(name, "no-") && reserved[strings.TrimPrefix(name, "no-")]
		for key := range reserved {
			if strings.HasPrefix(key, name) || strings.HasPrefix(name, "no-") && strings.HasPrefix(key, strings.TrimPrefix(name, "no-")) {
				conflict = true
			}
		}
		if name == "" || strings.ContainsAny(name, " \t\r\n") || conflict {
			return fmt.Errorf("reserved or invalid engine argument %q", a)
		}
		if !inline && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			i++
		}
	}
	return nil
}

// Command returns a fixed engine entrypoint, never a user-supplied command.
func Command(spec api.ModelDeploySpec) ([]string, []string, error) {
	if err := ValidateExtraArgs(spec.Runtime.ExtraArgs); err != nil {
		return nil, nil, err
	}
	var command []string
	switch spec.Runtime.Engine {
	case "vllm":
		command = []string{"vllm", "serve", ModelMountPath}
	case "vllm-omni":
		command = []string{"vllm", "serve", ModelMountPath, "--omni"}
	default:
		return nil, nil, fmt.Errorf("unsupported engine %q", spec.Runtime.Engine)
	}
	args := []string{"--host", "0.0.0.0", "--port", strconv.Itoa(int(EnginePort)), "--served-model-name", spec.Serving.ServedModelName}
	if spec.Runtime.TrustRemoteCode {
		args = append(args, "--trust-remote-code")
	}
	if p := spec.Runtime.Parallelism; p != nil && p.Tensor > 0 {
		args = append(args, "--tensor-parallel-size", strconv.Itoa(int(p.Tensor)))
	}
	if o := spec.Serving.EngineOptions; o != nil {
		if o.MaxModelLength != nil {
			args = append(args, "--max-model-len", strconv.FormatInt(*o.MaxModelLength, 10))
		}
		if o.MaxSequences != nil {
			args = append(args, "--max-num-seqs", strconv.Itoa(int(*o.MaxSequences)))
		}
		if o.GPUMemoryUtilization != "" {
			args = append(args, "--gpu-memory-utilization", o.GPUMemoryUtilization)
		}
	}
	return command, append(args, spec.Runtime.ExtraArgs...), nil
}

func reservedEnvironment(name string) bool {
	name = strings.ToUpper(name)
	return strings.HasPrefix(name, "HF_") || strings.HasPrefix(name, "HUGGING_FACE_") || strings.HasPrefix(name, "TRANSFORMERS_") || strings.HasPrefix(name, "MODELSCOPE_") || strings.HasPrefix(name, "VLLM_") || strings.HasPrefix(name, "MODEL_MANAGER_") || name == "MODEL_PATH" || name == "PORT" || name == "PYTHONPATH" || name == "LD_PRELOAD"
}

// BuildPodSpec is shared by serving workloads and isolated tests. It copies
// native resources/scheduling/security rather than silently dropping constraints.
func BuildPodSpec(spec api.ModelDeploySpec, resolved api.ResolvedRuntime, pvcName string) (corev1.PodSpec, error) {
	command, args, err := Command(spec)
	if err != nil {
		return corev1.PodSpec{}, err
	}
	if !strings.Contains(resolved.ImageDigest, "@sha256:") {
		return corev1.PodSpec{}, fmt.Errorf("execution requires a pinned image digest")
	}
	if pvcName == "" {
		return corev1.PodSpec{}, fmt.Errorf("artifact PVC is required")
	}
	env := []corev1.EnvVar{{Name: "HF_HUB_OFFLINE", Value: "1"}, {Name: "TRANSFORMERS_OFFLINE", Value: "1"}, {Name: "HF_DATASETS_OFFLINE", Value: "1"}, {Name: "MODELSCOPE_OFFLINE", Value: "1"}, {Name: "MODEL_MANAGER_MODEL_PATH", Value: ModelMountPath}}
	for _, e := range spec.Environment {
		if reservedEnvironment(e.Name) {
			return corev1.PodSpec{}, fmt.Errorf("reserved environment variable %q", e.Name)
		}
		env = append(env, *e.DeepCopy())
	}
	c := corev1.Container{Name: "engine", Image: resolved.ImageDigest, Command: command, Args: args, Env: env, Resources: *spec.Resources.DeepCopy(), SecurityContext: spec.SecurityContext.DeepCopy(), Ports: []corev1.ContainerPort{{Name: EnginePortName, ContainerPort: EnginePort, Protocol: corev1.ProtocolTCP}}}
	// /health is the fixed engine contract; startup is bounded at twenty minutes.
	c.StartupProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromString(EnginePortName)}}, PeriodSeconds: 5, TimeoutSeconds: 2, FailureThreshold: 240}
	c.ReadinessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromString(EnginePortName)}}, PeriodSeconds: 5, TimeoutSeconds: 2, FailureThreshold: 3}
	modelPath := "artifact"
	// The resolved content entry is captured in the controller-owned runtime snapshot.
	// Artifact modelPath is provided as the artifact subdirectory through the builder below.
	c.VolumeMounts = []corev1.VolumeMount{{Name: "model", MountPath: ModelMountPath, SubPath: modelPath, ReadOnly: true}}
	no := false
	pod := corev1.PodSpec{AutomountServiceAccountToken: &no, Containers: []corev1.Container{c}, Volumes: []corev1.Volume{{Name: "model", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvcName, ReadOnly: true}}}}}
	if spec.Scheduling != nil {
		pod.NodeSelector = map[string]string{}
		for k, v := range spec.Scheduling.NodeSelector {
			pod.NodeSelector[k] = v
		}
		pod.Tolerations = make([]corev1.Toleration, len(spec.Scheduling.Tolerations))
		for i := range spec.Scheduling.Tolerations {
			spec.Scheduling.Tolerations[i].DeepCopyInto(&pod.Tolerations[i])
		}
		pod.Affinity = spec.Scheduling.Affinity.DeepCopy()
	}
	if spec.SharedMemorySize != nil {
		size := spec.SharedMemorySize.DeepCopy()
		pod.Volumes = append(pod.Volumes, corev1.Volume{Name: "shm", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory, SizeLimit: &size}}})
		pod.Containers[0].VolumeMounts = append(pod.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "shm", MountPath: "/dev/shm"})
	}
	for i, f := range spec.Runtime.ConfigFiles {
		if unsafeConfigMount(f.MountPath) {
			return corev1.PodSpec{}, fmt.Errorf("unsafe config mount %q", f.MountPath)
		}
		if i >= len(resolved.Snapshots) {
			return corev1.PodSpec{}, fmt.Errorf("missing immutable snapshot for config %q", f.ConfigMapRef.Name)
		}
		snap := resolved.Snapshots[i]
		if snap.Ref.Name == "" || snap.Digest == "" {
			return corev1.PodSpec{}, fmt.Errorf("incomplete config snapshot")
		}
		name := fmt.Sprintf("config-%d", i)
		pod.Volumes = append(pod.Volumes, corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: snap.Ref.Name}, Items: []corev1.KeyToPath{{Key: f.Key, Path: "config"}}}}})
		pod.Containers[0].VolumeMounts = append(pod.Containers[0].VolumeMounts, corev1.VolumeMount{Name: name, MountPath: f.MountPath, SubPath: "config", ReadOnly: true})
	}
	return pod, nil
}

func unsafeConfigMount(p string) bool {
	if !path.IsAbs(p) || path.Clean(p) != p || strings.ContainsAny(p, "\\\x00") || strings.HasSuffix(p, ".py") || strings.HasSuffix(p, ".pyc") || strings.HasSuffix(p, ".pyo") || strings.HasSuffix(p, ".pth") || strings.HasSuffix(p, ".so") || strings.Contains(path.Base(p), ".so.") || p == "/etc/ld.so.preload" {
		return true
	}
	for _, reserved := range []string{"/control", "/model", "/dev", "/proc", "/sys", "/var/run/secrets", "/run/secrets", "/bin", "/sbin", "/usr/bin", "/usr/sbin", "/usr/local/bin", "/usr/local/sbin", "/lib", "/lib64"} {
		if p == reserved || strings.HasPrefix(p, reserved+"/") || strings.HasPrefix(reserved, p+"/") {
			return true
		}
	}
	return p == "/"
}

// SetModelEntry applies the validated repository-relative loading entry.
func SetModelEntry(pod *corev1.PodSpec, entry api.RelativePath) error {
	p := string(entry)
	if p == "" {
		p = "."
	}
	if path.IsAbs(p) || strings.Contains(p, "\\") {
		return fmt.Errorf("invalid model entry")
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return fmt.Errorf("invalid model entry")
		}
	}
	for i := range pod.Containers {
		for j := range pod.Containers[i].VolumeMounts {
			if pod.Containers[i].VolumeMounts[j].Name == "model" {
				pod.Containers[i].VolumeMounts[j].SubPath = path.Join("artifact", p)
			}
		}
	}
	return nil
}

// Revision hashes execution-affecting inputs only. Map order is canonicalized by encoding/json.
func Revision(spec api.ModelDeploySpec, resolved api.ResolvedRuntime) (string, error) {
	spec.Suspend = false
	spec.Runtime.RefreshNonce = ""
	spec.Runtime.Image = ""
	// Source names, resourceVersions and generated snapshot identities are provenance,
	// not content. A refresh yielding identical bytes must reuse the same revision.
	spec.ArtifactRef = api.LocalObjectReference{}
	spec.Runtime.ConfigFiles = append([]api.ConfigFile(nil), spec.Runtime.ConfigFiles...)
	for i := range spec.Runtime.ConfigFiles {
		spec.Runtime.ConfigFiles[i].ConfigMapRef = api.LocalObjectReference{}
	}
	data, err := json.Marshal(struct {
		Spec           api.ModelDeploySpec
		ArtifactUID    string
		ArtifactDigest string
		ImageDigest    string
		SnapshotDigest string
	}{spec, string(resolved.ArtifactRef.UID), resolved.ArtifactDigest, resolved.ImageDigest, resolved.SnapshotDigest})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	// Revisions are Kubernetes label values; 160 bits retain ample collision margin.
	return hex.EncodeToString(sum[:20]), nil
}

// EngineMeta returns consistent labels without introducing object templates.
func EngineMeta(name, revision string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Labels: map[string]string{"models.modelmanager.io/deploy": name, "models.modelmanager.io/revision": revision}}
}
