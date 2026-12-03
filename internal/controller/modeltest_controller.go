package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"reflect"
	"strings"
	"time"

	api "github.com/kcrow-io/model-manager/api/v1alpha1"
	engine "github.com/kcrow-io/model-manager/internal/runtime"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const testFinalizer = "models.modelmanager.io/test-cleanup"
const testUIDLabel = "models.modelmanager.io/test-uid"
const testAttemptLabel = "models.modelmanager.io/test-attempt"
const testSchema = "modeltest/v1"

// ModelTestReconciler never grants a tool permission to mutate a CRD.
type ModelTestReconciler struct {
	client.Client
	Scheme    *runtime.Scheme
	APIReader client.Reader
	ToolImage string
}

// TestExecutionRequest is the immutable, controller-to-tool execution contract.
type TestExecutionRequest struct {
	SchemaVersion     string                `json:"schemaVersion"`
	ResourceUID       string                `json:"resourceUID"`
	AttemptID         string                `json:"attemptID"`
	ToolImageDigest   string                `json:"toolImageDigest"`
	Namespace         string                `json:"namespace"`
	AuthorizationName string                `json:"authorizationName"`
	ResultName        string                `json:"resultName"`
	Deadline          metav1.Time           `json:"deadline"`
	Spec              api.ModelTestSpec     `json:"spec"`
	Execution         api.ExecutionSnapshot `json:"execution"`
	ServedModelName   string                `json:"servedModelName"`
	BaseURL           string                `json:"baseURL"`
	TargetPodIP       string                `json:"targetPodIP,omitempty"`
}

type TestExecutionResult struct {
	SchemaVersion   string                `json:"schemaVersion"`
	ResourceUID     string                `json:"resourceUID"`
	AttemptID       string                `json:"attemptID"`
	ToolImageDigest string                `json:"toolImageDigest"`
	RuntimeRevision string                `json:"runtimeRevision"`
	SnapshotDigest  string                `json:"snapshotDigest"`
	Phase           api.TestPhase         `json:"phase"`
	Results         []api.TestCheckResult `json:"results"`
	Artifacts       []api.ResultArtifact  `json:"artifacts"`
	ReportPath      string                `json:"reportPath"`
	Digest          string                `json:"digest"`
	Complete        bool                  `json:"complete"`
}

func (r *ModelTestReconciler) testReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *ModelTestReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.APIReader = mgr.GetAPIReader()
	return ctrl.NewControllerManagedBy(mgr).For(&api.ModelTest{}).Owns(&batchv1.Job{}).Owns(&corev1.ConfigMap{}).Complete(r)
}

func testTerminal(p api.TestPhase) bool {
	return p == "Succeeded" || p == "Failed" || p == "Cancelled" || p == "TimedOut"
}
func testHash(v any) string {
	b, _ := json.Marshal(v)
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
func testName(t *api.ModelTest) string {
	return "mt-" + testHash(string(t.UID))[:16] + fmt.Sprintf("-%d", t.Status.Attempt.Number)
}
func testRef(o client.Object, kind string) corev1.ObjectReference {
	return corev1.ObjectReference{APIVersion: "v1", Kind: kind, Namespace: o.GetNamespace(), Name: o.GetName(), UID: o.GetUID()}
}
func testDuration(v api.PositiveDuration, fallback time.Duration) time.Duration {
	d, e := time.ParseDuration(string(v))
	if e != nil || d <= 0 {
		return fallback
	}
	return d
}
func (r *ModelTestReconciler) testStatus(ctx context.Context, t *api.ModelTest) error {
	return r.Status().Update(ctx, t)
}
func testCondition(t *api.ModelTest, reason, message string) {
	meta.SetStatusCondition(&t.Status.Conditions, metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Reason: reason, Message: message, ObservedGeneration: t.Generation})
}

