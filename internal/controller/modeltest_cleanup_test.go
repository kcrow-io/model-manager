package controller

import (
	"context"
	"testing"

	api "github.com/kcrow-io/model-manager/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestModelTestDeletionWaitsForConfigMapFinalizer(t *testing.T) {
	ctx := context.Background()
	r, mt, _ := testControllerFixture(t, "Isolated")
	testReconcile(t, r, mt, 4)
	cm := &corev1.ConfigMap{}
	key := client.ObjectKey{Namespace: mt.Namespace, Name: testName(mt) + "-input"}
	if err := r.Get(ctx, key, cm); err != nil {
		t.Fatal(err)
	}
	cm.Finalizers = []string{"test.example/hold"}
	if err := r.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(ctx, mt); err != nil {
		t.Fatal(err)
	}
	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(mt)})
	if err != nil {
		t.Fatal(err)
	}
	if result.RequeueAfter == 0 {
		t.Fatal("did not retry pending ConfigMap deletion")
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(mt), mt); err != nil {
		t.Fatalf("removed ModelTest before dependent deletion completed: %v", err)
	}
	if err := r.Get(ctx, key, cm); err != nil {
		t.Fatal(err)
	}
	cm.Finalizers = nil
	if err := r.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(mt)}); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(mt), &api.ModelTest{}); err == nil {
		t.Fatal("ModelTest remained after all dependent deletion completed")
	}
}

func TestModelTestTerminalCleanupRetriesWithoutChangingStatus(t *testing.T) {
	ctx := context.Background()
	r, mt, _ := testControllerFixture(t, "Isolated")
	testReconcile(t, r, mt, 4)
	role := &rbacv1.Role{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: mt.Namespace, Name: testName(mt)}, role); err != nil {
		t.Fatal(err)
	}
	role.Finalizers = []string{"test.example/hold"}
	if err := r.Update(ctx, role); err != nil {
		t.Fatal(err)
	}
	mt.Annotations = map[string]string{api.CancelAnnotation: "true"}
	if err := r.Update(ctx, mt); err != nil {
		t.Fatal(err)
	}
	testReconcile(t, r, mt, 1)
	frozen := testHash(mt.Status)
	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(mt)})
	if err != nil {
		t.Fatal(err)
	}
	if result.RequeueAfter == 0 {
		t.Fatal("terminal cleanup did not retry pending RBAC deletion")
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(mt), mt); err != nil {
		t.Fatal(err)
	}
	if testHash(mt.Status) != frozen {
		t.Fatal("cleanup changed frozen terminal status")
	}
}
