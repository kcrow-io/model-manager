package hack

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	syaml "sigs.k8s.io/yaml"
)

func TestChart(t *testing.T) {
	helm := os.Getenv("HELM")
	if helm == "" {
		helm = "helm"
	}
	if _, err := exec.LookPath(helm); err != nil {
		if os.Getenv("VERIFY_CHART") == "1" {
			t.Fatal("helm is required for chart-check")
		}
		t.Skip("helm not installed; run make chart-check explicitly")
	}
	root := ".."
	chart := "charts/model-manager"
	fixture := chart + "/tests/render-values.yaml"
	run := func(success bool, args ...string) []byte {
		t.Helper()
		cmd := exec.Command(helm, args...)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if (err == nil) != success {
			t.Fatalf("helm %v: expected success=%v: %v\n%s", args, success, err, out)
		}
		return out
	}
	for _, name := range []string{"modelartifacts", "modeldeploys", "modeltests"} {
		name = "models.modelmanager.io_" + name + ".yaml"
		a, err := os.ReadFile(filepath.Join(root, "config/crd", name))
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(root, chart, "crds", name))
		if err != nil || !bytes.Equal(a, b) {
			t.Fatalf("chart CRD stale: %s; run make chart-sync", name)
		}
	}
	source, err := os.ReadFile(filepath.Join(root, "config/rbac/role.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	copied, err := os.ReadFile(filepath.Join(root, chart, "files/rbac.yaml"))
	if err != nil || !bytes.Equal(source, copied) {
		t.Fatal("chart RBAC stale; run make chart-sync")
	}
	run(true, "lint", chart, "--strict", "--kube-version", "1.29.0", "-f", fixture)
	base := []string{"template", "smoke", chart, "--namespace", "chart-check", "--kube-version", "1.29.0", "--include-crds", "-f", fixture}
	out := run(true, base...)
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	objects := map[string][]byte{}
	for {
		var obj map[string]interface{}
		if err := decoder.Decode(&obj); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if len(obj) == 0 {
			continue
		}
		kind := obj["kind"].(string)
		if kind != "CustomResourceDefinition" {
			b, err := syaml.Marshal(obj)
			if err != nil {
				t.Fatal(err)
			}
			objects[kind] = b
		}
	}
	var deployment appsv1.Deployment
	var sa corev1.ServiceAccount
	var role, expected rbacv1.ClusterRole
	var binding rbacv1.ClusterRoleBinding
	for _, v := range []struct {
		kind string
		out  interface{}
	}{{"Deployment", &deployment}, {"ServiceAccount", &sa}, {"ClusterRole", &role}, {"ClusterRoleBinding", &binding}} {
		if len(objects[v.kind]) == 0 {
			t.Fatalf("missing %s", v.kind)
		}
		if err := syaml.Unmarshal(objects[v.kind], v.out); err != nil {
			t.Fatal(err)
		}
	}
	if err := syaml.Unmarshal(source, &expected); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(role.Rules, expected.Rules) {
		t.Fatal("rendered RBAC rules differ from generated source")
	}
	if deployment.Namespace != "chart-check" || sa.Namespace != deployment.Namespace || deployment.Spec.Template.Spec.ServiceAccountName != sa.Name || binding.RoleRef.Name != role.Name || len(binding.Subjects) != 1 || binding.Subjects[0].Name != sa.Name || binding.Subjects[0].Namespace != sa.Namespace {
		t.Fatal("release namespace/SA/RBAC identity mismatch")
	}
	c := deployment.Spec.Template.Spec.Containers[0]
	if c.Image != "ghcr.io/kcrow-io/model-manager@sha256:"+strings.Repeat("a", 64) || !strings.Contains(strings.Join(c.Args, " "), "--tool-image=ghcr.io/kcrow-io/model-manager-tool@sha256:"+strings.Repeat("b", 64)) || !strings.Contains(strings.Join(c.Args, " "), "--metrics-bind-address=0") {
		t.Fatal("immutable image or runtime argument mismatch")
	}
	run(false, "template", "smoke", chart, "--kube-version", "1.29.0")
	for _, setting := range []string{"image.digest=", "toolImage.digest=", "image.digest=sha256:bad", "toolImage.digest=sha256:bad", "image.repository=ghcr.io/kcrow-io/model-manager:dev", "toolImage.repository=repo@sha256:bad"} {
		args := append(append([]string{}, base...), "--set-string", setting)
		run(false, args...)
	}
	run(false, "template", "smoke", chart, "--kube-version", "1.28.0", "-f", fixture)
}
