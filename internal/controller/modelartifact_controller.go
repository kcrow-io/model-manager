package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	api "github.com/kcrow-io/model-manager/api/v1alpha1"
	"github.com/kcrow-io/model-manager/internal/artifact"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const artifactFinalizer = "models.modelmanager.io/artifact-protection"
const artifactUIDLabel = "models.modelmanager.io/artifact-uid"
const artifactMaxAttempts int32 = 3

type ModelArtifactReconciler struct {
	client.Client
	Scheme    *runtime.Scheme
	ToolImage string
}

func (r *ModelArtifactReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).For(&api.ModelArtifact{}).Owns(&batchv1.Job{}).Owns(&corev1.ConfigMap{}).Complete(r)
}

func artifactHash(s string) string {
	v := sha256.Sum256([]byte(s))
	return hex.EncodeToString(v[:])[:16]
}
func artifactBase(a *api.ModelArtifact) string { return "ma-" + artifactHash(string(a.UID)) }
func artifactAttempt(a *api.ModelArtifact, n int32) string {
	return fmt.Sprintf("%s-%d", artifactHash(string(a.UID)+"/"+a.Spec.RetryNonce), n)
}
func artifactModelPath(a *api.ModelArtifact) string {
	if a.Spec.ModelPath == "" {
		return "."
	}
	return string(a.Spec.ModelPath)
}
func artifactSource(a *api.ModelArtifact) artifact.Source {
	s := artifact.Source{Type: string(a.Spec.Source.Type), Repository: a.Spec.Source.Repository}
	if a.Status.ResolvedSource != nil {
		s.Commit = a.Status.ResolvedSource.Commit
	}
	return s
}
func (r *ModelArtifactReconciler) identity(a *api.ModelArtifact) artifact.Identity {
	return artifact.Identity{SchemaVersion: artifact.SchemaVersion, ResourceUID: string(a.UID), Attempt: a.Status.Attempt.ID, ToolVersion: r.ToolImage}
}
func artifactOwned(a *api.ModelArtifact, o client.Object) bool {
	return o.GetLabels()[artifactUIDLabel] == string(a.UID)
}
func (r *ModelArtifactReconciler) saveArtifact(ctx context.Context, a *api.ModelArtifact, phase api.ArtifactPhase, reason string) (ctrl.Result, error) {
	a.Status.Phase = phase
	a.Status.ObservedGeneration = a.Generation
	status := metav1.ConditionFalse
	if phase == "Ready" {
		status = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&a.Status.Conditions, metav1.Condition{Type: "Ready", Status: status, Reason: reason, Message: reason, ObservedGeneration: a.Generation})
	err := r.Status().Update(ctx, a)
	return ctrl.Result{RequeueAfter: 5 * time.Second}, err
}

