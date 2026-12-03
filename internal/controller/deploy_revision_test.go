package controller

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestDeploySameContentRefreshKeepsRevision(t *testing.T) {
	r, key := deployFixture(t)
	deployStep(t, r, key)
	d := deployStep(t, r, key)
	revision := d.Status.DesiredRevision
	d.Spec.Runtime.RefreshNonce = "again"
	deploySave(t, r, d)
	d = deployStep(t, r, key)
	if d.Status.DesiredRevision != revision {
		t.Fatal("same content refresh changed runtime revision")
	}
}

func TestDeploySameKindUpdateWaitsForAllOldPods(t *testing.T) {
	ctx := context.Background()
	r, key := deployFixture(t)
	deployStep(t, r, key)
	d := deployStep(t, r, key)
	old := d.Status.DesiredRevision
	oldRecord := d.Status.ResolvedRuntime.Snapshots[len(d.Status.ResolvedRuntime.Snapshots)-1].Ref.Name
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "old", Namespace: key.Namespace, Labels: map[string]string{deployUIDLabel: string(d.UID), deployRevisionLabel: old}}}
	if err := r.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	d.Spec.Serving.ServedModelName = "updated"
	deploySave(t, r, d)
	deployStep(t, r, key)
	deployStep(t, r, key)
	w := &appsv1.Deployment{}
	deployRead(t, r, key, w)
	if *w.Spec.Replicas != 0 || w.Spec.Template.Labels[deployRevisionLabel] != old {
		t.Fatal("updated template before old Pod exited")
	}
	deployRead(t, r, client.ObjectKey{Namespace: key.Namespace, Name: oldRecord}, &corev1.ConfigMap{})
	if err := r.Delete(ctx, pod); err != nil {
		t.Fatal(err)
	}
	d = deployStep(t, r, key)
	deployRead(t, r, key, w)
	if *w.Spec.Replicas != 1 || w.Spec.Template.Labels[deployRevisionLabel] != d.Status.DesiredRevision {
		t.Fatal("new runtime not restored after stop")
	}
	if err := r.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: oldRecord}, &corev1.ConfigMap{}); err == nil {
		t.Fatal("obsolete snapshot not collected after old Pod exit")
	}
}

func TestDeployRejectsUnrelatedWorkloadAndSnapshot(t *testing.T) {
	ctx := context.Background()
	r, key := deployFixture(t)
	w := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}
	if err := r.Create(ctx, w); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, requestForDeploy(key)); err == nil {
		t.Fatal("unrelated workload taken over")
	}
	deployRead(t, r, key, w)
	if len(w.OwnerReferences) > 0 {
		t.Fatal("workload mutated")
	}
	r, key = deployFixture(t)
	d := deployStep(t, r, key)
	snap := &corev1.ConfigMap{}
	deployRead(t, r, client.ObjectKey{Namespace: key.Namespace, Name: d.Status.ResolvedRuntime.Snapshots[0].Ref.Name}, snap)
	snap.OwnerReferences = nil
	deploySave(t, r, snap)
	d = deployStep(t, r, key)
	if len(d.Status.Conditions) == 0 || d.Status.Conditions[0].Reason != "InvalidRuntime" {
		t.Fatal("unowned snapshot accepted")
	}
	if err := r.Get(ctx, key, &appsv1.Deployment{}); err == nil {
		t.Fatal("workload created with untrusted snapshot")
	}
}

func TestDeployRejectsReplacedArtifactPVC(t *testing.T) {
	ctx := context.Background()
	r, key := deployFixture(t)
	pvc := &corev1.PersistentVolumeClaim{}
	pkey := client.ObjectKey{Namespace: key.Namespace, Name: "model-pvc"}
	deployRead(t, r, pkey, pvc)
	if err := r.Delete(ctx, pvc); err != nil {
		t.Fatal(err)
	}
	pvc = &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: pkey.Name, Namespace: pkey.Namespace, UID: "unrelated-pvc"}}
	if err := r.Create(ctx, pvc); err != nil {
		t.Fatal(err)
	}
	d := deployStep(t, r, key)
	if len(d.Status.Conditions) == 0 || d.Status.Conditions[0].Reason != "ArtifactStorageMismatch" {
		t.Fatal("replaced PVC accepted")
	}
	if err := r.Get(ctx, key, &appsv1.Deployment{}); err == nil {
		t.Fatal("workload mounted replaced PVC")
	}
}

func TestDeployGeneratedMetadataMeetsKubernetesValidation(t *testing.T) {
	r, key := deployFixture(t)
	deployStep(t, r, key)
	d := deployStep(t, r, key)
	objects := []client.Object{&corev1.Service{}, &appsv1.Deployment{}}
	for _, o := range objects {
		deployRead(t, r, key, o)
		if errs := apivalidation.ValidateObjectMetaAccessor(o, true, apivalidation.NameIsDNSSubdomain, field.NewPath("metadata")); len(errs) > 0 {
			t.Fatal(errs)
		}
	}
	work := objects[1].(*appsv1.Deployment)
	check := func(p corev1.PodTemplateSpec) {
		t.Helper()
		for k, v := range p.Labels {
			if errs := validation.IsQualifiedName(k); len(errs) > 0 {
				t.Fatal(errs)
			}
			if errs := validation.IsValidLabelValue(v); len(errs) > 0 {
				t.Fatal(errs)
			}
		}
		for _, v := range p.Spec.Volumes {
			if errs := validation.IsDNS1123Label(v.Name); len(errs) > 0 {
				t.Fatal(errs)
			}
		}
	}
	check(work.Spec.Template)
	d.Spec.Workload.Kind = "StatefulSet"
	deploySave(t, r, d)
	deployStep(t, r, key)
	deployStep(t, r, key)
	deployStep(t, r, key)
	sts := &appsv1.StatefulSet{}
	deployRead(t, r, key, sts)
	if errs := apivalidation.ValidateObjectMetaAccessor(sts, true, apivalidation.NameIsDNSSubdomain, field.NewPath("metadata")); len(errs) > 0 {
		t.Fatal(errs)
	}
	check(sts.Spec.Template)
	list := &corev1.ConfigMapList{}
	if err := r.List(context.Background(), list); err != nil {
		t.Fatal(err)
	}
	for i := range list.Items {
		if errs := apivalidation.ValidateObjectMetaAccessor(&list.Items[i], true, apivalidation.NameIsDNSSubdomain, field.NewPath("metadata")); len(errs) > 0 {
			t.Fatal(errs)
		}
	}
}

// Keep test requests local to deployment tests, avoiding controller-shared helpers.
func requestForDeploy(key client.ObjectKey) ctrl.Request { return ctrl.Request{NamespacedName: key} }
