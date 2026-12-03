package controller

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	api "github.com/kcrow-io/model-manager/api/v1alpha1"
	"github.com/kcrow-io/model-manager/internal/artifact"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func artifactFixture(t *testing.T) (*ModelArtifactReconciler, *api.ModelArtifact) {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{api.AddToScheme, corev1.AddToScheme, batchv1.AddToScheme, rbacv1.AddToScheme} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	a := &api.ModelArtifact{ObjectMeta: metav1.ObjectMeta{Name: "model", Namespace: "ns", UID: types.UID("artifact-uid")}, Spec: api.ModelArtifactSpec{Source: api.ArtifactSource{Type: "HuggingFace", Repository: "org/model", Revision: "main", CredentialsSecretRef: &api.LocalObjectReference{Name: "auth"}}, Storage: api.ArtifactStorageSpec{Size: resource.MustParse("1Gi"), AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}}}}
	c := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(&api.ModelArtifact{}, &batchv1.Job{}).WithObjects(a).Build()
	return &ModelArtifactReconciler{Client: c, Scheme: s, ToolImage: "tool@sha256:" + strings.Repeat("a", 64)}, a
}
func artifactTick(t *testing.T, r *ModelArtifactReconciler, a *api.ModelArtifact) {
	t.Helper()
	key := client.ObjectKeyFromObject(a)
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(context.Background(), key, a); err != nil {
		t.Fatal(err)
	}
}
func artifactJobs(t *testing.T, r *ModelArtifactReconciler) []batchv1.Job {
	t.Helper()
	list := &batchv1.JobList{}
	if err := r.List(context.Background(), list); err != nil {
		t.Fatal(err)
	}
	return list.Items
}
func artifactFinish(t *testing.T, r *ModelArtifactReconciler, a *api.ModelArtifact, stage string, out any) {
	t.Helper()
	ctx := context.Background()
	name := artifactBase(a) + "-" + a.Status.Attempt.ID + "-" + stage
	cm := &corev1.ConfigMap{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: a.Namespace, Name: name + "-result"}, cm); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	cm.Data = map[string]string{"result.json": string(b)}
	yes := true
	cm.Immutable = &yes
	if err = r.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	j := &batchv1.Job{}
	if err = r.Get(ctx, types.NamespacedName{Namespace: a.Namespace, Name: name}, j); err != nil {
		t.Fatal(err)
	}
	j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if err = r.Status().Update(ctx, j); err != nil {
		t.Fatal(err)
	}
}
func artifactResolve(t *testing.T, r *ModelArtifactReconciler, a *api.ModelArtifact) {
	t.Helper()
	for i := 0; i < 3; i++ {
		artifactTick(t, r, a)
	}
	artifactFinish(t, r, a, "resolve", artifact.ResolveResult{Identity: r.identity(a), Source: artifact.Source{Type: "HuggingFace", Repository: "org/model", Commit: strings.Repeat("b", 40)}})
	artifactTick(t, r, a)
}

func TestArtifactCommitBarrierIsolationAndReadyExpansion(t *testing.T) {
	r, a := artifactFixture(t)
	artifactResolve(t, r, a)
	if a.Status.ResolvedSource == nil || len(artifactJobs(t, r)) != 1 {
		t.Fatal("commit must be persisted before creating a download job")
	}
	artifactTick(t, r, a)
	jobs := artifactJobs(t, r)
	if len(jobs) != 2 {
		t.Fatalf("jobs=%d", len(jobs))
	}
	var prep batchv1.Job
	for _, j := range jobs {
		if strings.HasSuffix(j.Name, "-prepare") {
			prep = j
		}
	}
	p := prep.Spec.Template.Spec
	if len(p.InitContainers) != 1 || len(p.Containers) != 1 {
		t.Fatal("download and scan must use separate containers")
	}
	hasSecret := func(c corev1.Container) bool {
		for _, m := range c.VolumeMounts {
			if m.Name == "credentials" {
				return true
			}
		}
		return false
	}
	if !hasSecret(p.InitContainers[0]) || hasSecret(p.Containers[0]) {
		t.Fatal("credentials isolation violated")
	}
	role := &rbacv1.Role{}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(&prep), role); err != nil {
		t.Fatal(err)
	}
	if len(role.Rules) != 1 || len(role.Rules[0].ResourceNames) != 1 || role.Rules[0].ResourceNames[0] != prep.Name+"-result" || strings.Join(role.Rules[0].Verbs, ",") != "get,update" {
		t.Fatalf("overbroad report permissions: %+v", role.Rules)
	}
	out := artifact.PublishResult{Identity: r.identity(a), Source: artifactSource(a), ArtifactPath: "/work/artifact", ManifestPath: "/work/metadata/manifest.json", ScanPath: "/work/metadata/scan.json", ModelPath: ".", ManifestSHA256: strings.Repeat("c", 64), FileCount: 2, TotalBytes: 42}
	out.Scan = &artifact.ScanResult{Identity: out.Identity, Source: out.Source, ModelPath: out.ModelPath, RulesVersion: artifact.RulesVersion, ManifestSHA256: out.ManifestSHA256, FileCount: out.FileCount, TotalBytes: out.TotalBytes, Facts: map[string]artifact.Fact{"architecture": {Status: "Known", Value: []string{"Example"}}}}
	artifactFinish(t, r, a, "prepare", out)
	artifactTick(t, r, a)
	if a.Status.Phase != "Ready" || a.Status.Content.TotalBytes != 42 {
		t.Fatalf("not ready: %+v", a.Status)
	}
	a.Spec.RetryNonce = "retry-ready"
	a.Spec.Storage.Size = resource.MustParse("2Gi")
	if err := r.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	artifactTick(t, r, a)
	if a.Status.Phase != "Ready" || len(artifactJobs(t, r)) != 2 {
		t.Fatal("Ready must not launch another writer")
	}
	pvol := &corev1.PersistentVolumeClaim{}
	if err := r.Get(context.Background(), types.NamespacedName{Namespace: a.Namespace, Name: a.Status.Storage.PVCRef.Name}, pvol); err != nil {
		t.Fatal(err)
	}
	q := pvol.Spec.Resources.Requests[corev1.ResourceStorage]
	if q.Cmp(resource.MustParse("2Gi")) != 0 {
		t.Fatal("expansion was not requested")
	}
	if len(pvol.OwnerReferences) != 0 {
		t.Fatal("retained PVC must not be garbage collected")
	}
}