func (r *ModelArtifactReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	a := &api.ModelArtifact{}
	if err := r.Get(ctx, req.NamespacedName, a); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !a.DeletionTimestamp.IsZero() {
		return r.deleteArtifact(ctx, a)
	}
	if !controllerutil.ContainsFinalizer(a, artifactFinalizer) {
		controllerutil.AddFinalizer(a, artifactFinalizer)
		return ctrl.Result{RequeueAfter: time.Second}, r.Update(ctx, a)
	}
	if err := r.artifactStorage(ctx, a); err != nil {
		return ctrl.Result{}, err
	}
	// Ready content is frozen: expansion and metadata maintenance must never launch another writer.
	if a.Status.Phase == "Ready" {
		return r.saveArtifact(ctx, a, "Ready", "Prepared")
	}
	if !strings.Contains(r.ToolImage, "@sha256:") {
		return r.saveArtifact(ctx, a, "Failed", "ToolImageMustBeDigestPinned")
	}
	// A failed Job may still have live or terminating Pods. Do not grant a new
	// attempt access to the same writable PVC until every previous process exited.
	if a.Status.Phase == "Failed" {
		pods := &corev1.PodList{}
		if err := r.List(ctx, pods, client.InNamespace(a.Namespace), client.MatchingLabels{artifactUIDLabel: string(a.UID)}); err != nil {
			return ctrl.Result{}, err
		}
		for _, p := range pods.Items {
			if p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed {
				return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
			}
		}
	}
	if a.Status.Attempt == nil || (a.Status.Phase == "Failed" && a.Status.Attempt.ID != artifactAttempt(a, a.Status.Attempt.Number)) {
		now := metav1.Now()
		a.Status.Attempt = &api.AttemptIdentity{ID: artifactAttempt(a, 1), Number: 1, StartedAt: &now}
		return r.saveArtifact(ctx, a, "Pending", "AttemptPersisted")
	}
	if a.Status.Phase == "Failed" {
		if a.Status.Attempt.Number >= artifactMaxAttempts {
			reason := "RetriesExhausted"
			if c := meta.FindStatusCondition(a.Status.Conditions, "Ready"); c != nil && c.Reason != "" {
				reason = c.Reason
			}
			return r.saveArtifact(ctx, a, "Failed", reason)
		}
		n := a.Status.Attempt.Number + 1
		now := metav1.Now()
		a.Status.Attempt = &api.AttemptIdentity{ID: artifactAttempt(a, n), Number: n, StartedAt: &now}
		return r.saveArtifact(ctx, a, "Pending", "RetryPersisted")
	}
	stage := "resolve"
	phase := api.ArtifactPhase("Resolving")
	if a.Status.ResolvedSource != nil {
		stage = "prepare"
		phase = "Downloading"
	}
	job, result, err := r.artifactJob(ctx, a, stage)
	if err != nil {
		return ctrl.Result{}, err
	}
	if a.Status.Attempt.JobRef == nil || a.Status.Attempt.JobRef.Name != job.Name {
		a.Status.Attempt.JobRef = &corev1.ObjectReference{Kind: "Job", Namespace: a.Namespace, Name: job.Name, UID: job.UID}
		return r.saveArtifact(ctx, a, phase, "JobCreated")
	}
	// A result alone is not proof of Job success; reject failed or still-running producers.
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
			reason := "JobFailed"
			// Only classify known-safe errors; arbitrary tool/SDK strings may contain credentials.
			text := strings.ToLower(result.Data["error"])
			if strings.Contains(text, "no space left") || strings.Contains(text, "enospc") || strings.Contains(text, "disk full") {
				reason = "InsufficientStorage"
			} else if text != "" {
				reason = "ToolExecutionFailed"
			}
			return r.saveArtifact(ctx, a, "Failed", reason)
		}
	}
	done := false
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobComplete && c.Status == corev1.ConditionTrue {
			done = true
		}
	}
	if !done {
		if stage == "prepare" {
			pods := &corev1.PodList{}
			if err := r.List(ctx, pods, client.InNamespace(a.Namespace), client.MatchingLabels{"batch.kubernetes.io/job-name": job.Name}); err != nil {
				return ctrl.Result{}, err
			}
			for _, p := range pods.Items {
				if metav1.IsControlledBy(&p, job) {
					for _, c := range p.Status.ContainerStatuses {
						if c.Name == "publish" && (c.State.Running != nil || c.State.Terminated != nil) {
							phase = "Scanning"
						}
					}
				}
			}
		}
		return r.saveArtifact(ctx, a, phase, "JobRunning")
	}
	raw := result.Data["result.json"]
	if len(raw) == 0 || len(raw) > 512*1024 {
		return r.saveArtifact(ctx, a, "Failed", "MissingOrOversizedResult")
	}
	if stage == "resolve" {
		var out artifact.ResolveResult
		if json.Unmarshal([]byte(raw), &out) != nil || out.Identity != r.identity(a) || out.Source.Type != string(a.Spec.Source.Type) || out.Source.Repository != a.Spec.Source.Repository || !artifactCommit(out.Source.Commit) {
			return r.saveArtifact(ctx, a, "Failed", "InvalidResolveResult")
		}
		a.Status.ResolvedSource = &api.ResolvedSource{Type: a.Spec.Source.Type, Repository: a.Spec.Source.Repository, Commit: out.Source.Commit, ResolvedAt: metav1.Now()}
		a.Status.Attempt.JobRef = nil
		// This status write is the linearization point. No download Job exists until a later reconcile observes it.
		return r.saveArtifact(ctx, a, "Downloading", "CommitPersisted")
	}
	var out artifact.PublishResult
	if json.Unmarshal([]byte(raw), &out) != nil || out.Identity != r.identity(a) || out.Source != artifactSource(a) || out.ModelPath != artifactModelPath(a) || out.ArtifactPath != "/work/artifact" || out.ManifestPath != "/work/metadata/manifest.json" || out.ScanPath != "/work/metadata/scan.json" || !artifactDigest(out.ManifestSHA256) || out.FileCount < 1 || out.TotalBytes < 0 {
		return r.saveArtifact(ctx, a, "Failed", "InvalidPublishResult")
	}
	if out.Scan == nil || out.Scan.Identity != out.Identity || out.Scan.Source != out.Source || out.Scan.ManifestSHA256 != out.ManifestSHA256 || out.Scan.FileCount != out.FileCount || out.Scan.TotalBytes != out.TotalBytes || out.Scan.ModelPath != out.ModelPath || out.Scan.RulesVersion != artifact.RulesVersion {
		return r.saveArtifact(ctx, a, "Failed", "InvalidScanSummary")
	}
	artifactScanStatus(a, out.Scan, r.ToolImage)
	// Freeze the transport before accepting Ready; a Job credential cannot later replace the accepted output.
	if result.Immutable == nil || !*result.Immutable {
		yes := true
		result.Immutable = &yes
		if err := r.Update(ctx, result); err != nil {
			return ctrl.Result{}, err
		}
	}
	digest := sha256.Sum256([]byte(raw))
	a.Status.ToolResult = &api.ToolResultReference{SchemaVersion: artifact.SchemaVersion, AttemptID: out.Attempt, ResourceUID: out.ResourceUID, ToolImageDigest: r.ToolImage, SummaryRef: &api.SnapshotReference{Ref: corev1.ObjectReference{Kind: "ConfigMap", Namespace: result.Namespace, Name: result.Name, UID: result.UID}, Digest: hex.EncodeToString(digest[:])}, ReportPath: "metadata/scan.json", Complete: true}
	a.Status.Content = &api.ArtifactContent{FileCount: int64(out.FileCount), TotalBytes: out.TotalBytes, ManifestDigest: out.ManifestSHA256, ManifestPath: "metadata/manifest.json", ModelEntry: api.RelativePath(out.ModelPath)}
	return r.saveArtifact(ctx, a, "Ready", "Prepared")
}