func (r *ModelTestReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	t := &api.ModelTest{}
	if err := r.Get(ctx, req.NamespacedName, t); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !t.DeletionTimestamp.IsZero() {
		done, err := r.testCleanup(ctx, t, true)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !done {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		if controllerutil.RemoveFinalizer(t, testFinalizer) {
			return ctrl.Result{}, r.Update(ctx, t)
		}
		return ctrl.Result{}, nil
	}
	if !controllerutil.ContainsFinalizer(t, testFinalizer) {
		controllerutil.AddFinalizer(t, testFinalizer)
		return ctrl.Result{Requeue: true}, r.Update(ctx, t)
	}
	if testTerminal(t.Status.Phase) {
		done, err := r.testCleanup(ctx, t, false)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !done {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		return ctrl.Result{}, nil
	}
	now := metav1.Now()
	if t.Status.Deadline == nil {
		origin := t.CreationTimestamp.Time
		if origin.IsZero() {
			origin = now.Time
		}
		deadline := metav1.NewTime(origin.Add(testDuration(t.Spec.Timeout.Total, time.Hour)))
		t.Status.Deadline = &deadline
		t.Status.Phase = "Pending"
		t.Status.ObservedGeneration = t.Generation
		return ctrl.Result{Requeue: true}, r.testStatus(ctx, t)
	}
	if t.Annotations[api.CancelAnnotation] == "true" || t.Status.CancelAcceptedAt != nil {
		if t.Status.CancelAcceptedAt == nil {
			t.Status.CancelAcceptedAt = &now
			if err := r.testStatus(ctx, t); err != nil {
				return ctrl.Result{}, err
			}
		}
		return r.testFinish(ctx, t, "Cancelled", "Cancelled", "Cancellation accepted; report archival is best effort")
	}
	if !now.Before(t.Status.Deadline) {
		return r.testFinish(ctx, t, "TimedOut", "DeadlineExceeded", "Total deadline exceeded; logs may be incomplete")
	}
	if t.Status.Phase == "Running" {
		return r.testRunning(ctx, t)
	}
	if !strings.Contains(r.ToolImage, "@sha256:") {
		return r.testFinish(ctx, t, "Failed", "InvalidToolImage", "Tool image must be pinned by digest")
	}
	d := &api.ModelDeploy{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: t.Namespace, Name: t.Spec.DeployRef.Name}, d); err != nil {
		if apierrors.IsNotFound(err) {
			return r.testFinish(ctx, t, "Failed", "DeployNotFound", "Referenced deployment does not exist")
		}
		return ctrl.Result{}, err
	}
	if !d.DeletionTimestamp.IsZero() {
		return r.testFinish(ctx, t, "Failed", "DeployDeleted", "Referenced deployment is deleting")
	}
	if t.Status.Attempt != nil && t.Status.Execution != nil && (t.Status.Execution.DeployRef.UID != d.UID || t.Status.Execution.DeployGeneration != d.Generation || t.Status.Execution.RuntimeRevision != d.Status.DesiredRevision) {
		done, err := r.testCleanup(ctx, t, true)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !done {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		t.Status.Attempt = &api.AttemptIdentity{Number: t.Status.Attempt.Number + 1}
		t.Status.Execution = nil
		t.Status.Authorization = nil
		t.Status.Attempt.ID = testHash(fmt.Sprintf("%s/%d", t.UID, t.Status.Attempt.Number))[:40]
		return ctrl.Result{Requeue: true}, r.testStatus(ctx, t)
	}
	if d.Status.ObservedGeneration != d.Generation || d.Status.DesiredRevision == "" || d.Status.ResolvedRuntime == nil {
		return r.testWait(ctx, t, "WaitingForRevision", "Waiting for latest deployment configuration")
	}
	current, err := r.testCurrentSnapshot(ctx, d)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !current {
		return r.testWait(ctx, t, "WaitingForRevision", "Current spec has no matching resolved runtime snapshot")
	}
	if t.Spec.Mode != "Isolated" && (d.Spec.Suspend || !d.Status.Available || d.Status.ActiveRevision != d.Status.DesiredRevision) {
		return r.testWait(ctx, t, "WaitingForTarget", "Latest deployment revision is not available")
	}
	if t.Status.Attempt == nil {
		t.Status.Attempt = &api.AttemptIdentity{Number: 1, ID: testHash(string(t.UID) + "/1")}
		t.Status.Phase = "Preparing"
		return ctrl.Result{Requeue: true}, r.testStatus(ctx, t)
	}
	if t.Status.Execution == nil {
		// Recover resources created before a failed status CAS or controller crash.
		input := &corev1.ConfigMap{}
		e := r.Get(ctx, types.NamespacedName{Namespace: t.Namespace, Name: testName(t) + "-input"}, input)
		if e == nil {
			if err := testOwned(t, input); err != nil {
				return ctrl.Result{}, err
			}
			var saved TestExecutionRequest
			if err := json.Unmarshal([]byte(input.Data["request.json"]), &saved); err != nil {
				return ctrl.Result{}, err
			}
			if saved.ResourceUID != string(t.UID) || saved.AttemptID != t.Status.Attempt.ID {
				return ctrl.Result{}, fmt.Errorf("candidate input identity mismatch")
			}
			if saved.Execution.DeployRef.UID != d.UID || saved.Execution.DeployGeneration != d.Generation || saved.Execution.RuntimeRevision != d.Status.DesiredRevision {
				done, err := r.testCleanup(ctx, t, true)
				if err != nil {
					return ctrl.Result{}, err
				}
				if !done {
					return ctrl.Result{RequeueAfter: time.Second}, nil
				}
				t.Status.Attempt.Number++
				t.Status.Attempt.ID = testHash(fmt.Sprintf("%s/%d", t.UID, t.Status.Attempt.Number))[:40]
				return ctrl.Result{Requeue: true}, r.testStatus(ctx, t)
			}
			job := &batchv1.Job{}
			if err := r.Get(ctx, types.NamespacedName{Namespace: t.Namespace, Name: testName(t)}, job); err == nil {
				if err := testOwned(t, job); err != nil {
					return ctrl.Result{}, err
				}
				t.Status.Execution = &saved.Execution
				ref := testRef(job, "Job")
				ref.APIVersion = "batch/v1"
				t.Status.Attempt.JobRef = &ref
				return ctrl.Result{Requeue: true}, r.testStatus(ctx, t)
			} else if !apierrors.IsNotFound(err) {
				return ctrl.Result{}, err
			}
		} else if !apierrors.IsNotFound(e) {
			return ctrl.Result{}, e
		}
		return r.testPrepare(ctx, t, d)
	}
	job := &batchv1.Job{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: t.Namespace, Name: testName(t)}, job); err != nil {
		// No replacement of a once-created Job: missing execution resources are failure, not a rerun.
		if apierrors.IsNotFound(err) {
			return r.testFinish(ctx, t, "Failed", "JobLost", "Candidate Job disappeared")
		}
		return ctrl.Result{}, err
	}
	if err := testOwned(t, job); err != nil {
		return ctrl.Result{}, err
	}
	if testJobFailed(job) {
		return r.testFinish(ctx, t, "Failed", "PreparationFailed", "Candidate Job failed before authorization")
	}
	ready, err := r.testCandidateStarted(ctx, t, job)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !ready {
		return r.testWait(ctx, t, "WaitingForPod", "Waiting for image pulls, mounts and controlled containers to start")
	}
	// Re-read immediately before durable authorization. A candidate is never authorized from a stale generation.
	latest := &api.ModelDeploy{}
	if err := r.testReader().Get(ctx, client.ObjectKeyFromObject(d), latest); err != nil {
		return ctrl.Result{}, err
	}
	if !latest.DeletionTimestamp.IsZero() {
		return r.testFinish(ctx, t, "Failed", "DeployDeleted", "Referenced deployment is deleting")
	}
	if latest.UID != d.UID || latest.Generation != t.Status.Execution.DeployGeneration || latest.Status.ObservedGeneration != latest.Generation || latest.Status.DesiredRevision != t.Status.Execution.RuntimeRevision {
		return ctrl.Result{Requeue: true}, nil
	}
	current, err = r.testCurrentSnapshot(ctx, latest)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !current {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	if t.Spec.Mode != "Isolated" {
		if err := r.testTarget(ctx, t, latest); err != nil {
			return r.testFinish(ctx, t, "Failed", "TargetChanged", err.Error())
		}
	}
	t.Status.Phase = "Running"
	t.Status.StartedAt = &now
	t.Status.Authorization = &api.ExecutionAuthorization{AttemptID: t.Status.Attempt.ID, RuntimeRevision: t.Status.Execution.RuntimeRevision, SnapshotDigest: testHash(t.Status.Execution), AuthorizedAt: now}
	// This status write is the durable execution linearization point. Publishing auth happens only afterwards.
	return ctrl.Result{Requeue: true}, r.testStatus(ctx, t)
}

func (r *ModelTestReconciler) testWait(ctx context.Context, t *api.ModelTest, reason, message string) (ctrl.Result, error) {
	before := t.DeepCopy()
	t.Status.Phase = "Preparing"
	testCondition(t, reason, message)
	if !reflect.DeepEqual(before.Status, t.Status) {
		if err := r.testStatus(ctx, t); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
}
func testOwned(t *api.ModelTest, o client.Object) error {
	if !metav1.IsControlledBy(o, t) || o.GetLabels()[testUIDLabel] != string(t.UID) {
		return fmt.Errorf("refuse to adopt unrelated %T %s", o, o.GetName())
	}
	return nil
}
func (r *ModelTestReconciler) testCreate(ctx context.Context, t *api.ModelTest, o client.Object) error {
	o.SetNamespace(t.Namespace)
	o.SetLabels(map[string]string{testUIDLabel: string(t.UID), testAttemptLabel: t.Status.Attempt.ID})
	if err := controllerutil.SetControllerReference(t, o, r.Scheme); err != nil {
		return err
	}
	err := r.Create(ctx, o)
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	desired := o.DeepCopyObject().(client.Object)
	if err = r.Get(ctx, client.ObjectKeyFromObject(o), o); err != nil {
		return err
	}
	if err = testOwned(t, o); err != nil {
		return err
	}
	if o.GetLabels()[testAttemptLabel] != t.Status.Attempt.ID {
		return fmt.Errorf("execution identity mismatch for %s", o.GetName())
	}
	switch v := o.(type) {
	case *corev1.ConfigMap:
		w := desired.(*corev1.ConfigMap)
		if w.Immutable != nil && *w.Immutable && (!reflect.DeepEqual(v.Data, w.Data) || !reflect.DeepEqual(v.BinaryData, w.BinaryData) || v.Immutable == nil || !*v.Immutable) {
			return fmt.Errorf("immutable input collision %s", v.Name)
		}
	}
	return nil
}

// testCurrentSnapshot rejects old resolved state even if a deploy controller has
// already observed an invalid or suspended spec update.
func (r *ModelTestReconciler) testCurrentSnapshot(ctx context.Context, d *api.ModelDeploy) (bool, error) {
	if d.Status.ResolvedRuntime == nil {
		return false, nil
	}
	for _, ref := range d.Status.ResolvedRuntime.Snapshots {
		cm := &corev1.ConfigMap{}
		if err := r.testReader().Get(ctx, types.NamespacedName{Namespace: d.Namespace, Name: ref.Ref.Name}, cm); err != nil {
			return false, err
		}
		if raw, ok := cm.Data["spec.json"]; ok {
			if cm.UID != ref.Ref.UID || cm.Immutable == nil || !*cm.Immutable {
				return false, fmt.Errorf("invalid runtime spec snapshot")
			}
			var spec api.ModelDeploySpec
			if err := json.Unmarshal([]byte(raw), &spec); err != nil {
				return false, err
			}
			desired := d.Spec
			desired.Suspend = false
			spec.Suspend = false
			return testHash(spec) == testHash(desired), nil
		}
	}
	// A runtime without a persisted spec record is not executable.
	return false, nil
}

func (r *ModelTestReconciler) testPrepare(ctx context.Context, t *api.ModelTest, d *api.ModelDeploy) (ctrl.Result, error) {
	a := &api.ModelArtifact{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: t.Namespace, Name: d.Spec.ArtifactRef.Name}, a); err != nil {
		return ctrl.Result{}, err
	}
	if a.Status.Phase != "Ready" || a.Status.Storage == nil || a.Status.Content == nil {
		return r.testWait(ctx, t, "WaitingForArtifact", "Artifact is not Ready")
	}
	if a.UID != d.Status.ResolvedRuntime.ArtifactRef.UID || a.Status.Content.ManifestDigest != d.Status.ResolvedRuntime.ArtifactDigest {
		return r.testWait(ctx, t, "WaitingForArtifactRevision", "Artifact identity does not match runtime")
	}
	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: t.Namespace, Name: a.Status.Storage.PVCRef.Name}, pvc); err != nil {
		return ctrl.Result{}, err
	}
	if pvc.UID != a.Status.Storage.PVCRef.UID {
		return r.testFinish(ctx, t, "Failed", "PVCChanged", "Artifact PVC identity changed")
	}
	ex := api.ExecutionSnapshot{DeployRef: testRef(d, "ModelDeploy"), DeployGeneration: d.Generation, RuntimeRevision: d.Status.DesiredRevision, Runtime: *d.Status.ResolvedRuntime, ToolImageDigest: r.ToolImage}
	ex.DeployRef.APIVersion = api.GroupVersion.String()
	for _, c := range d.Spec.Serving.Capabilities {
		if len(t.Spec.Tasks) == 0 {
			ex.Tasks = append(ex.Tasks, c)
			continue
		}
		for _, task := range t.Spec.Tasks {
			if c.Task == task {
				ex.Tasks = append(ex.Tasks, c)
				break
			}
		}
	}
	if len(ex.Tasks) == 0 {
		return r.testFinish(ctx, t, "Failed", "UnsupportedTasks", "No declared tasks selected")
	}
	for _, task := range t.Spec.Tasks {
		found := false
		for _, c := range ex.Tasks {
			found = found || c.Task == task
		}
		if !found {
			return r.testFinish(ctx, t, "Failed", "UnsupportedTasks", "Requested task is not declared")
		}
	}
	name := testName(t)
	yes := true
	// Each config snapshot is independently owned by this test, never by the deployment.
	ex.Runtime.Snapshots = nil
	for i, s := range d.Status.ResolvedRuntime.Snapshots {
		src := &corev1.ConfigMap{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: t.Namespace, Name: s.Ref.Name}, src); err != nil {
			return ctrl.Result{}, err
		}
		if src.UID != s.Ref.UID || src.Immutable == nil || !*src.Immutable {
			return r.testFinish(ctx, t, "Failed", "InvalidSnapshot", "Runtime snapshot identity or immutability mismatch")
		}
		copy := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-config-%d", name, i)}, Immutable: &yes, Data: src.Data, BinaryData: src.BinaryData}
		if err := r.testCreate(ctx, t, copy); err != nil {
			return ctrl.Result{}, err
		}
		ref := api.SnapshotReference{Ref: testRef(copy, "ConfigMap"), Digest: s.Digest}
		ex.Runtime.Snapshots = append(ex.Runtime.Snapshots, ref)
		ex.Snapshots = append(ex.Snapshots, ref)
	}
	in := TestExecutionRequest{SchemaVersion: testSchema, ResourceUID: string(t.UID), AttemptID: t.Status.Attempt.ID, ToolImageDigest: r.ToolImage, Namespace: t.Namespace, AuthorizationName: name + "-auth", ResultName: name + "-result", Deadline: *t.Status.Deadline, Spec: t.Spec, Execution: ex, ServedModelName: d.Spec.Serving.ServedModelName, BaseURL: "http://127.0.0.1:8000"}
	if t.Spec.Mode != "Isolated" {
		for _, instance := range d.Status.Instances {
			if !instance.Ready || instance.Revision != d.Status.DesiredRevision {
				continue
			}
			p := &corev1.Pod{}
			if err := r.Get(ctx, types.NamespacedName{Namespace: t.Namespace, Name: instance.Ref.Name}, p); err != nil {
				continue
			}
			if p.UID == instance.Ref.UID && p.Status.PodIP != "" && p.DeletionTimestamp.IsZero() {
				ref := testRef(p, "Pod")
				ex.TargetPodRef = &ref
				in.TargetPodIP = p.Status.PodIP
				in.BaseURL = "http://" + net.JoinHostPort(p.Status.PodIP, "8000")
				break
			}
		}
		if ex.TargetPodRef == nil {
			return r.testWait(ctx, t, "WaitingForTarget", "No latest Ready Pod identity")
		}
	}
	if t.Spec.Dataset != nil {
		data := &corev1.PersistentVolumeClaim{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: t.Namespace, Name: t.Spec.Dataset.PVCRef.Name}, data); err != nil {
			return ctrl.Result{}, err
		}
		ref := testRef(data, "PersistentVolumeClaim")
		ex.Dataset = &api.InputIdentity{Ref: &ref, Version: string(data.UID), ManifestDigest: "PendingExecution"}
	}
	ex.Fixtures = &api.InputIdentity{Version: "builtin-v1", ManifestDigest: testHash(t.Spec.Fixtures)}
	in.Execution = ex
	raw, err := json.Marshal(in)
	if err != nil {
		return ctrl.Result{}, err
	}
	input := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name + "-input"}, Immutable: &yes, Data: map[string]string{"request.json": string(raw)}}
	if err = r.testCreate(ctx, t, input); err != nil {
		return ctrl.Result{}, err
	}
	result := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: in.ResultName}, Data: map[string]string{}}
	if err = r.testCreate(ctx, t, result); err != nil {
		return ctrl.Result{}, err
	}
	if err = r.testRBAC(ctx, t, in); err != nil {
		return ctrl.Result{}, err
	}
	job, err := r.testJob(t, d, a, in)
	if err != nil {
		return r.testFinish(ctx, t, "Failed", "InvalidRuntime", err.Error())
	}
	if err = r.testCreate(ctx, t, job); err != nil {
		return ctrl.Result{}, err
	}
	t.Status.Execution = &ex
	t.Status.Attempt.StartedAt = &metav1.Time{Time: time.Now()}
	ref := testRef(job, "Job")
	ref.APIVersion = "batch/v1"
	t.Status.Attempt.JobRef = &ref
	t.Status.Phase = "Preparing"
	return ctrl.Result{Requeue: true}, r.testStatus(ctx, t)
}

