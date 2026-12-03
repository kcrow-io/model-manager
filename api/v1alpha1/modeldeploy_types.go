package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// +kubebuilder:validation:Enum=vllm;vllm-omni
type EngineType string

type WorkloadSpec struct {
	// +kubebuilder:validation:Enum=Deployment;StatefulSet
	// +kubebuilder:default=Deployment
	Kind string `json:"kind,omitempty"`
}

type ParallelismSpec struct {
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	Tensor int32 `json:"tensor,omitempty"`
}

// ConfigFile mounts a key from an explicitly refreshed ConfigMap snapshot.
type ConfigFile struct {
	ConfigMapRef LocalObjectReference `json:"configMapRef"`
	// +kubebuilder:validation:MinLength=1
	Key string `json:"key"`
	// +kubebuilder:validation:Pattern=`^/[^\x00]+$`
	MountPath string `json:"mountPath"`
}

type RuntimeSpec struct {
	Engine EngineType `json:"engine"`
	// Image may be a tag at input; execution always uses the resolved digest.
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`
	// +kubebuilder:validation:MaxLength=128
	RefreshNonce string `json:"refreshNonce,omitempty"`
	// +kubebuilder:default=false
	TrustRemoteCode bool             `json:"trustRemoteCode,omitempty"`
	Parallelism     *ParallelismSpec `json:"parallelism,omitempty"`
	// Reserved arguments are rejected by the engine command builder before resource creation.
	// +kubebuilder:validation:MaxItems=128
	ExtraArgs []string `json:"extraArgs,omitempty"`
	// +kubebuilder:validation:MaxItems=32
	// +listType=map
	// +listMapKey=mountPath
	ConfigFiles []ConfigFile `json:"configFiles,omitempty"`
}

type SchedulingSpec struct {
	NodeSelector map[string]string   `json:"nodeSelector,omitempty"`
	Tolerations  []corev1.Toleration `json:"tolerations,omitempty"`
	Affinity     *corev1.Affinity    `json:"affinity,omitempty"`
}

// EngineOptions includes only options with explicit supported-engine mappings.
type EngineOptions struct {
	// +kubebuilder:validation:Minimum=1
	MaxModelLength *int64 `json:"maxModelLength,omitempty"`
	// +kubebuilder:validation:Minimum=1
	MaxSequences *int32 `json:"maxSequences,omitempty"`
	// Decimal string avoids imprecise floating point API values.
	// +kubebuilder:validation:Pattern=`^(0\.[0-9]*[1-9][0-9]*|1(\.0+)?)$`
	GPUMemoryUtilization string `json:"gpuMemoryUtilization,omitempty"`
}

type ServingSpec struct {
	// +kubebuilder:validation:MinLength=1
	ServedModelName string `json:"servedModelName"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	Capabilities  []ServingCapability `json:"capabilities"`
	EngineOptions *EngineOptions      `json:"engineOptions,omitempty"`
}

type ModelDeploySpec struct {
	ArtifactRef LocalObjectReference `json:"artifactRef"`
	// +kubebuilder:default=false
	Suspend bool `json:"suspend,omitempty"`
	// +kubebuilder:default={kind:Deployment}
	Workload   WorkloadSpec                `json:"workload,omitempty"`
	Runtime    RuntimeSpec                 `json:"runtime"`
	Resources  corev1.ResourceRequirements `json:"resources,omitempty"`
	Scheduling *SchedulingSpec             `json:"scheduling,omitempty"`
	// +kubebuilder:validation:MaxItems=128
	// +listType=map
	// +listMapKey=name
	Environment []corev1.EnvVar `json:"environment,omitempty"`
	// SecurityContext is subject to cluster admission; no privileges are defaulted.
	SecurityContext *corev1.SecurityContext `json:"securityContext,omitempty"`
	// +kubebuilder:validation:XValidation:rule="quantity(string(self)).compareTo(quantity('0')) > 0",message="sharedMemorySize must be positive"
	SharedMemorySize *resource.Quantity `json:"sharedMemorySize,omitempty"`
	Serving          ServingSpec        `json:"serving"`
}

type ResolvedRuntime struct {
	Engine         EngineType             `json:"engine"`
	ImageDigest    string                 `json:"imageDigest"`
	ArtifactRef    corev1.ObjectReference `json:"artifactRef"`
	ArtifactDigest string                 `json:"artifactDigest"`
	SnapshotDigest string                 `json:"snapshotDigest"`
	Snapshots      []SnapshotReference    `json:"snapshots,omitempty"`
	ConfigSources  []ConfigSourceIdentity `json:"configSources,omitempty"`
}

type ConfigSourceIdentity struct {
	Ref    corev1.ObjectReference `json:"ref"`
	Key    string                 `json:"key"`
	Digest string                 `json:"digest"`
}

type RuntimeInstance struct {
	Ref      corev1.ObjectReference `json:"ref"`
	Revision string                 `json:"revision"`
	Ready    bool                   `json:"ready"`
}

type ServiceConnection struct {
	Name      string        `json:"name"`
	Namespace string        `json:"namespace"`
	DNS       string        `json:"dns"`
	ClusterIP string        `json:"clusterIP,omitempty"`
	Ports     []ServicePort `json:"ports"`
}

type ServicePort struct {
	Name       string             `json:"name"`
	Protocol   corev1.Protocol    `json:"protocol"`
	Port       int32              `json:"port"`
	TargetPort intstr.IntOrString `json:"targetPort"`
}

type ServingEndpoint struct {
	API             APIType             `json:"api"`
	RelativePath    string              `json:"relativePath"`
	InternalURL     string              `json:"internalURL"`
	ServedModelName string              `json:"servedModelName"`
	Capabilities    []ServingCapability `json:"capabilities"`
}

type ModelDeployStatus struct {
	ObservedGeneration int64  `json:"observedGeneration,omitempty"`
	DesiredRevision    string `json:"desiredRevision,omitempty"`
	ActiveRevision     string `json:"activeRevision,omitempty"`
	// Available is backend readiness, never a test conclusion.
	Available bool `json:"available"`
	// +listType=map
	// +listMapKey=type
	Conditions      []metav1.Condition      `json:"conditions,omitempty"`
	ResolvedRuntime *ResolvedRuntime        `json:"resolvedRuntime,omitempty"`
	WorkloadRef     *corev1.ObjectReference `json:"workloadRef,omitempty"`
	Instances       []RuntimeInstance       `json:"instances,omitempty"`
	Service         *ServiceConnection      `json:"service,omitempty"`
	Endpoints       []ServingEndpoint       `json:"endpoints,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=md
// +kubebuilder:printcolumn:name="Available",type=boolean,JSONPath=`.status.available`
type ModelDeploy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ModelDeploySpec   `json:"spec"`
	Status            ModelDeployStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ModelDeployList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ModelDeploy `json:"items"`
}
