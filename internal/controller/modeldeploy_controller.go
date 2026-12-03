package controller

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"time"

	api "github.com/kcrow-io/model-manager/api/v1alpha1"
	engine "github.com/kcrow-io/model-manager/internal/runtime"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const deployFinalizer = "models.modelmanager.io/deploy-cleanup"
const deployUIDLabel = "models.modelmanager.io/deploy-uid"
const deployRevisionLabel = "models.modelmanager.io/revision"

// ModelDeployReconciler maintains a single serving instance, independently of tests.
type ModelDeployReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

func (r *ModelDeployReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	d := &api.ModelDeploy{}
	if err = r.Get(ctx, req.NamespacedName, d); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !d.DeletionTimestamp.IsZero() {
		return r.deployDelete(ctx, d)
	}
	if !controllerutil.ContainsFinalizer(d, deployFinalizer) {
		controllerutil.AddFinalizer(d, deployFinalizer)
		if err = r.Update(ctx, d); err != nil {
			return result, err
		}
	}
	before := d.DeepCopy()
	defer func() {
		if err != nil {
			deployCondition(d, "ReconcileFailed", err.Error())
		}
		if !reflect.DeepEqual(before.Status, d.Status) {
			if e := r.Status().Update(ctx, d); e != nil && err == nil {
				err = e
			}
		}
	}()
	d.Status.ObservedGeneration = d.Generation
	svc, err := r.deployService(ctx, d)
	if err != nil {
		return result, err
	}
	deployConnections(d, svc)
	workloads, err := r.deployWorkloads(ctx, d)
	if err != nil {
		return result, err
	}
	pods, err := r.deployPods(ctx, d, workloads)
	if err != nil {
		return result, err
	}
	deployInstances(d, pods)
	if d.Spec.Suspend {
		for _, w := range workloads {
			if err = r.deployScale(ctx, w, 0); err != nil {
				return result, err
			}
		}
	}
	a := &api.ModelArtifact{}
	if err = r.Get(ctx, types.NamespacedName{Namespace: d.Namespace, Name: d.Spec.ArtifactRef.Name}, a); err != nil {
		if apierrors.IsNotFound(err) {
			deployCondition(d, "ArtifactNotFound", "Referenced artifact does not exist")
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		return result, err
	}
	if !a.DeletionTimestamp.IsZero() || a.Status.Phase != "Ready" || a.Status.Storage == nil || a.Status.Content == nil || a.Status.Storage.PVCRef.Name == "" || a.Status.Content.ManifestDigest == "" {
		deployCondition(d, "ArtifactNotReady", "Waiting for a ready artifact with published content and storage")
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}
	pvc := &corev1.PersistentVolumeClaim{}
	if err = r.Get(ctx, types.NamespacedName{Namespace: d.Namespace, Name: a.Status.Storage.PVCRef.Name}, pvc); err != nil {
		deployCondition(d, "ArtifactStorageUnavailable", err.Error())
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}
	if a.Status.Storage.PVCRef.UID == "" || pvc.UID != a.Status.Storage.PVCRef.UID || !pvc.DeletionTimestamp.IsZero() {
		deployCondition(d, "ArtifactStorageMismatch", "Artifact PVC identity changed or is deleting")
		return result, nil
	}
	resolved, err := r.deployResolve(ctx, d, a)
	if err != nil {
		deployCondition(d, "InvalidRuntime", err.Error())
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}
	pod, err := engine.BuildPodSpec(d.Spec, *resolved, a.Status.Storage.PVCRef.Name)
	if err != nil {
		deployCondition(d, "InvalidRuntime", err.Error())
		return result, nil
	}
	if err = engine.SetModelEntry(&pod, a.Status.Content.ModelEntry); err != nil {
		deployCondition(d, "InvalidRuntime", err.Error())
		return result, nil
	}
	revision, err := engine.Revision(d.Spec, *resolved)
	if err != nil {
		return result, err
	}
	d.Status.ResolvedRuntime = resolved
	d.Status.DesiredRevision = revision
	if d.Spec.Suspend {
		deployCondition(d, "Suspended", "Serving is suspended; explicit runtime changes are snapshotted for isolated tests")
		if len(pods) > 0 {
			return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
		}
		if reflect.DeepEqual(before.Status.ResolvedRuntime, resolved) {
			if err = r.deployGC(ctx, d); err != nil {
				return result, err
			}
		}
		return result, nil
	}
	// Persist the resolved digest and snapshots before any workload side effect.
	if !reflect.DeepEqual(before.Status.ResolvedRuntime, resolved) || before.Status.DesiredRevision != revision {
		deployCondition(d, "Preparing", "Runtime snapshot fixed; preparing workload")
		return ctrl.Result{Requeue: true}, nil
	}
	kind := d.Spec.Workload.Kind
	if kind == "" {
		kind = "Deployment"
	}
	if kind != "Deployment" && kind != "StatefulSet" {
		deployCondition(d, "InvalidRuntime", "Unsupported workload kind")
		return result, nil
	}
	var current client.Object
	updating := false
	for _, w := range workloads {
		wk := "Deployment"
		if _, ok := w.(*appsv1.StatefulSet); ok {
			wk = "StatefulSet"
		}
		if wk != kind || deployTemplateRevision(w) != revision || !w.GetDeletionTimestamp().IsZero() {
			updating = true
			if err = r.deployScale(ctx, w, 0); err != nil {
				return result, err
			}
		} else {
			current = w
		}
	}
	if updating {
		// Recover conservatively even if both kinds survived an interrupted update.
		for _, w := range workloads {
			if err = r.deployScale(ctx, w, 0); err != nil {
				return result, err
			}
		}
		// Even terminating Pods retain GPU/PVC ownership: no replacement until none remain.
		if len(pods) > 0 {
			deployCondition(d, "Stopping", "Waiting for all old Pods to disappear")
			return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
		}
		for _, w := range workloads {
			wk := "Deployment"
			if _, ok := w.(*appsv1.StatefulSet); ok {
				wk = "StatefulSet"
			}
			if wk != kind {
				if err = r.Delete(ctx, w); client.IgnoreNotFound(err) != nil {
					return result, err
				}
				deployCondition(d, "Stopping", "Removing previous workload kind")
				return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
			}
			if !w.GetDeletionTimestamp().IsZero() {
				return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
			}
			current = w
		}
	}
	if current == nil && len(pods) > 0 {
		deployCondition(d, "Stopping", "Waiting for orphaned old Pods to disappear")
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}
	current, err = r.deployApply(ctx, d, current, kind, revision, pod)
	if err != nil {
		return result, err
	}
	d.Status.WorkloadRef = deployRef(current, kind)
	if err = r.deployGC(ctx, d); err != nil {
		return result, err
	}
	if d.Status.Available && d.Status.ActiveRevision == revision {
		deployCondition(d, "Ready", "A current runtime Pod is ready")
	} else {
		deployCondition(d, "Starting", deployPodReason(pods))
	}
	return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
}

func deployCondition(d *api.ModelDeploy, reason, message string) {
	status := metav1.ConditionFalse
	if reason == "Ready" {
		status = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{Type: "Ready", Status: status, Reason: reason, Message: message, ObservedGeneration: d.Generation})
	available := metav1.ConditionFalse
	if d.Status.Available {
		available = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{Type: "Available", Status: available, Reason: map[bool]string{true: "BackendReady", false: "NoReadyBackend"}[d.Status.Available], Message: "Observed backend readiness; not a test result", ObservedGeneration: d.Generation})
}

func (r *ModelDeployReconciler) deployService(ctx context.Context, d *api.ModelDeploy) (*corev1.Service, error) {
	s := &corev1.Service{}
	key := types.NamespacedName{Namespace: d.Namespace, Name: d.Name}
	err := r.Get(ctx, key, s)
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	}
	fresh := apierrors.IsNotFound(err)
	if !fresh && !metav1.IsControlledBy(s, d) {
		return nil, fmt.Errorf("refusing unrelated Service %s", d.Name)
	}
	if fresh {
		s.ObjectMeta = metav1.ObjectMeta{Name: d.Name, Namespace: d.Namespace}
		if err = controllerutil.SetControllerReference(d, s, r.Scheme); err != nil {
			return nil, err
		}
	}
	before := s.DeepCopy()
	s.Spec.Type = corev1.ServiceTypeClusterIP
	s.Spec.Selector = map[string]string{deployUIDLabel: string(d.UID)}
	s.Spec.Ports = []corev1.ServicePort{{Name: engine.EnginePortName, Port: engine.EnginePort, TargetPort: intstr.FromString(engine.EnginePortName), Protocol: corev1.ProtocolTCP}}
	if fresh {
		err = r.Create(ctx, s)
	} else if !apiequality.Semantic.DeepEqual(before.Spec, s.Spec) {
		err = r.Update(ctx, s)
	}
	return s, err
}

