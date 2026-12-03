package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestModelTestDoesNotPublishAuthorizationWithoutPod(t *testing.T) {
	ctx := context.Background()
	r, mt, _ := testControllerFixture(t, "Isolated")
	testReconcile(t, r, mt, 4)
	testStartCandidate(t, r, mt)
	testReconcile(t, r, mt, 1)
	pod := &corev1.Pod{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: mt.Namespace, Name: "execution"}, pod); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(ctx, pod); err != nil {
		t.Fatal(err)
	}
	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(mt)})
	if err != nil || result.RequeueAfter == 0 {
		t.Fatalf("missing Pod should delay publication: result=%#v error=%v", result, err)
	}
	if err := r.Get(ctx, client.ObjectKey{Namespace: mt.Namespace, Name: testName(mt) + "-auth"}, &corev1.ConfigMap{}); err == nil {
		t.Fatal("published authorization without Pod identity")
	}
}

func TestModelTestRestartDoesNotGrantReplacementPod(t *testing.T) {
	ctx := context.Background()
	r, mt, _ := testControllerFixture(t, "Isolated")
	testReconcile(t, r, mt, 4)
	testStartCandidate(t, r, mt)
	testReconcile(t, r, mt, 2)
	roleKey := client.ObjectKey{Namespace: mt.Namespace, Name: testName(mt)}
	role := &rbacv1.Role{}
	if err := r.Get(ctx, roleKey, role); err != nil {
		t.Fatal(err)
	}
	before := testHash(role.Rules)
	pod := &corev1.Pod{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: mt.Namespace, Name: "execution"}, pod); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(ctx, pod); err != nil {
		t.Fatal(err)
	}
	pod.ResourceVersion = ""
	pod.Name = "replacement"
	pod.UID = "replacement-uid"
	if err := r.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(mt)}); err == nil {
		t.Fatal("accepted replacement Pod for immutable authorization")
	}
	if err := r.Get(ctx, roleKey, role); err != nil {
		t.Fatal(err)
	}
	if testHash(role.Rules) != before {
		t.Fatal("granted replacement Pod observation before checking authorization identity")
	}
}
