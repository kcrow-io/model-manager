package controller

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	api "github.com/kcrow-io/model-manager/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func testControllerFixture(t *testing.T, mode api.TestMode) (*ModelTestReconciler, *api.ModelTest, *api.ModelDeploy) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, f := range []func(*runtime.Scheme) error{api.AddToScheme, corev1.AddToScheme, batchv1.AddToScheme, rbacv1.AddToScheme} {
		if err := f(scheme); err != nil {
			t.Fatal(err)
		}
	}
	mt := &api.ModelTest{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "ns", UID: "test-uid", CreationTimestamp: metav1.Now()}, Spec: api.ModelTestSpec{DeployRef: api.LocalObjectReference{Name: "deploy"}, Mode: mode, Checks: []api.TestCheck{"MinimalRequest"}}}
	dep := &api.ModelDeploy{ObjectMeta: metav1.ObjectMeta{Name: "deploy", Namespace: "ns", UID: "deploy-uid", Generation: 1}, Spec: api.ModelDeploySpec{ArtifactRef: api.LocalObjectReference{Name: "artifact"}, Runtime: api.RuntimeSpec{Engine: "vllm", Image: "engine@sha256:abc"}, Serving: api.ServingSpec{ServedModelName: "model", Capabilities: []api.ServingCapability{{Task: "TextGeneration", API: "OpenAIChat", InputModalities: []api.Modality{"Text"}, OutputModalities: []api.Modality{"Text"}}}}}, Status: api.ModelDeployStatus{ObservedGeneration: 1, DesiredRevision: "rev1", ActiveRevision: "rev1", Available: true, ResolvedRuntime: &api.ResolvedRuntime{Engine: "vllm", ImageDigest: "engine@sha256:abc", ArtifactRef: corev1.ObjectReference{Name: "artifact", UID: "artifact-uid"}, ArtifactDigest: "manifest"}, Instances: []api.RuntimeInstance{{Ref: corev1.ObjectReference{Name: "target", UID: "target-uid"}, Revision: "rev1", Ready: true}}}}
	a := &api.ModelArtifact{ObjectMeta: metav1.ObjectMeta{Name: "artifact", Namespace: "ns", UID: "artifact-uid"}, Status: api.ModelArtifactStatus{Phase: "Ready", Storage: &api.ArtifactStorageStatus{PVCRef: corev1.ObjectReference{Name: "model", UID: "pvc-uid"}}, Content: &api.ArtifactContent{ManifestDigest: "manifest", ModelEntry: "."}}}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "model", Namespace: "ns", UID: "pvc-uid"}}
	target := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "target", Namespace: "ns", UID: "target-uid"}, Status: corev1.PodStatus{PodIP: "10.0.0.1"}}
	raw, _ := json.Marshal(dep.Spec)
	yes := true
	snapshot := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "runtime-spec", Namespace: "ns", UID: "snapshot-uid"}, Immutable: &yes, Data: map[string]string{"spec.json": string(raw)}}
	dep.Status.ResolvedRuntime.Snapshots = []api.SnapshotReference{{Ref: corev1.ObjectReference{Name: snapshot.Name, UID: snapshot.UID}, Digest: "spec-digest"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(mt, dep, a, &corev1.Pod{}, &batchv1.Job{}).WithObjects(mt, dep, a, pvc, target, snapshot).Build()
	return &ModelTestReconciler{Client: c, Scheme: scheme, ToolImage: "tool@sha256:abc"}, mt, dep
}
func testReconcile(t *testing.T, r *ModelTestReconciler, mt *api.ModelTest, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(mt)}); err != nil {
			t.Fatal(err)
		}
		if err := r.Get(context.Background(), client.ObjectKeyFromObject(mt), mt); err != nil {
			t.Fatal(err)
		}
	}
}
func testStartCandidate(t *testing.T, r *ModelTestReconciler, mt *api.ModelTest) {
	t.Helper()
	job := &batchv1.Job{}
	if err := r.Get(context.Background(), types.NamespacedName{Namespace: mt.Namespace, Name: testName(mt)}, job); err != nil {
		t.Fatal(err)
	}
	// fake API does not allocate UIDs; assign one to exercise owner validation.
	job.UID = "job-uid"
	if err := r.Update(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	mt.Status.Attempt.JobRef.UID = job.UID
	if err := r.Status().Update(context.Background(), mt); err != nil {
		t.Fatal(err)
	}
	yes := true
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "execution", Namespace: mt.Namespace, UID: "execution-uid", Labels: map[string]string{testUIDLabel: string(mt.UID), testAttemptLabel: mt.Status.Attempt.ID}, OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: job.Name, UID: job.UID, Controller: &yes}}}, Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "executor", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}, InitContainerStatuses: []corev1.ContainerStatus{{Name: "engine", Started: &yes, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
	if err := r.Create(context.Background(), p); err != nil {
		t.Fatal(err)
	}
}
func TestModelTestAuthorizationRestartAndFreeze(t *testing.T) {
	ctx := context.Background()
	r, mt, dep := testControllerFixture(t, "Isolated")
	testReconcile(t, r, mt, 4)
	if mt.Status.Execution == nil || mt.Status.Phase != "Preparing" {
		t.Fatalf("missing prepared snapshot: %#v", mt.Status)
	}
	auth := &corev1.ConfigMap{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: mt.Namespace, Name: testName(mt) + "-auth"}, auth); err == nil {
		t.Fatal("authorization published before containers start")
	}
	testStartCandidate(t, r, mt)
	testReconcile(t, r, mt, 1)
	if mt.Status.Phase != "Running" || mt.Status.Authorization == nil {
		t.Fatal("durable Running authorization missing")
	}
	if err := r.Get(ctx, types.NamespacedName{Namespace: mt.Namespace, Name: testName(mt) + "-auth"}, auth); err == nil {
		t.Fatal("auth must be published after status linearization")
	}
	r = &ModelTestReconciler{Client: r.Client, Scheme: r.Scheme, ToolImage: r.ToolImage}
	testReconcile(t, r, mt, 1)
	if err := r.Get(ctx, types.NamespacedName{Namespace: mt.Namespace, Name: testName(mt) + "-auth"}, auth); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(ctx, dep); err != nil {
		t.Fatal(err)
	}
	testReconcile(t, r, mt, 1)
	if mt.Status.Phase != "Running" {
		t.Fatal("Running isolated execution depended on deleted deployment")
	}
	result := TestExecutionResult{SchemaVersion: testSchema, ResourceUID: string(mt.UID), AttemptID: mt.Status.Attempt.ID, ToolImageDigest: r.ToolImage, RuntimeRevision: mt.Status.Execution.RuntimeRevision, SnapshotDigest: mt.Status.Authorization.SnapshotDigest, Phase: "Succeeded", Complete: true, Results: []api.TestCheckResult{{Task: "TextGeneration", Check: "MinimalRequest", Outcome: "Passed"}}}
	cm := &corev1.ConfigMap{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: mt.Namespace, Name: testName(mt) + "-result"}, cm); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(result)
	yes := true
	cm.Data = map[string]string{"result.json": string(raw)}
	cm.Immutable = &yes
	if err := r.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	testReconcile(t, r, mt, 1)
	if mt.Status.Phase != "Succeeded" || mt.Status.ToolResult == nil {
		t.Fatalf("result not persisted %#v", mt.Status)
	}
	frozen := testHash(mt.Status)
	mt.Annotations = map[string]string{api.CancelAnnotation: "true"}
	if err := r.Update(ctx, mt); err != nil {
		t.Fatal(err)
	}
	testReconcile(t, r, mt, 2)
	if testHash(mt.Status) != frozen {
		t.Fatal("terminal status mutated")
	}
}
func TestModelTestLatestCandidateAndCancellation(t *testing.T) {
	ctx := context.Background()
	r, mt, dep := testControllerFixture(t, "Isolated")
	testReconcile(t, r, mt, 4)
	oldDeadline := mt.Status.Deadline.DeepCopy()
	oldID := mt.Status.Attempt.ID
	if err := r.Get(ctx, client.ObjectKeyFromObject(dep), dep); err != nil {
		t.Fatal(err)
	}
	dep.Generation = 2
	if err := r.Update(ctx, dep); err != nil {
		t.Fatal(err)
	}
	dep.Status.DesiredRevision = "rev2"
	dep.Status.ObservedGeneration = 2
	if err := r.Status().Update(ctx, dep); err != nil {
		t.Fatal(err)
	}
	testReconcile(t, r, mt, 2)
	if mt.Status.Attempt.ID == oldID || mt.Status.Execution.RuntimeRevision != "rev2" {
		t.Fatal("stale candidate not replaced")
	}
	if !mt.Status.Deadline.Equal(oldDeadline) {
		t.Fatal("deadline reset during replacement")
	}
	mt.Annotations = map[string]string{api.CancelAnnotation: "true"}
	if err := r.Update(ctx, mt); err != nil {
		t.Fatal(err)
	}
	testReconcile(t, r, mt, 1)
	if mt.Status.Phase != "Cancelled" || mt.Status.CancelAcceptedAt == nil {
		t.Fatal("cancellation not durable")
	}
	jobs := &batchv1.JobList{}
	if err := r.List(ctx, jobs); err != nil {
		t.Fatal(err)
	}
	if len(jobs.Items) != 0 {
		t.Fatal("cancelled Job retained")
	}
}
func TestModelTestOnlineTargetChangedAndTimeout(t *testing.T) {
	ctx := context.Background()
	r, mt, _ := testControllerFixture(t, "Online")
	testReconcile(t, r, mt, 4)
	testStartCandidate(t, r, mt)
	testReconcile(t, r, mt, 2)
	p := &corev1.Pod{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: "ns", Name: "target"}, p); err != nil {
		t.Fatal(err)
	}
	p.Status.PodIP = "10.0.0.2"
	if err := r.Status().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	testReconcile(t, r, mt, 1)
	if mt.Status.Phase != "Failed" || mt.Status.Conditions[0].Reason != "TargetChanged" {
		t.Fatal("target IP change not rejected")
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(p), p); err != nil {
		t.Fatal("online target was deleted", err)
	}
	r, mt, _ = testControllerFixture(t, "Isolated")
	testReconcile(t, r, mt, 2)
	past := metav1.NewTime(time.Now().Add(-time.Second))
	mt.Status.Deadline = &past
	if err := r.Status().Update(ctx, mt); err != nil {
		t.Fatal(err)
	}
	testReconcile(t, r, mt, 1)
	if mt.Status.Phase != "TimedOut" {
		t.Fatal("expired deadline not honored")
	}
}
func TestModelTestRecoversJobAfterStatusLoss(t *testing.T) {
	ctx := context.Background()
	r, mt, _ := testControllerFixture(t, "Isolated")
	testReconcile(t, r, mt, 4)
	original := mt.Status.Execution.RuntimeRevision
	name := testName(mt)
	mt.Status.Execution = nil
	mt.Status.Attempt.JobRef = nil
	if err := r.Status().Update(ctx, mt); err != nil {
		t.Fatal(err)
	}
	r = &ModelTestReconciler{Client: r.Client, Scheme: r.Scheme, ToolImage: r.ToolImage}
	testReconcile(t, r, mt, 1)
	if mt.Status.Execution == nil || mt.Status.Execution.RuntimeRevision != original || testName(mt) != name {
		t.Fatal("did not recover immutable execution candidate")
	}
	jobs := &batchv1.JobList{}
	if err := r.List(ctx, jobs); err != nil {
		t.Fatal(err)
	}
	if len(jobs.Items) != 1 {
		t.Fatal("recovery duplicated Job")
	}
}