func (r *ModelDeployReconciler) deployWorkloads(ctx context.Context, d *api.ModelDeploy) ([]client.Object, error) {
	var out []client.Object
	for _, w := range []client.Object{&appsv1.Deployment{}, &appsv1.StatefulSet{}} {
		if err := r.Get(ctx, types.NamespacedName{Namespace: d.Namespace, Name: d.Name}, w); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, err
		}
		if !metav1.IsControlledBy(w, d) {
			return nil, fmt.Errorf("refusing unrelated workload %s", d.Name)
		}
		out = append(out, w)
	}
	return out, nil
}

func (r *ModelDeployReconciler) deployScale(ctx context.Context, w client.Object, n int32) error {
	switch x := w.(type) {
	case *appsv1.Deployment:
		if x.Spec.Replicas != nil && *x.Spec.Replicas == n {
			return nil
		}
		x.Spec.Replicas = &n
	case *appsv1.StatefulSet:
		if x.Spec.Replicas != nil && *x.Spec.Replicas == n {
			return nil
		}
		x.Spec.Replicas = &n
	}
	return r.Update(ctx, w)
}
func deployTemplateRevision(w client.Object) string {
	switch x := w.(type) {
	case *appsv1.Deployment:
		return x.Spec.Template.Labels[deployRevisionLabel]
	case *appsv1.StatefulSet:
		return x.Spec.Template.Labels[deployRevisionLabel]
	}
	return ""
}

