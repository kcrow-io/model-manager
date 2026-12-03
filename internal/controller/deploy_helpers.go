package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"

	api "github.com/kcrow-io/model-manager/api/v1alpha1"
	engine "github.com/kcrow-io/model-manager/internal/runtime"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type deploySnapshotIdentity struct {
	SpecDigest   string `json:"specDigest"`
	Image        string `json:"image"`
	RefreshNonce string `json:"refreshNonce"`
}

func deployHash(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// deployResolve reads mutable sources only on an explicit runtime-spec change.
// The trailing snapshot persists the refresh identity and spec across restarts.
func (r *ModelDeployReconciler) deployResolve(ctx context.Context, d *api.ModelDeploy, a *api.ModelArtifact) (*api.ResolvedRuntime, error) {
	spec := *d.Spec.DeepCopy()
	spec.Suspend = false
	specDigest := deployHash(spec)
	var previous deploySnapshotIdentity
	old := d.Status.ResolvedRuntime
	if old != nil && len(old.Snapshots) > 0 {
		record := &corev1.ConfigMap{}
		ref := old.Snapshots[len(old.Snapshots)-1].Ref
		if err := r.Get(ctx, types.NamespacedName{Namespace: d.Namespace, Name: ref.Name}, record); err != nil {
			return nil, fmt.Errorf("read saved runtime snapshot: %w", err)
		}
		if !metav1.IsControlledBy(record, d) || record.Immutable == nil || !*record.Immutable || ref.UID != record.UID {
			return nil, fmt.Errorf("runtime snapshot identity mismatch")
		}
		if err := json.Unmarshal([]byte(record.Data["identity.json"]), &previous); err != nil {
			return nil, fmt.Errorf("invalid saved runtime identity: %w", err)
		}
		if previous.SpecDigest == specDigest && old.ArtifactRef.UID == a.UID && old.ArtifactDigest == a.Status.Content.ManifestDigest {
			// Missing or tampered immutable snapshots are an error, not permission to refresh.
			for _, s := range old.Snapshots {
				cm := &corev1.ConfigMap{}
				if err := r.Get(ctx, types.NamespacedName{Namespace: d.Namespace, Name: s.Ref.Name}, cm); err != nil {
					return nil, err
				}
				if !metav1.IsControlledBy(cm, d) || cm.UID != s.Ref.UID || cm.Immutable == nil || !*cm.Immutable || deployHash(struct {
					Data   map[string]string
					Binary map[string][]byte
				}{cm.Data, cm.BinaryData}) != s.Digest {
					return nil, fmt.Errorf("config snapshot identity mismatch")
				}
			}
			return old.DeepCopy(), nil
		}
	}
	image := ""
	if old != nil && previous.Image == spec.Runtime.Image && previous.RefreshNonce == spec.Runtime.RefreshNonce {
		image = old.ImageDigest
	}
	if image == "" {
		var err error
		image, err = engine.ResolveImage(ctx, spec.Runtime.Image)
		if err != nil {
			return nil, err
		}
	}
	resolved := &api.ResolvedRuntime{Engine: spec.Runtime.Engine, ImageDigest: image, ArtifactRef: *deployRef(a, "ModelArtifact"), ArtifactDigest: a.Status.Content.ManifestDigest}
	var contentDigests []string
	for _, f := range spec.Runtime.ConfigFiles {
		source := &corev1.ConfigMap{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: d.Namespace, Name: f.ConfigMapRef.Name}, source); err != nil {
			return nil, fmt.Errorf("read config %s: %w", f.ConfigMapRef.Name, err)
		}
		data := map[string]string(nil)
		binary := map[string][]byte(nil)
		if v, ok := source.Data[f.Key]; ok {
			data = map[string]string{f.Key: v}
		} else if v, ok := source.BinaryData[f.Key]; ok {
			binary = map[string][]byte{f.Key: v}
		} else {
			return nil, fmt.Errorf("config %s missing key %s", source.Name, f.Key)
		}
		snap, err := r.deploySnapshot(ctx, d, data, binary)
		if err != nil {
			return nil, err
		}
		resolved.Snapshots = append(resolved.Snapshots, *snap)
		resolved.ConfigSources = append(resolved.ConfigSources, api.ConfigSourceIdentity{Ref: *deployRef(source, "ConfigMap"), Key: f.Key, Digest: snap.Digest})
		contentDigests = append(contentDigests, deployHash(struct{ Key, Mount, Digest string }{f.Key, f.MountPath, snap.Digest}))
	}
	resolved.SnapshotDigest = deployHash(contentDigests)
	identity := deploySnapshotIdentity{SpecDigest: specDigest, Image: spec.Runtime.Image, RefreshNonce: spec.Runtime.RefreshNonce}
	specJSON, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	identityJSON, err := json.Marshal(identity)
	if err != nil {
		return nil, err
	}
	snap, err := r.deploySnapshot(ctx, d, map[string]string{"spec.json": string(specJSON), "identity.json": string(identityJSON)}, nil)
	if err != nil {
		return nil, err
	}
	resolved.Snapshots = append(resolved.Snapshots, *snap)
	return resolved, nil
}