func (r *ModelTestReconciler) testRBAC(ctx context.Context, t *api.ModelTest, in TestExecutionRequest) error {
	name := testName(t)
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := r.testCreate(ctx, t, sa); err != nil {
		return err
	}
	rules := []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, ResourceNames: []string{in.AuthorizationName}, Verbs: []string{"get"}}, {APIGroups: []string{""}, Resources: []string{"configmaps"}, ResourceNames: []string{in.ResultName}, Verbs: []string{"get", "update"}}}
	if in.Execution.TargetPodRef != nil {
		rules = append(rules, rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"pods"}, ResourceNames: []string{in.Execution.TargetPodRef.Name}, Verbs: []string{"get"}})
	}
	role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: rules}
	if err := r.testCreate(ctx, t, role); err != nil {
		return err
	}
	binding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name}, Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: name, Namespace: t.Namespace}}}
	return r.testCreate(ctx, t, binding)
}

func (r *ModelTestReconciler) testJob(t *api.ModelTest, d *api.ModelDeploy, a *api.ModelArtifact, in TestExecutionRequest) (*batchv1.Job, error) {
	name := testName(t)
	zero := int32(0)
	grace := int64(30)
	deadline := int64(time.Until(t.Status.Deadline.Time).Seconds())
	if deadline < 1 {
		deadline = 1
	}
	no := false
	pod := corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, AutomountServiceAccountToken: &no, ServiceAccountName: name, TerminationGracePeriodSeconds: &grace}
	if t.Spec.Mode == "Isolated" {
		built, err := engine.BuildPodSpec(d.Spec, in.Execution.Runtime, a.Status.Storage.PVCRef.Name)
		if err != nil {
			return nil, err
		}
		if err = engine.SetModelEntry(&built, a.Status.Content.ModelEntry); err != nil {
			return nil, err
		}
		pod = built
		pod.RestartPolicy = corev1.RestartPolicyNever
		pod.ServiceAccountName = name
		pod.TerminationGracePeriodSeconds = &grace
		c := pod.Containers[0]
		always := corev1.ContainerRestartPolicyAlways
		c.RestartPolicy = &always
		c.StartupProbe = nil
		c.ReadinessProbe = nil
		command := append(append([]string{}, c.Command...), c.Args...)
		c.Command = []string{"/control/launcher"}
		c.Args = append([]string{"--authorization", "/control/authorized", "--"}, command...)
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "control", MountPath: "/control"})
		pod.Containers = nil
		pod.InitContainers = append(pod.InitContainers, c)
	}
	pod.Volumes = append(pod.Volumes, corev1.Volume{Name: "control", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}, corev1.Volume{Name: "input", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: name + "-input"}}}}, corev1.Volume{Name: "reports", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: a.Status.Storage.PVCRef.Name}}}, corev1.Volume{Name: "api-token", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token", ExpirationSeconds: func() *int64 { v := int64(3600); return &v }()}}, {ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "kube-root-ca.crt"}, Items: []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}}}}, {DownwardAPI: &corev1.DownwardAPIProjection{Items: []corev1.DownwardAPIVolumeFile{{Path: "namespace", FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"}}}}}}}}})
	prepare := corev1.Container{Name: "prepare-output", Image: r.ToolImage, Command: []string{"model-tool"}, Args: []string{"prepare-output", "--root", "/reports-root", "--uid", string(t.UID)}, VolumeMounts: []corev1.VolumeMount{{Name: "reports", MountPath: "/reports-root"}}}
	install := corev1.Container{Name: "install-helper", Image: r.ToolImage, Command: []string{"model-tool"}, Args: []string{"install-helper", "--destination", "/control/launcher"}, VolumeMounts: []corev1.VolumeMount{{Name: "control", MountPath: "/control"}}}
	pod.InitContainers = append([]corev1.Container{prepare, install}, pod.InitContainers...)
	executor := corev1.Container{Name: "executor", Image: r.ToolImage, Command: []string{"model-tool"}, Args: []string{"execute", "--request", "/input/request.json"}, VolumeMounts: []corev1.VolumeMount{{Name: "input", MountPath: "/input", ReadOnly: true}, {Name: "control", MountPath: "/control"}, {Name: "reports", MountPath: "/output", SubPath: "tests/" + string(t.UID)}, {Name: "api-token", MountPath: "/var/run/secrets/kubernetes.io/serviceaccount", ReadOnly: true}}}
	if t.Spec.Dataset != nil {
		pod.Volumes = append(pod.Volumes, corev1.Volume{Name: "dataset", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: t.Spec.Dataset.PVCRef.Name, ReadOnly: true}}})
		executor.VolumeMounts = append(executor.VolumeMounts, corev1.VolumeMount{Name: "dataset", MountPath: "/dataset", ReadOnly: true})
	}
	pod.Containers = []corev1.Container{executor}
	return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: batchv1.JobSpec{BackoffLimit: &zero, ActiveDeadlineSeconds: &deadline, Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{testUIDLabel: string(t.UID), testAttemptLabel: t.Status.Attempt.ID}}, Spec: pod}}}, nil
}