func (r *ModelDeployReconciler) deployApply(ctx context.Context, d *api.ModelDeploy, w client.Object, kind, revision string, pod corev1.PodSpec) (client.Object, error) {
	fresh := w == nil
	// A fixed revision already pins the entire template; do not rewrite API-
	// defaulted Pod fields on every observation or on suspend/resume.
	if !fresh && deployTemplateRevision(w) == revision {
		return w, r.deployScale(ctx, w, 1)
	}
	if fresh {
		if kind == "Deployment" {
			w = &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: d.Name, Namespace: d.Namespace}}
		} else {
			w = &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: d.Name, Namespace: d.Namespace}}
		}
		if err := controllerutil.SetControllerReference(d, w, r.Scheme); err != nil {
			return nil, err
		}
	}
	before := w.DeepCopyObject()
	one := int32(1)
	labels := map[string]string{deployUIDLabel: string(d.UID), deployRevisionLabel: revision}
	selector := &metav1.LabelSelector{MatchLabels: map[string]string{deployUIDLabel: string(d.UID)}}
	template := corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: pod}
	switch x := w.(type) {
	case *appsv1.Deployment:
		x.Spec.Replicas = &one
		x.Spec.Selector = selector
		x.Spec.Template = template
		x.Spec.Strategy = appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}
	case *appsv1.StatefulSet:
		x.Spec.Replicas = &one
		x.Spec.Selector = selector
		x.Spec.ServiceName = d.Name
		x.Spec.Template = template
		x.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
	}
	var err error
	if fresh {
		err = r.Create(ctx, w)
	} else if !reflect.DeepEqual(before, w) {
		err = r.Update(ctx, w)
	}
	return w, err
}