func TestModelTestDeletionAndNativeSidecar(t *testing.T) {
	ctx := context.Background()
	r, mt, _ := testControllerFixture(t, "Isolated")
	testReconcile(t, r, mt, 4)
	job := &batchv1.Job{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: mt.Namespace, Name: testName(mt)}, job); err != nil {
		t.Fatal(err)
	}
	spec := job.Spec.Template.Spec
	if len(spec.InitContainers) != 3 || spec.InitContainers[2].RestartPolicy == nil || *spec.InitContainers[2].RestartPolicy != corev1.ContainerRestartPolicyAlways || spec.InitContainers[2].StartupProbe != nil {
		t.Fatal("engine is not an ungated-start native sidecar")
	}
	if spec.InitContainers[2].Command[0] != "/control/launcher" || spec.Containers[0].VolumeMounts[2].SubPath != "tests/"+string(mt.UID) {
		t.Fatal("gate or report isolation missing")
	}
	role := &rbacv1.Role{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: mt.Namespace, Name: testName(mt)}, role); err != nil {
		t.Fatal(err)
	}
	for _, rule := range role.Rules {
		for _, verb := range rule.Verbs {
			if verb == "create" || verb == "patch" || verb == "list" || verb == "*" {
				t.Fatal("executor granted excess permissions")
			}
		}
	}
	testStartCandidate(t, r, mt)
	if err := r.Delete(ctx, mt); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(mt)}); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(mt), &api.ModelTest{}); err == nil {
		t.Fatal("delete finalizer retained")
	}
	jobs := &batchv1.JobList{}
	if err := r.List(ctx, jobs); err != nil {
		t.Fatal(err)
	}
	if len(jobs.Items) > 0 {
		t.Fatal("deleted test retained Jobs")
	}
	configs := &corev1.ConfigMapList{}
	if err := r.List(ctx, configs, client.MatchingLabels{testUIDLabel: string(mt.UID)}); err != nil {
		t.Fatal(err)
	}
	if len(configs.Items) > 0 {
		t.Fatal("deleted test retained snapshots")
	}
}

func TestModelTestRejectsUnrelatedJobAndStaleResult(t *testing.T) {
	ctx := context.Background()
	r, mt, _ := testControllerFixture(t, "Isolated")
	testReconcile(t, r, mt, 3)
	unrelated := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: testName(mt), Namespace: mt.Namespace}}
	if err := r.Create(ctx, unrelated); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(mt)}); err == nil {
		t.Fatal("adopted unrelated Job")
	}
	r, mt, _ = testControllerFixture(t, "Isolated")
	testReconcile(t, r, mt, 4)
	testStartCandidate(t, r, mt)
	testReconcile(t, r, mt, 2)
	cm := &corev1.ConfigMap{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: mt.Namespace, Name: testName(mt) + "-result"}, cm); err != nil {
		t.Fatal(err)
	}
	yes := true
	cm.Immutable = &yes
	cm.Data = map[string]string{"result.json": `{"schemaVersion":"modeltest/v1","attemptID":"stale"}`}
	if err := r.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	testReconcile(t, r, mt, 1)
	if mt.Status.Phase != "Failed" || mt.Status.Conditions[0].Reason != "StaleResult" {
		t.Fatal("stale result accepted")
	}
}