// deployGC runs only after old Pods have exited (or after applying an unchanged
// runtime), and only after the new references have been persisted. Tests own copies.
func (r *ModelDeployReconciler) deployGC(ctx context.Context, d *api.ModelDeploy) error {
	keep := map[string]bool{}
	if d.Status.ResolvedRuntime != nil {
		for _, s := range d.Status.ResolvedRuntime.Snapshots {
			keep[s.Ref.Name] = true
		}
	}
	list := &corev1.ConfigMapList{}
	if err := r.List(ctx, list, client.InNamespace(d.Namespace)); err != nil {
		return err
	}
	for i := range list.Items {
		cm := &list.Items[i]
		if metav1.IsControlledBy(cm, d) && !keep[cm.Name] {
			if err := r.Delete(ctx, cm); client.IgnoreNotFound(err) != nil {
				return err
			}
		}
	}
	return nil
}

func (r *ModelDeployReconciler) deploySnapshot(ctx context.Context, d *api.ModelDeploy, data map[string]string, binary map[string][]byte) (*api.SnapshotReference, error) {
	size := 0
	for k, v := range data {
		size += len(k) + len(v)
	}
	for k, v := range binary {
		size += len(k) + len(v)
	}
	if size > 1<<20 {
		return nil, fmt.Errorf("config snapshot exceeds the ConfigMap 1MiB limit")
	}
	digest := deployHash(struct {
		Data   map[string]string
		Binary map[string][]byte
	}{data, binary})
	// Names include the owning CR UID, not its reusable name.
	name := "md-" + deployHash(string(d.UID))[:12] + "-" + digest[:32]
	cm := &corev1.ConfigMap{}
	err := r.Get(ctx, types.NamespacedName{Namespace: d.Namespace, Name: name}, cm)
	if err == nil {
		if !metav1.IsControlledBy(cm, d) || cm.Immutable == nil || !*cm.Immutable || !reflect.DeepEqual(cm.Data, data) || !reflect.DeepEqual(cm.BinaryData, binary) {
			return nil, fmt.Errorf("refusing unrelated or inconsistent snapshot %s", name)
		}
	} else if apierrors.IsNotFound(err) {
		yes := true
		cm = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: d.Namespace, Labels: map[string]string{deployUIDLabel: string(d.UID)}}, Immutable: &yes, Data: data, BinaryData: binary}
		if err = controllerutil.SetControllerReference(d, cm, r.Scheme); err != nil {
			return nil, err
		}
		if err = r.Create(ctx, cm); err != nil {
			return nil, err
		}
	} else {
		return nil, err
	}
	return &api.SnapshotReference{Ref: *deployRef(cm, "ConfigMap"), Digest: digest}, nil
}
