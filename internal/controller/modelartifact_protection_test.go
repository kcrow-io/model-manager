package controller

import (
	"context"
	"testing"

	api "github.com/kcrow-io/model-manager/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"strings"
)

func TestArtifactActiveIsolatedTestProtectsDelete(t *testing.T) {
	r, a := artifactFixture(t)
	a.Spec.DeletionPolicy = "Delete"
	if err := r.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	artifactTick(t, r, a)
	artifactTick(t, r, a)
	run := &api.ModelTest{ObjectMeta: metav1.ObjectMeta{Name: "running", Namespace: a.Namespace}, Status: api.ModelTestStatus{Phase: "Running", Execution: &api.ExecutionSnapshot{Runtime: api.ResolvedRuntime{ArtifactRef: corev1.ObjectReference{UID: a.UID}}}}}
	if err := r.Create(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	artifactTick(t, r, a)
	pvc := &corev1.PersistentVolumeClaim{}
	key := types.NamespacedName{Namespace: a.Namespace, Name: artifactBase(a) + "-data"}
	if err := r.Get(context.Background(), key, pvc); err != nil {
		t.Fatal("active isolated test lost PVC", err)
	}
	if err := r.Delete(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	artifactTick(t, r, a)
	if err := r.Get(context.Background(), key, pvc); !apierrors.IsNotFound(err) {
		t.Fatalf("Delete did not remove PVC: %v", err)
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)}); err != nil {
		t.Fatal(err)
	}
}

func TestArtifactDeleteWaitsForWriterJobsAndPods(t *testing.T) {
	r, a := artifactFixture(t)
	a.Spec.DeletionPolicy = "Delete"
	if err := r.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		artifactTick(t, r, a)
	}
	jobs := artifactJobs(t, r)
	if len(jobs) != 1 {
		t.Fatal("missing preparation job")
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "writer", Namespace: a.Namespace, Labels: map[string]string{artifactUIDLabel: string(a.UID)}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	if err := r.Create(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	key := types.NamespacedName{Namespace: a.Namespace, Name: artifactBase(a) + "-data"}
	artifactTick(t, r, a)
	if len(artifactJobs(t, r)) != 0 {
		t.Fatal("writer job not stopped")
	}
	if err := r.Get(context.Background(), key, &corev1.PersistentVolumeClaim{}); err != nil {
		t.Fatal("PVC removed together with job", err)
	}
	artifactTick(t, r, a)
	if err := r.Get(context.Background(), key, &corev1.PersistentVolumeClaim{}); err != nil {
		t.Fatal("PVC removed while orphan writer active", err)
	}
	if err := r.Delete(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	artifactTick(t, r, a)
	if err := r.Get(context.Background(), key, &corev1.PersistentVolumeClaim{}); !apierrors.IsNotFound(err) {
		t.Fatal("PVC should be deleted after writers exit", err)
	}
}

func TestArtifactResultOwnershipAndDiskFailure(t *testing.T) {
	t.Run("labeled CM is not sufficient", func(t *testing.T) {
		r, a := artifactFixture(t)
		artifactTick(t, r, a)
		artifactTick(t, r, a)
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: artifactBase(a) + "-" + a.Status.Attempt.ID + "-resolve-result", Namespace: a.Namespace, Labels: map[string]string{artifactUIDLabel: string(a.UID)}}}
		if err := r.Create(context.Background(), cm); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)}); err == nil {
			t.Fatal("adopted CM without controller owner")
		}
	})
	t.Run("disk full", func(t *testing.T) {
		r, a := artifactFixture(t)
		artifactResolve(t, r, a)
		artifactTick(t, r, a)
		name := artifactBase(a) + "-" + a.Status.Attempt.ID + "-prepare"
		cm := &corev1.ConfigMap{}
		key := types.NamespacedName{Namespace: a.Namespace, Name: name + "-result"}
		if err := r.Get(context.Background(), key, cm); err != nil {
			t.Fatal(err)
		}
		cm.Data = map[string]string{"error": "write staging: no space left on device"}
		if err := r.Update(context.Background(), cm); err != nil {
			t.Fatal(err)
		}
		job := &batchv1.Job{}
		if err := r.Get(context.Background(), types.NamespacedName{Namespace: a.Namespace, Name: name}, job); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.Join(job.Spec.Template.Spec.InitContainers[0].Args, " "), "--report-errors-only") {
			t.Fatal("download failures not reported")
		}
		job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
		if err := r.Status().Update(context.Background(), job); err != nil {
			t.Fatal(err)
		}
		artifactTick(t, r, a)
		if a.Status.Phase != "Failed" || len(a.Status.Conditions) != 1 || a.Status.Conditions[0].Reason != "InsufficientStorage" {
			t.Fatalf("disk failure not explicit: %+v", a.Status)
		}
	})
}

func TestArtifactRetryWaitsForPreviousWriter(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(map[bool]string{false: "automatic", true: "explicit"}[explicit], func(t *testing.T) {
			r, a := artifactFixture(t)
			artifactResolve(t, r, a)
			artifactTick(t, r, a)
			a.Status.Phase = "Failed"
			if err := r.Status().Update(context.Background(), a); err != nil {
				t.Fatal(err)
			}
			oldAttempt := *a.Status.Attempt.DeepCopy()
			if explicit {
				a.Spec.RetryNonce = "retry"
				if err := r.Update(context.Background(), a); err != nil {
					t.Fatal(err)
				}
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "old-writer", Namespace: a.Namespace, Labels: map[string]string{artifactUIDLabel: string(a.UID)}, Finalizers: []string{"test/hold"}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
			if err := r.Create(context.Background(), pod); err != nil {
				t.Fatal(err)
			}
			if err := r.Delete(context.Background(), pod); err != nil {
				t.Fatal(err)
			}
			artifactTick(t, r, a)
			if a.Status.Phase != "Failed" || a.Status.Attempt.ID != oldAttempt.ID {
				t.Fatal("advanced retry while previous writer was terminating")
			}
			if err := r.Get(context.Background(), client.ObjectKeyFromObject(pod), pod); err != nil {
				t.Fatal(err)
			}
			pod.Finalizers = nil
			if err := r.Update(context.Background(), pod); err != nil {
				t.Fatal(err)
			}
			artifactTick(t, r, a)
			if a.Status.Phase != "Pending" || a.Status.Attempt.ID == oldAttempt.ID {
				t.Fatal("retry did not resume after previous writer exited")
			}
		})
	}
}

func TestArtifactReadyMissingPVCNeverRecreated(t *testing.T) {
	r, a := artifactFixture(t)
	artifactTick(t, r, a)
	artifactTick(t, r, a)
	a.Status.Phase = "Ready"
	if err := r.Status().Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	pvc := &corev1.PersistentVolumeClaim{}
	key := types.NamespacedName{Namespace: a.Namespace, Name: artifactBase(a) + "-data"}
	if err := r.Get(context.Background(), key, pvc); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(context.Background(), pvc); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)}); err == nil {
		t.Fatal("missing frozen storage not reported")
	}
	if err := r.Get(context.Background(), key, pvc); !apierrors.IsNotFound(err) {
		t.Fatal("recreated empty storage for Ready artifact")
	}
}