func artifactCommit(s string) bool {
	if len(s) != 40 {
		return false
	}
	_, e := hex.DecodeString(s)
	return e == nil && s == strings.ToLower(s)
}
func artifactDigest(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, e := hex.DecodeString(s)
	return e == nil && s == strings.ToLower(s)
}

func (r *ModelArtifactReconciler) artifactStorage(ctx context.Context, a *api.ModelArtifact) error {
	name := artifactBase(a) + "-data"
	p := &corev1.PersistentVolumeClaim{}
	err := r.Get(ctx, types.NamespacedName{Namespace: a.Namespace, Name: name}, p)
	if apierrors.IsNotFound(err) {
		if a.Status.Storage != nil || a.Status.Phase == "Ready" {
			return fmt.Errorf("artifact PVC disappeared; refusing to recreate frozen storage")
		}
		p = &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: a.Namespace, Labels: map[string]string{artifactUIDLabel: string(a.UID)}}, Spec: corev1.PersistentVolumeClaimSpec{AccessModes: a.Spec.Storage.AccessModes, StorageClassName: a.Spec.Storage.StorageClassName, Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: a.Spec.Storage.Size}}}}
		if err = r.Create(ctx, p); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if !artifactOwned(a, p) || len(p.OwnerReferences) > 0 || (a.Status.Storage != nil && a.Status.Storage.PVCRef.UID != p.UID) {
		return fmt.Errorf("refusing to adopt unrelated or replaced PVC %s", name)
	}
	current := p.Spec.Resources.Requests[corev1.ResourceStorage]
	if a.Spec.Storage.Size.Cmp(current) > 0 {
		p.Spec.Resources.Requests[corev1.ResourceStorage] = a.Spec.Storage.Size
		if err := r.Update(ctx, p); err != nil {
			return err
		}
	}
	state := ""
	actual := p.Status.Capacity[corev1.ResourceStorage]
	if actual.Cmp(a.Spec.Storage.Size) < 0 {
		state = "Pending"
	}
	for _, c := range p.Status.Conditions {
		if c.Status == corev1.ConditionTrue {
			state = string(c.Type)
		}
	}
	a.Status.Storage = &api.ArtifactStorageStatus{PVCRef: corev1.ObjectReference{Kind: "PersistentVolumeClaim", Namespace: p.Namespace, Name: p.Name, UID: p.UID}, RequestedCapacity: a.Spec.Storage.Size, ActualCapacity: actual, ExpansionState: state}
	return nil
}

