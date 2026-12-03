package controller

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	api "github.com/kcrow-io/model-manager/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func deployFixture(t *testing.T) (*ModelDeployReconciler, client.ObjectKey) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, f := range []func(*runtime.Scheme) error{api.AddToScheme, corev1.AddToScheme, appsv1.AddToScheme} {
		if err := f(scheme); err != nil {
			t.Fatal(err)
		}
	}
	d := &api.ModelDeploy{ObjectMeta: metav1.ObjectMeta{Name: "serve", Namespace: "ns", UID: "deploy-uid", Generation: 1}, Spec: api.ModelDeploySpec{ArtifactRef: api.LocalObjectReference{Name: "model"}, Runtime: api.RuntimeSpec{Engine: "vllm", Image: "example/engine@sha256:" + strings.Repeat("a", 64), ConfigFiles: []api.ConfigFile{{ConfigMapRef: api.LocalObjectReference{Name: "config"}, Key: "engine.yaml", MountPath: "/etc/engine.yaml"}}}, Serving: api.ServingSpec{ServedModelName: "demo", Capabilities: []api.ServingCapability{{Task: "TextGeneration", API: "OpenAIChat", InputModalities: []api.Modality{"Text"}, OutputModalities: []api.Modality{"Text"}}}}}}
	a := &api.ModelArtifact{ObjectMeta: metav1.ObjectMeta{Name: "model", Namespace: "ns", UID: "artifact-uid"}, Status: api.ModelArtifactStatus{Phase: "Ready", Storage: &api.ArtifactStorageStatus{PVCRef: corev1.ObjectReference{Name: "model-pvc", UID: "pvc-uid"}}, Content: &api.ArtifactContent{ManifestDigest: "model-digest", ModelEntry: "nested"}}}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config", Namespace: "ns", UID: "config-uid"}, Data: map[string]string{"engine.yaml": "first"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&api.ModelDeploy{}, &api.ModelArtifact{}).WithObjects(d, a, cm, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "model-pvc", Namespace: "ns", UID: "pvc-uid"}}).Build()
	return &ModelDeployReconciler{Client: c, Scheme: scheme}, client.ObjectKeyFromObject(d)
}
func deployStep(t *testing.T, r *ModelDeployReconciler, key client.ObjectKey) *api.ModelDeploy {
	t.Helper()
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	d := &api.ModelDeploy{}
	if err := r.Get(context.Background(), key, d); err != nil {
		t.Fatal(err)
	}
	return d
}
func deployRead(t *testing.T, r *ModelDeployReconciler, key client.ObjectKey, o client.Object) {
	t.Helper()
	if err := r.Get(context.Background(), key, o); err != nil {
		t.Fatal(err)
	}
}
func deploySave(t *testing.T, r *ModelDeployReconciler, o client.Object) {
	t.Helper()
	if err := r.Update(context.Background(), o); err != nil {
		t.Fatal(err)
	}
}

