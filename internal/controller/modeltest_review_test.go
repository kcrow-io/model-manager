package controller

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	api "github.com/kcrow-io/model-manager/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The cache can still show the deployment before deletion has reached it.
type deletingTestDeployReader struct{ client.Reader }

func (r deletingTestDeployReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := r.Reader.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	if d, ok := obj.(*api.ModelDeploy); ok {
		now := metav1.Now()
		d.DeletionTimestamp = &now
	}
	return nil
}

func TestModelTestLatestDeletionPreventsIsolatedAuthorization(t *testing.T) {
	r, mt, _ := testControllerFixture(t, "Isolated")
	testReconcile(t, r, mt, 4)
	testStartCandidate(t, r, mt)
	r.APIReader = deletingTestDeployReader{Reader: r.Client}
	testReconcile(t, r, mt, 1)
	if mt.Status.Phase != "Failed" || mt.Status.Authorization != nil || mt.Status.Conditions[0].Reason != "DeployDeleted" {
		t.Fatalf("deleting latest deployment was authorized: %#v", mt.Status)
	}
	auth := &corev1.ConfigMap{}
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: mt.Namespace, Name: testName(mt) + "-auth"}, auth); err == nil {
		t.Fatal("published authorization for deleting deployment")
	}
}

// Simulate an informer that has not observed an execution Pod yet.
type hiddenTestPodsClient struct{ client.Client }

func (c hiddenTestPodsClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if p, ok := list.(*corev1.PodList); ok {
		p.Items = nil
		return nil
	}
	return c.Client.List(ctx, list, opts...)
}

func TestModelTestCleanupUsesLivePodsBeforeTerminalFreeze(t *testing.T) {
	ctx := context.Background()
	r, mt, _ := testControllerFixture(t, "Isolated")
	testReconcile(t, r, mt, 4)
	testStartCandidate(t, r, mt)
	testReconcile(t, r, mt, 2)
	pod := &corev1.Pod{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: mt.Namespace, Name: "execution"}, pod); err != nil {
		t.Fatal(err)
	}
	pod.Finalizers = []string{"test.example/hold"}
	if err := r.Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
	mt.Annotations = map[string]string{api.CancelAnnotation: "true"}
	if err := r.Update(ctx, mt); err != nil {
		t.Fatal(err)
	}
	live := r.Client
	r.APIReader = live
	r.Client = hiddenTestPodsClient{Client: live}
	testReconcile(t, r, mt, 1)
	if testTerminal(mt.Status.Phase) || mt.Status.FinishedAt != nil {
		t.Fatal("froze terminal status while a live execution Pod remains")
	}
	if err := live.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil || pod.DeletionTimestamp.IsZero() {
		t.Fatalf("live Pod was not selected for cleanup: %v", err)
	}
}

type failTestSummaryStatus struct{ client.SubResourceWriter }

func (w failTestSummaryStatus) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if mt, ok := obj.(*api.ModelTest); ok && mt.Status.ToolResult != nil {
		return errors.New("injected summary status failure")
	}
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

type failTestSummaryClient struct{ client.Client }

func (c failTestSummaryClient) Status() client.SubResourceWriter {
	return failTestSummaryStatus{SubResourceWriter: c.Client.Status()}
}

func TestModelTestPersistsSummaryBeforeDeletingExecution(t *testing.T) {
	ctx := context.Background()
	r, mt, _ := testControllerFixture(t, "Isolated")
	testReconcile(t, r, mt, 4)
	testStartCandidate(t, r, mt)
	testReconcile(t, r, mt, 2)
	result := TestExecutionResult{SchemaVersion: testSchema, ResourceUID: string(mt.UID), AttemptID: mt.Status.Attempt.ID, ToolImageDigest: r.ToolImage, RuntimeRevision: mt.Status.Execution.RuntimeRevision, SnapshotDigest: mt.Status.Authorization.SnapshotDigest, Phase: "Succeeded", Complete: true, Results: []api.TestCheckResult{{Task: "TextGeneration", Check: "MinimalRequest", Outcome: "Passed"}}}
	cm := &corev1.ConfigMap{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: mt.Namespace, Name: testName(mt) + "-result"}, cm); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	cm.Data = map[string]string{"result.json": string(raw)}
	cm.Immutable = &yes
	if err := r.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	live := r.Client
	r.Client = failTestSummaryClient{Client: live}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(mt)}); err == nil {
		t.Fatal("expected injected status failure")
	}
	job := &batchv1.Job{}
	if err := live.Get(ctx, client.ObjectKey{Namespace: mt.Namespace, Name: testName(mt)}, job); err != nil {
		t.Fatalf("deleted Job before summary became durable: %v", err)
	}
	if err := live.Get(ctx, client.ObjectKey{Namespace: mt.Namespace, Name: "execution"}, &corev1.Pod{}); err != nil {
		t.Fatalf("deleted Pod before summary became durable: %v", err)
	}
	r.Client = live
	testReconcile(t, r, mt, 1)
	if mt.Status.Phase != "Succeeded" || mt.Status.ToolResult == nil || len(mt.Status.Results) != 1 {
		t.Fatalf("summary did not recover after status failure: %#v", mt.Status)
	}
}