func (r *ModelArtifactReconciler) deleteArtifact(ctx context.Context, a *api.ModelArtifact) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(a, artifactFinalizer) {
		return ctrl.Result{}, nil
	}
	ds := &api.ModelDeployList{}
	if err := r.List(ctx, ds, client.InNamespace(a.Namespace)); err != nil {
		return ctrl.Result{}, err
	}
	for _, d := range ds.Items {
		if d.Spec.ArtifactRef.Name == a.Name {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
	}
	ts := &api.ModelTestList{}
	if err := r.List(ctx, ts, client.InNamespace(a.Namespace)); err != nil {
		return ctrl.Result{}, err
	}
	for _, t := range ts.Items {
		if t.Status.Phase == "Succeeded" || t.Status.Phase == "Failed" || t.Status.Phase == "Cancelled" || t.Status.Phase == "TimedOut" {
			continue
		}
		if t.Status.Execution != nil && (t.Status.Execution.Runtime.ArtifactRef.UID == a.UID || t.Status.Execution.Runtime.ArtifactRef.Name == a.Name) {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		// Preparing and online tests can still hold the deployment identity even
		// before (or independently of) a frozen execution snapshot.
		d := &api.ModelDeploy{}
		err := r.Get(ctx, types.NamespacedName{Namespace: a.Namespace, Name: t.Spec.DeployRef.Name}, d)
		if err == nil && d.Spec.ArtifactRef.Name == a.Name {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		if err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
	}
	jobs := &batchv1.JobList{}
	if err := r.List(ctx, jobs, client.InNamespace(a.Namespace), client.MatchingLabels{artifactUIDLabel: string(a.UID)}); err != nil {
		return ctrl.Result{}, err
	}
	if len(jobs.Items) > 0 {
		for i := range jobs.Items {
			if !metav1.IsControlledBy(&jobs.Items[i], a) {
				return ctrl.Result{}, fmt.Errorf("refusing to delete unrelated artifact Job")
			}
			if err := r.Delete(ctx, &jobs.Items[i], client.PropagationPolicy(metav1.DeletePropagationForeground)); err != nil && !apierrors.IsNotFound(err) {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	// Foreground deletion normally waits for Pods, but explicitly guard orphaned
	// or externally-finalized Pods as well: no PVC deletion while a writer exists.
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.InNamespace(a.Namespace), client.MatchingLabels{artifactUIDLabel: string(a.UID)}); err != nil {
		return ctrl.Result{}, err
	}
	for _, p := range pods.Items {
		if p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
	}
	if a.Spec.DeletionPolicy == "Delete" {
		p := &corev1.PersistentVolumeClaim{}
		err := r.Get(ctx, types.NamespacedName{Namespace: a.Namespace, Name: artifactBase(a) + "-data"}, p)
		if err == nil {
			if !artifactOwned(a, p) || (a.Status.Storage != nil && a.Status.Storage.PVCRef.UID != p.UID) {
				return ctrl.Result{}, fmt.Errorf("refusing to delete unrelated PVC")
			}
			if err = r.Delete(ctx, p); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
	}
	controllerutil.RemoveFinalizer(a, artifactFinalizer)
	return ctrl.Result{}, r.Update(ctx, a)
}