func (r *ModelDeployReconciler) deployPods(ctx context.Context, d *api.ModelDeploy, workloads []client.Object) ([]corev1.Pod, error) {
	owners := map[types.UID]bool{}
	for _, w := range workloads {
		owners[w.GetUID()] = true
	}
	rs := &appsv1.ReplicaSetList{}
	if err := r.List(ctx, rs, client.InNamespace(d.Namespace)); err != nil {
		return nil, err
	}
	for i := range rs.Items {
		for _, o := range rs.Items[i].OwnerReferences {
			if o.Controller != nil && *o.Controller && owners[o.UID] {
				owners[rs.Items[i].UID] = true
			}
		}
	}
	list := &corev1.PodList{}
	if err := r.List(ctx, list, client.InNamespace(d.Namespace)); err != nil {
		return nil, err
	}
	var pods []corev1.Pod
	for _, p := range list.Items {
		// A vanished workload can leave terminating Pods behind. Observing its
		// UID-scoped label is conservative; it never authorizes mutation.
		if p.Labels[deployUIDLabel] == string(d.UID) {
			pods = append(pods, p)
			continue
		}
		for _, o := range p.OwnerReferences {
			if o.Controller != nil && *o.Controller && owners[o.UID] {
				pods = append(pods, p)
				break
			}
		}
	}
	return pods, nil
}

func deployInstances(d *api.ModelDeploy, pods []corev1.Pod) {
	sort.Slice(pods, func(i, j int) bool { return pods[i].Name < pods[j].Name })
	d.Status.Instances = nil
	d.Status.Available = false
	d.Status.ActiveRevision = ""
	for i := range pods {
		p := &pods[i]
		ready := false
		if p.DeletionTimestamp.IsZero() {
			for _, c := range p.Status.Conditions {
				if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
					ready = true
				}
			}
		}
		rev := p.Labels[deployRevisionLabel]
		d.Status.Instances = append(d.Status.Instances, api.RuntimeInstance{Ref: *deployRef(p, "Pod"), Revision: rev, Ready: ready})
		if ready {
			d.Status.Available = true
			d.Status.ActiveRevision = rev
		}
	}
}
func deployPodReason(pods []corev1.Pod) string {
	for _, p := range pods {
		for _, c := range p.Status.Conditions {
			if c.Status == corev1.ConditionFalse && c.Message != "" {
				return c.Reason + ": " + c.Message
			}
		}
		for _, c := range p.Status.ContainerStatuses {
			if c.State.Waiting != nil {
				return c.State.Waiting.Reason + ": " + c.State.Waiting.Message
			}
			if c.State.Terminated != nil {
				return c.State.Terminated.Reason + ": " + c.State.Terminated.Message
			}
		}
	}
	return "Waiting for the runtime Pod startup and readiness probes"
}
func deployRef(o client.Object, kind string) *corev1.ObjectReference {
	v := "v1"
	if kind == "Deployment" || kind == "StatefulSet" {
		v = "apps/v1"
	}
	if kind == "ModelArtifact" {
		v = api.GroupVersion.String()
	}
	return &corev1.ObjectReference{APIVersion: v, Kind: kind, Namespace: o.GetNamespace(), Name: o.GetName(), UID: o.GetUID(), ResourceVersion: o.GetResourceVersion()}
}