func testJobFailed(job *batchv1.Job) bool {
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}
func (r *ModelTestReconciler) testCandidateStarted(ctx context.Context, t *api.ModelTest, job *batchv1.Job) (bool, error) {
	pods := &corev1.PodList{}
	if err := r.testReader().List(ctx, pods, client.InNamespace(t.Namespace), client.MatchingLabels{testUIDLabel: string(t.UID), testAttemptLabel: t.Status.Attempt.ID}); err != nil {
		return false, err
	}
	for _, p := range pods.Items {
		if !metav1.IsControlledBy(&p, job) || !p.DeletionTimestamp.IsZero() {
			continue
		}
		executor := false
		engineStarted := t.Spec.Mode != "Isolated"
		for _, c := range p.Status.ContainerStatuses {
			if c.Name == "executor" && c.State.Running != nil {
				executor = true
			}
		}
		for _, c := range p.Status.InitContainerStatuses {
			if c.Name == "engine" && c.State.Running != nil && c.Started != nil && *c.Started {
				engineStarted = true
			}
		}
		if executor && engineStarted {
			return true, nil
		}
	}
	return false, nil
}

func (r *ModelTestReconciler) testTarget(ctx context.Context, t *api.ModelTest, d *api.ModelDeploy) error {
	ex := t.Status.Execution
	if d == nil || !d.DeletionTimestamp.IsZero() || d.UID != ex.DeployRef.UID || d.Generation != ex.DeployGeneration || d.Status.ActiveRevision != ex.RuntimeRevision || d.Status.DesiredRevision != ex.RuntimeRevision || !d.Status.Available || d.Spec.Suspend {
		return fmt.Errorf("online deployment configuration changed")
	}
	if ex.TargetPodRef == nil {
		return fmt.Errorf("missing online target")
	}
	p := &corev1.Pod{}
	if err := r.testReader().Get(ctx, types.NamespacedName{Namespace: t.Namespace, Name: ex.TargetPodRef.Name}, p); err != nil {
		return err
	}
	if p.UID != ex.TargetPodRef.UID || !p.DeletionTimestamp.IsZero() {
		return fmt.Errorf("online target Pod changed")
	}
	input := &corev1.ConfigMap{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: t.Namespace, Name: testName(t) + "-input"}, input); err != nil {
		return err
	}
	var in TestExecutionRequest
	if err := json.Unmarshal([]byte(input.Data["request.json"]), &in); err != nil {
		return err
	}
	if p.Status.PodIP != in.TargetPodIP {
		return fmt.Errorf("online target IP changed")
	}
	return nil
}

