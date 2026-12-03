package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"

	api "github.com/kcrow-io/model-manager/api/v1alpha1"
	"github.com/kcrow-io/model-manager/internal/artifact"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// artifactJob materializes input and narrowly scoped reporting credentials before
// creating a producer. Inputs contain paths to credentials, never their contents.
func (r *ModelArtifactReconciler) artifactJob(ctx context.Context, a *api.ModelArtifact, stage string) (*batchv1.Job, *corev1.ConfigMap, error) {
	name := artifactBase(a) + "-" + a.Status.Attempt.ID + "-" + stage
	metadata := func(suffix string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name + suffix, Namespace: a.Namespace, Labels: map[string]string{artifactUIDLabel: string(a.UID)}}
	}
	id := r.identity(a)
	src := artifactSource(a)
	data := map[string]string{}
	put := func(key string, v any) error { b, err := json.Marshal(v); data[key] = string(b); return err }
	if stage == "resolve" {
		revision := a.Spec.Source.Revision
		if revision == "" {
			revision = "main"
		}
		if err := put("request.json", artifact.ResolveRequest{Identity: id, Source: src, Revision: revision}); err != nil {
			return nil, nil, err
		}
	} else {
		creds := ""
		if a.Spec.Source.CredentialsSecretRef != nil {
			creds = "/credentials/token"
		}
		if err := put("download.json", artifact.DownloadRequest{Identity: id, Source: src, WorkDir: "/work", CredentialsFile: creds}); err != nil {
			return nil, nil, err
		}
		if err := put("publish.json", artifact.PublishRequest{Identity: id, Source: src, WorkDir: "/work", ModelPath: artifactModelPath(a)}); err != nil {
			return nil, nil, err
		}
	}
	yes := true
	input := &corev1.ConfigMap{ObjectMeta: metadata("-input"), Immutable: &yes, Data: data}
	if err := r.ensureArtifactObject(ctx, a, input); err != nil {
		return nil, nil, err
	}
	// Even controller-owned snapshots cannot silently drift after a tool image change.
	if !reflect.DeepEqual(input.Data, data) || input.Immutable == nil || !*input.Immutable {
		return nil, nil, fmt.Errorf("artifact input snapshot mismatch")
	}
	result := &corev1.ConfigMap{ObjectMeta: metadata("-result"), Data: map[string]string{}}
	if err := r.ensureArtifactObject(ctx, a, result); err != nil {
		return nil, nil, err
	}
	sa := &corev1.ServiceAccount{ObjectMeta: metadata("")}
	if err := r.ensureArtifactObject(ctx, a, sa); err != nil {
		return nil, nil, err
	}
	role := &rbacv1.Role{ObjectMeta: metadata(""), Rules: []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, ResourceNames: []string{result.Name}, Verbs: []string{"get", "update"}}}}
	if err := r.ensureArtifactObject(ctx, a, role); err != nil {
		return nil, nil, err
	}
	if !reflect.DeepEqual(role.Rules, []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, ResourceNames: []string{result.Name}, Verbs: []string{"get", "update"}}}) {
		return nil, nil, fmt.Errorf("artifact report Role drift")
	}
	binding := &rbacv1.RoleBinding{ObjectMeta: metadata(""), RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name}, Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: name, Namespace: a.Namespace}}}
	if err := r.ensureArtifactObject(ctx, a, binding); err != nil {
		return nil, nil, err
	}
	volumes := []corev1.Volume{{Name: "input", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: input.Name}}}}}
	mounts := []corev1.VolumeMount{{Name: "input", MountPath: "/input", ReadOnly: true}}
	base := corev1.Container{Name: stage, Image: r.ToolImage, Command: []string{"model-tool"}, VolumeMounts: mounts}
	report := []string{"--result-configmap", result.Name, "--namespace", a.Namespace}
	pod := corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, ServiceAccountName: name}
	addSecret := func(c *corev1.Container) {
		if a.Spec.Source.CredentialsSecretRef != nil {
			volumes = append(volumes, corev1.Volume{Name: "credentials", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: a.Spec.Source.CredentialsSecretRef.Name}}})
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "credentials", MountPath: "/credentials", ReadOnly: true})
		}
	}
	if stage == "resolve" {
		base.Args = append([]string{"resolve", "--request", "/input/request.json"}, report...)
		if a.Spec.Source.CredentialsSecretRef != nil {
			base.Args = append(base.Args, "--credentials-file", "/credentials/token")
		}
		addSecret(&base)
	} else {
		volumes = append(volumes, corev1.Volume{Name: "work", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: a.Status.Storage.PVCRef.Name}}})
		base.VolumeMounts = append(base.VolumeMounts, corev1.VolumeMount{Name: "work", MountPath: "/work"})
		download := base.DeepCopy()
		download.Name = "download"
		download.Args = append([]string{"download", "--request", "/input/download.json", "--report-errors-only"}, report...)
		addSecret(download)
		pod.InitContainers = []corev1.Container{*download}
		base.Name = "publish"
		base.Args = append([]string{"publish", "--request", "/input/publish.json"}, report...)
	}
	pod.Containers = []corev1.Container{base}
	pod.Volumes = volumes
	zero := int32(0)
	deadline := int64(24 * 60 * 60)
	job := &batchv1.Job{ObjectMeta: metadata(""), Spec: batchv1.JobSpec{BackoffLimit: &zero, ActiveDeadlineSeconds: &deadline, Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{artifactUIDLabel: string(a.UID)}}, Spec: pod}}}
	if err := r.ensureArtifactObject(ctx, a, job); err != nil {
		return nil, nil, err
	}
	return job, result, nil
}

func (r *ModelArtifactReconciler) ensureArtifactObject(ctx context.Context, a *api.ModelArtifact, obj client.Object) error {
	key := types.NamespacedName{Namespace: obj.GetNamespace(), Name: obj.GetName()}
	wanted := obj.DeepCopyObject().(client.Object)
	err := r.Get(ctx, key, obj)
	if err == nil {
		if !artifactOwned(a, obj) || !metav1.IsControlledBy(obj, a) {
			return fmt.Errorf("refusing to adopt unrelated %T %s", obj, key)
		}
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	if err := controllerutil.SetControllerReference(a, wanted, r.Scheme); err != nil {
		return err
	}
	if err := r.Create(ctx, wanted); err != nil {
		return err
	}
	return r.Get(ctx, key, obj)
}