func deployConnections(d *api.ModelDeploy, s *corev1.Service) {
	dns := s.Name + "." + s.Namespace + ".svc"
	d.Status.Service = &api.ServiceConnection{Name: s.Name, Namespace: s.Namespace, DNS: dns, ClusterIP: s.Spec.ClusterIP, Ports: []api.ServicePort{{Name: engine.EnginePortName, Protocol: corev1.ProtocolTCP, Port: engine.EnginePort, TargetPort: intstr.FromString(engine.EnginePortName)}}}
	d.Status.Endpoints = nil
	paths := map[api.APIType]string{"OpenAIChat": "/v1/chat/completions", "OpenAICompletion": "/v1/completions", "OpenAIEmbeddings": "/v1/embeddings", "OpenAIEmbedding": "/v1/embeddings", "Rerank": "/rerank", "OpenAIAudioTranscription": "/v1/audio/transcriptions", "OpenAIAudioSpeech": "/v1/audio/speech", "OpenAIImages": "/v1/images/generations", "OpenAIImage": "/v1/images/generations", "OpenAITranscription": "/v1/audio/transcriptions", "OpenAISpeech": "/v1/audio/speech"}
	for _, c := range d.Spec.Serving.Capabilities {
		p, ok := paths[c.API]
		if !ok {
			continue
		}
		d.Status.Endpoints = append(d.Status.Endpoints, api.ServingEndpoint{API: c.API, RelativePath: p, InternalURL: fmt.Sprintf("http://%s:%d%s", dns, engine.EnginePort, p), ServedModelName: d.Spec.Serving.ServedModelName, Capabilities: []api.ServingCapability{c}})
	}
}

func (r *ModelDeployReconciler) deployDelete(ctx context.Context, d *api.ModelDeploy) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(d, deployFinalizer) {
		return ctrl.Result{}, nil
	}
	workloads, err := r.deployWorkloads(ctx, d)
	if err != nil {
		return ctrl.Result{}, err
	}
	pods, err := r.deployPods(ctx, d, workloads)
	if err != nil {
		return ctrl.Result{}, err
	}
	for _, w := range workloads {
		if err = r.deployScale(ctx, w, 0); err != nil {
			return ctrl.Result{}, err
		}
	}
	if len(pods) > 0 {
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}
	for _, w := range workloads {
		if err = r.Delete(ctx, w); client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
	}
	if len(workloads) > 0 {
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}
	svc := &corev1.Service{}
	if err = r.Get(ctx, types.NamespacedName{Namespace: d.Namespace, Name: d.Name}, svc); err == nil {
		if metav1.IsControlledBy(svc, d) {
			if err = r.Delete(ctx, svc); client.IgnoreNotFound(err) != nil {
				return ctrl.Result{}, err
			}
		}
	} else if !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	cms := &corev1.ConfigMapList{}
	if err = r.List(ctx, cms, client.InNamespace(d.Namespace)); err != nil {
		return ctrl.Result{}, err
	}
	for i := range cms.Items {
		cm := &cms.Items[i]
		if metav1.IsControlledBy(cm, d) {
			if err = r.Delete(ctx, cm); client.IgnoreNotFound(err) != nil {
				return ctrl.Result{}, err
			}
		}
	}
	controllerutil.RemoveFinalizer(d, deployFinalizer)
	return ctrl.Result{}, r.Update(ctx, d)
}

func (r *ModelDeployReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).For(&api.ModelDeploy{}).Owns(&corev1.Service{}).Owns(&corev1.ConfigMap{}).Owns(&appsv1.Deployment{}).Owns(&appsv1.StatefulSet{}).
		Watches(&api.ModelArtifact{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
			list := &api.ModelDeployList{}
			if r.List(ctx, list, client.InNamespace(o.GetNamespace())) != nil {
				return nil
			}
			var out []reconcile.Request
			for _, d := range list.Items {
				if d.Spec.ArtifactRef.Name == o.GetName() {
					out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&d)})
				}
			}
			return out
		})).Complete(r)
}