func (r *ModelTestReconciler) testRunning(ctx context.Context, t *api.ModelTest) (ctrl.Result, error) {
	if t.Status.Execution == nil || t.Status.Authorization == nil || t.Status.Attempt == nil {
		return r.testFinish(ctx, t, "Failed", "InvalidExecution", "Running execution lacks durable snapshot or authorization")
	}
	if t.Spec.Mode != "Isolated" {
		d := &api.ModelDeploy{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: t.Namespace, Name: t.Spec.DeployRef.Name}, d); err != nil {
			if !apierrors.IsNotFound(err) {
				return ctrl.Result{}, err
			}
			d = nil
		}
		if err := r.testTarget(ctx, t, d); err != nil {
			return r.testFinish(ctx, t, "Failed", "TargetChanged", err.Error())
		}
	}
	name := testName(t)
	yes := true
	raw, _ := json.Marshal(t.Status.Authorization)
	auth := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name + "-auth"}, Immutable: &yes, Data: map[string]string{"authorization.json": string(raw)}}
	// Recover the immutable Pod identity before changing any observation grants.
	existingAuth := &corev1.ConfigMap{}
	var authorizedPod *corev1.ObjectReference
	if err := r.testReader().Get(ctx, types.NamespacedName{Namespace: t.Namespace, Name: auth.Name}, existingAuth); err == nil {
		if err := testOwned(t, existingAuth); err != nil {
			return ctrl.Result{}, err
		}
		if existingAuth.Data["authorization.json"] != string(raw) || existingAuth.Immutable == nil || !*existingAuth.Immutable || existingAuth.Labels[testAttemptLabel] != t.Status.Attempt.ID {
			return ctrl.Result{}, fmt.Errorf("authorization identity mismatch")
		}
		var self corev1.ObjectReference
		if err := json.Unmarshal([]byte(existingAuth.Data["selfPod.json"]), &self); err != nil || self.Namespace != t.Namespace || self.Name == "" || self.UID == "" || self.Kind != "Pod" {
			return ctrl.Result{}, fmt.Errorf("authorization Pod identity mismatch")
		}
		authorizedPod = &self
		auth.Data = existingAuth.Data
	} else if !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	// The generated Pod name is known only after scheduling. Grant observation of
	// exactly this Pod before releasing its durable authorization.
	pods := &corev1.PodList{}
	if err := r.testReader().List(ctx, pods, client.InNamespace(t.Namespace), client.MatchingLabels{testUIDLabel: string(t.UID), testAttemptLabel: t.Status.Attempt.ID}); err != nil {
		return ctrl.Result{}, err
	}
	foundPod := false
	for i := range pods.Items {
		p := &pods.Items[i]
		owner := metav1.GetControllerOf(p)
		if owner == nil || owner.Kind != "Job" || owner.Name != name || (t.Status.Attempt.JobRef != nil && owner.UID != t.Status.Attempt.JobRef.UID) {
			continue
		}
		if authorizedPod != nil && (p.Name != authorizedPod.Name || p.UID != authorizedPod.UID) {
			return ctrl.Result{}, fmt.Errorf("authorized execution Pod changed")
		}
		if !p.DeletionTimestamp.IsZero() {
			continue
		}
		foundPod = true
		ref := testRef(p, "Pod")
		podJSON, _ := json.Marshal(ref)
		auth.Data["selfPod.json"] = string(podJSON)
		role := &rbacv1.Role{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: t.Namespace, Name: name}, role); err != nil {
			return ctrl.Result{}, err
		}
		if err := testOwned(t, role); err != nil {
			return ctrl.Result{}, err
		}
		rule := rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"pods", "pods/log"}, ResourceNames: []string{p.Name}, Verbs: []string{"get"}}
		found := false
		for _, existing := range role.Rules {
			if reflect.DeepEqual(existing, rule) {
				found = true
			}
		}
		if !found {
			role.Rules = append(role.Rules, rule)
			if err := r.Update(ctx, role); err != nil {
				return ctrl.Result{}, err
			}
		}
		break
	}
	// An existing authorization remains usable for result recovery after Pod exit.
	// Never publish a new authorization without a concrete live Pod identity.
	if authorizedPod == nil && !foundPod {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	if err := r.testCreate(ctx, t, auth); err != nil {
		return ctrl.Result{}, err
	}
	cm := &corev1.ConfigMap{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: t.Namespace, Name: name + "-result"}, cm); err != nil {
		return ctrl.Result{}, err
	}
	if err := testOwned(t, cm); err != nil {
		return ctrl.Result{}, err
	}
	if data := cm.Data["result.json"]; data != "" {
		if len(data) > 512*1024 || cm.Immutable == nil || !*cm.Immutable {
			return r.testFinish(ctx, t, "Failed", "InvalidResult", "Result must be bounded and immutable")
		}
		var result TestExecutionResult
		if err := json.Unmarshal([]byte(data), &result); err != nil {
			return r.testFinish(ctx, t, "Failed", "InvalidResult", err.Error())
		}
		if result.SchemaVersion != testSchema || result.ResourceUID != string(t.UID) || result.AttemptID != t.Status.Attempt.ID || result.ToolImageDigest != t.Status.Execution.ToolImageDigest || result.RuntimeRevision != t.Status.Execution.RuntimeRevision || result.SnapshotDigest != t.Status.Authorization.SnapshotDigest {
			return r.testFinish(ctx, t, "Failed", "StaleResult", "Result execution identity mismatch")
		}
		if result.Phase != "Succeeded" && result.Phase != "Failed" {
			return r.testFinish(ctx, t, "Failed", "InvalidResult", "Invalid result phase")
		}
		if len(result.Results) > 256 || len(result.Artifacts) > 32 {
			return r.testFinish(ctx, t, "Failed", "InvalidResult", "Result item bounds exceeded")
		}
		t.Status.Results = result.Results
		t.Status.Artifacts = result.Artifacts
		ref := api.SnapshotReference{Ref: testRef(cm, "ConfigMap"), Digest: testHash(cm.Data)}
		t.Status.ToolResult = &api.ToolResultReference{SchemaVersion: result.SchemaVersion, AttemptID: result.AttemptID, ResourceUID: result.ResourceUID, ToolImageDigest: result.ToolImageDigest, SummaryRef: &ref, ReportPath: result.ReportPath, Digest: result.Digest, Complete: result.Complete}
		phase := result.Phase
		if !result.Complete {
			phase = "Failed"
		}
		for _, c := range result.Results {
			if c.Outcome == "Failed" {
				phase = "Failed"
			}
		}
		// Persist the accepted immutable summary before removing execution resources.
		// A failed status write must leave the Job available for recovery.
		if err := r.testStatus(ctx, t); err != nil {
			return ctrl.Result{}, err
		}
		return r.testFinish(ctx, t, phase, "ExecutionFinished", "Structured result persisted; GPU cleanup does not depend on log archival")
	}
	job := &batchv1.Job{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: t.Namespace, Name: name}, job); err != nil {
		if apierrors.IsNotFound(err) {
			return r.testFinish(ctx, t, "Failed", "JobLost", "Running Job disappeared without a result")
		}
		return ctrl.Result{}, err
	}
	if err := testOwned(t, job); err != nil {
		return ctrl.Result{}, err
	}
	if testJobFailed(job) || job.Status.Succeeded > 0 {
		return r.testFinish(ctx, t, "Failed", "ResultMissing", "Job exited without an immutable structured result; reports/logs are incomplete")
	}
	return ctrl.Result{RequeueAfter: time.Second}, nil
}

