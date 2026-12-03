// Package v1alpha1 contains the model-manager API.
// +kubebuilder:object:generate=true
// +groupName=models.modelmanager.io
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	GroupVersion  = schema.GroupVersion{Group: "models.modelmanager.io", Version: "v1alpha1"}
	SchemeBuilder = runtime.NewSchemeBuilder(func(scheme *runtime.Scheme) error {
		scheme.AddKnownTypes(GroupVersion, &ModelArtifact{}, &ModelArtifactList{}, &ModelDeploy{}, &ModelDeployList{}, &ModelTest{}, &ModelTestList{})
		metav1.AddToGroupVersion(scheme, GroupVersion)
		return nil
	})
	AddToScheme = SchemeBuilder.AddToScheme
)