func TestDeploySnapshotsRefreshAndPause(t *testing.T) {
	ctx := context.Background()
	r, key := deployFixture(t)
	d := deployStep(t, r, key)
	if d.Status.DesiredRevision == "" {
		t.Fatal("revision was not persisted")
	}
	original := d.Status.DesiredRevision
	d = deployStep(t, r, key)
	work := &appsv1.Deployment{}
	deployRead(t, r, key, work)
	if *work.Spec.Replicas != 1 || work.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
		t.Fatal("single-instance recreate contract missing")
	}
	if got := work.Spec.Template.Spec.Containers[0].VolumeMounts[0].SubPath; got != "artifact/nested" {
		t.Fatalf("model mount %s", got)
	}
	if work.Spec.Template.Spec.Volumes[1].ConfigMap.Name == "config" {
		t.Fatal("mutable source mounted")
	}
	svc := &corev1.Service{}
	deployRead(t, r, key, svc)
	serviceVersion := svc.ResourceVersion
	cm := &corev1.ConfigMap{}
	deployRead(t, r, types.NamespacedName{Namespace: "ns", Name: "config"}, cm)
	cm.Data["engine.yaml"] = "second"
	deploySave(t, r, cm)
	d = deployStep(t, r, key)
	if d.Status.DesiredRevision != original {
		t.Fatal("source mutation automatically refreshed")
	}
	deployRead(t, r, key, svc)
	if svc.ResourceVersion != serviceVersion {
		t.Fatal("idempotent service was rewritten")
	}
	d.Spec.Suspend = true
	deploySave(t, r, d)
	d = deployStep(t, r, key)
	deployRead(t, r, key, work)
	if *work.Spec.Replicas != 0 {
		t.Fatal("not suspended")
	}
	d.Spec.Runtime.RefreshNonce = "refresh-while-paused"
	deploySave(t, r, d)
	d = deployStep(t, r, key)
	if d.Status.DesiredRevision == original {
		t.Fatal("explicit refresh while suspended ignored")
	}
	refreshed := d.Status.DesiredRevision
	deployRead(t, r, key, work)
	if *work.Spec.Replicas != 0 {
		t.Fatal("refresh resumed suspended workload")
	}
	d.Spec.Suspend = false
	deploySave(t, r, d)
	d = deployStep(t, r, key)
	if d.Status.DesiredRevision != refreshed {
		t.Fatal("resume changed fixed runtime revision")
	}
	snap := &corev1.ConfigMap{}
	deployRead(t, r, types.NamespacedName{Namespace: "ns", Name: d.Status.ResolvedRuntime.Snapshots[0].Ref.Name}, snap)
	if snap.Data["engine.yaml"] != "second" || snap.Immutable == nil || !*snap.Immutable {
		t.Fatal("new immutable snapshot missing")
	}
	// Restarting the reconciler does not read the mutable config again.
	r = &ModelDeployReconciler{Client: r.Client, Scheme: r.Scheme}
	if err := r.Delete(ctx, cm); err != nil {
		t.Fatal(err)
	}
	deployStep(t, r, key)
}

func TestDeployStopsBeforeRevisionOrKindSwitch(t *testing.T) {
	ctx := context.Background()
	r, key := deployFixture(t)
	deployStep(t, r, key)
	d := deployStep(t, r, key)
	work := &appsv1.Deployment{}
	deployRead(t, r, key, work)
	work.UID = "work-uid"
	deploySave(t, r, work)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "old", Namespace: "ns", UID: "pod-uid", Labels: map[string]string{deployUIDLabel: string(d.UID), deployRevisionLabel: d.Status.DesiredRevision}}, Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
	if err := r.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	d = deployStep(t, r, key)
	if !d.Status.Available || d.Status.ActiveRevision != d.Status.DesiredRevision {
		t.Fatal("ready status missing")
	}
	oldRevision := d.Status.DesiredRevision
	d.Spec.Workload.Kind = "StatefulSet"
	deploySave(t, r, d)
	deployStep(t, r, key)
	d = deployStep(t, r, key)
	deployRead(t, r, key, work)
	if *work.Spec.Replicas != 0 || work.Spec.Template.Labels[deployRevisionLabel] != oldRevision {
		t.Fatal("old workload not stopped first")
	}
	sts := &appsv1.StatefulSet{}
	if err := r.Get(ctx, key, sts); err == nil {
		t.Fatal("new kind created before old Pod disappeared")
	}
	// A terminating old Pod must still block the transition.
	pod.Finalizers = []string{"test/hold"}
	deploySave(t, r, pod)
	if err := r.Delete(ctx, pod); err != nil {
		t.Fatal(err)
	}
	deployStep(t, r, key)
	if err := r.Get(ctx, key, sts); err == nil {
		t.Fatal("terminating Pod was ignored")
	}
	deployRead(t, r, client.ObjectKeyFromObject(pod), pod)
	pod.Finalizers = nil
	deploySave(t, r, pod)
	deployStep(t, r, key)
	deployStep(t, r, key)
	deployRead(t, r, key, sts)
	if *sts.Spec.Replicas != 1 {
		t.Fatal("new kind not started")
	}
}

type deployRegistryTransport struct{ calls int }