func TestArtifactRejectsForeignPVCAndStaleResult(t *testing.T) {
	t.Run("pvc", func(t *testing.T) {
		r, a := artifactFixture(t)
		foreign := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: artifactBase(a) + "-data", Namespace: a.Namespace}}
		if err := r.Create(context.Background(), foreign); err != nil {
			t.Fatal(err)
		}
		artifactTick(t, r, a)
		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)}); err == nil {
			t.Fatal("adopted foreign PVC")
		}
	})
	t.Run("stale", func(t *testing.T) {
		r, a := artifactFixture(t)
		for i := 0; i < 3; i++ {
			artifactTick(t, r, a)
		}
		id := r.identity(a)
		id.Attempt = "old"
		artifactFinish(t, r, a, "resolve", artifact.ResolveResult{Identity: id, Source: artifact.Source{Type: "HuggingFace", Repository: "org/model", Commit: strings.Repeat("b", 40)}})
		artifactTick(t, r, a)
		if a.Status.Phase != "Failed" || a.Status.ResolvedSource != nil {
			t.Fatal("stale output accepted")
		}
	})
}

func TestArtifactBoundedRetryAndNonceKeepCommit(t *testing.T) {
	r, a := artifactFixture(t)
	artifactResolve(t, r, a)
	commit := a.Status.ResolvedSource.Commit
	for n := int32(1); n <= artifactMaxAttempts; n++ {
		artifactTick(t, r, a)
		jobs := artifactJobs(t, r)
		for i := range jobs {
			j := &jobs[i]
			if strings.HasSuffix(j.Name, a.Status.Attempt.ID+"-prepare") {
				j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
				if err := r.Status().Update(context.Background(), j); err != nil {
					t.Fatal(err)
				}
			}
		}
		artifactTick(t, r, a)
		if a.Status.Phase != "Failed" {
			t.Fatalf("expected Failed: %s", a.Status.Phase)
		}
		if n < artifactMaxAttempts {
			artifactTick(t, r, a)
		}
	}
	before := len(artifactJobs(t, r))
	artifactTick(t, r, a)
	if len(artifactJobs(t, r)) != before || a.Status.Attempt.Number != artifactMaxAttempts {
		t.Fatal("retry limit ignored")
	}
	a.Spec.RetryNonce = "manual"
	if err := r.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	artifactTick(t, r, a)
	if a.Status.Attempt.Number != 1 || a.Status.ResolvedSource.Commit != commit {
		t.Fatal("manual retry changed immutable commit")
	}
}

func TestArtifactDeletionReferenceAndRetain(t *testing.T) {
	r, a := artifactFixture(t)
	artifactTick(t, r, a)
	artifactTick(t, r, a)
	d := &api.ModelDeploy{ObjectMeta: metav1.ObjectMeta{Name: "deployment", Namespace: a.Namespace}, Spec: api.ModelDeploySpec{ArtifactRef: api.LocalObjectReference{Name: a.Name}}}
	if err := r.Create(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	artifactTick(t, r, a)
	if len(a.Finalizers) == 0 {
		t.Fatal("removed protection while referenced")
	}
	if err := r.Delete(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)}); err != nil {
		t.Fatal(err)
	}
	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.Get(context.Background(), types.NamespacedName{Namespace: a.Namespace, Name: artifactBase(a) + "-data"}, pvc); err != nil {
		t.Fatal("Retain lost PVC", err)
	}
}