func (r *ModelTestReconciler) testFinish(ctx context.Context, t *api.ModelTest, phase api.TestPhase, reason, message string) (ctrl.Result, error) {
	// Terminate execution first; do not freeze status while a GPU-bearing Pod can still execute.
	done, err := r.testCleanup(ctx, t, false)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !done {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	t.Status.Phase = phase
	now := metav1.Now()
	t.Status.FinishedAt = &now
	testCondition(t, reason, message)
	return ctrl.Result{}, r.testStatus(ctx, t)
}

// testCleanup explicitly removes Pods: fake clients do not run garbage collection,
// and deletion completion must never rely solely on a Job deletion acknowledgement.
func (r *ModelTestReconciler) testCleanup(ctx context.Context, t *api.ModelTest, all bool) (bool, error) {
	jobs := &batchv1.JobList{}
	if err := r.testReader().List(ctx, jobs, client.InNamespace(t.Namespace), client.MatchingLabels{testUIDLabel: string(t.UID)}); err != nil {
		return false, err
	}
	ownedJobs := map[types.UID]bool{}
	for i := range jobs.Items {
		j := &jobs.Items[i]
		if err := testOwned(t, j); err != nil {
			return false, err
		}
		ownedJobs[j.UID] = true
		if err := r.Delete(ctx, j, client.PropagationPolicy(metav1.DeletePropagationForeground)); client.IgnoreNotFound(err) != nil {
			return false, err
		}
	}
	pods := &corev1.PodList{}
	if err := r.testReader().List(ctx, pods, client.InNamespace(t.Namespace), client.MatchingLabels{testUIDLabel: string(t.UID)}); err != nil {
		return false, err
	}
	waiting := false
	for i := range pods.Items {
		p := &pods.Items[i]
		owner := metav1.GetControllerOf(p)
		if owner == nil || owner.Kind != "Job" {
			return false, fmt.Errorf("refuse to delete unrelated Pod %s", p.Name)
		}
		if !ownedJobs[owner.UID] && (t.Status.Attempt == nil || t.Status.Attempt.JobRef == nil || t.Status.Attempt.JobRef.UID != owner.UID) {
			return false, fmt.Errorf("Pod Job owner mismatch %s", p.Name)
		}
		if err := r.Delete(ctx, p); client.IgnoreNotFound(err) != nil {
			return false, err
		}
		remaining := &corev1.Pod{}
		if err := r.testReader().Get(ctx, client.ObjectKeyFromObject(p), remaining); err == nil {
			waiting = true
		} else if !apierrors.IsNotFound(err) {
			return false, err
		}
	}
	if waiting {
		return false, nil
	}
	for i := range jobs.Items {
		remaining := &batchv1.Job{}
		if err := r.testReader().Get(ctx, client.ObjectKeyFromObject(&jobs.Items[i]), remaining); err == nil {
			return false, nil
		} else if !apierrors.IsNotFound(err) {
			return false, err
		}
	}
	lists := []client.ObjectList{}
	if all || testTerminal(t.Status.Phase) {
		lists = append(lists, &corev1.ServiceAccountList{}, &rbacv1.RoleList{}, &rbacv1.RoleBindingList{})
	}
	if all {
		lists = append(lists, &corev1.ConfigMapList{})
	}
	for _, list := range lists {
		if err := r.testReader().List(ctx, list, client.InNamespace(t.Namespace), client.MatchingLabels{testUIDLabel: string(t.UID)}); err != nil {
			return false, err
		}
		objects, err := meta.ExtractList(list)
		if err != nil {
			return false, err
		}
		for _, object := range objects {
			o := object.(client.Object)
			if err := testOwned(t, o); err != nil {
				return false, err
			}
			if err := r.Delete(ctx, o); client.IgnoreNotFound(err) != nil {
				return false, err
			}
			remaining := o.DeepCopyObject().(client.Object)
			if err := r.testReader().Get(ctx, client.ObjectKeyFromObject(o), remaining); err == nil {
				waiting = true
			} else if !apierrors.IsNotFound(err) {
				return false, err
			}
		}
	}
	return !waiting, nil
}