func (t *deployRegistryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.calls++
	body := `{"schemaVersion":2,"manifest":"first"}`
	if t.calls > 1 {
		body = `{"schemaVersion":2,"manifest":"second"}`
	}
	return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

func TestDeployMutableImageDigestPinnedUntilRefresh(t *testing.T) {
	transport := &deployRegistryTransport{}
	original := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = original })
	r, key := deployFixture(t)
	d := &api.ModelDeploy{}
	deployRead(t, r, key, d)
	d.Spec.Runtime.Image = "registry.example/engine:latest"
	deploySave(t, r, d)
	d = deployStep(t, r, key)
	first := d.Status.ResolvedRuntime.ImageDigest
	d.Spec.Serving.ServedModelName = "new-name"
	deploySave(t, r, d)
	d = deployStep(t, r, key)
	if d.Status.ResolvedRuntime.ImageDigest != first || transport.calls != 1 {
		t.Fatal("same image was resolved on unrelated spec update")
	}
	d.Spec.Runtime.RefreshNonce = "now"
	deploySave(t, r, d)
	d = deployStep(t, r, key)
	if d.Status.ResolvedRuntime.ImageDigest == first || transport.calls != 2 {
		t.Fatal("explicit refresh did not resolve tag again")
	}
}

func TestDeployRetainsDigestOnOtherSpecChange(t *testing.T) {
	r, key := deployFixture(t)
	deployStep(t, r, key)
	d := deployStep(t, r, key)
	// Seed a previous mutable image identity while retaining the resolved digest.
	oldDigest := d.Status.ResolvedRuntime.ImageDigest
	record := &corev1.ConfigMap{}
	ref := d.Status.ResolvedRuntime.Snapshots[len(d.Status.ResolvedRuntime.Snapshots)-1].Ref
	deployRead(t, r, types.NamespacedName{Namespace: "ns", Name: ref.Name}, record)
	// Runtime refresh identity is intentionally compared to input, not network state.
	d.Spec.Serving.ServedModelName = "renamed"
	deploySave(t, r, d)
	d = deployStep(t, r, key)
	if d.Status.ResolvedRuntime.ImageDigest != oldDigest {
		t.Fatal("digest changed without explicit refresh")
	}
}

func TestDeployArtifactWaitingAndNoTakeover(t *testing.T) {
	ctx := context.Background()
	r, key := deployFixture(t)
	a := &api.ModelArtifact{}
	deployRead(t, r, types.NamespacedName{Namespace: "ns", Name: "model"}, a)
	a.Status.Phase = "Downloading"
	if err := r.Status().Update(ctx, a); err != nil {
		t.Fatal(err)
	}
	d := deployStep(t, r, key)
	if d.Status.Service == nil || d.Status.DesiredRevision != "" {
		t.Fatal("must create stable Service before artifact readiness")
	}
	if err := r.Get(ctx, key, &appsv1.Deployment{}); err == nil {
		t.Fatal("mounted unready artifact")
	}
	r, key = deployFixture(t)
	s := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}
	if err := r.Create(ctx, s); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err == nil {
		t.Fatal("unrelated Service taken over")
	}
	deployRead(t, r, key, s)
	if len(s.OwnerReferences) > 0 {
		t.Fatal("unrelated owner changed")
	}
}

func TestDeployFinalizerDoesNotDeleteArtifactOrTests(t *testing.T) {
	ctx := context.Background()
	r, key := deployFixture(t)
	deployStep(t, r, key)
	d := deployStep(t, r, key)
	test := &api.ModelTest{ObjectMeta: metav1.ObjectMeta{Name: "independent", Namespace: "ns"}}
	if err := r.Create(ctx, test); err != nil {
		t.Fatal(err)
	}
	if !controllerutil.ContainsFinalizer(d, deployFinalizer) {
		t.Fatal("missing finalizer")
	}
	if err := r.Delete(ctx, d); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
	}
	deployRead(t, r, types.NamespacedName{Namespace: "ns", Name: "model"}, &api.ModelArtifact{})
	deployRead(t, r, client.ObjectKeyFromObject(test), &api.ModelTest{})
	cms := &corev1.ConfigMapList{}
	if err := r.List(ctx, cms); err != nil {
		t.Fatal(err)
	}
	for _, cm := range cms.Items {
		if cm.Name != "config" {
			t.Fatalf("leaked snapshot %s", cm.Name)
		}
	}
}
