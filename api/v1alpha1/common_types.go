package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TaskType names a task. Engine/protocol compatibility is checked by the fixed executor.
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=64
type TaskType string

// APIType identifies a serving protocol, not an arbitrary URL.
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=64
type APIType string

// Modality is checked against the fixed executor's explicit protocol matrix.
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=64
type Modality string

// ServingCapability is an explicit user declaration, not a scan or test conclusion.
type ServingCapability struct {
	Task TaskType `json:"task"`
	API  APIType  `json:"api"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=4
	// +listType=set
	InputModalities []Modality `json:"inputModalities"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=4
	// +listType=set
	OutputModalities []Modality `json:"outputModalities"`
}

// LocalObjectReference cannot cross a namespace boundary.
type LocalObjectReference struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// SnapshotReference identifies an immutable controller-owned ConfigMap.
type SnapshotReference struct {
	Ref    corev1.ObjectReference `json:"ref"`
	Digest string                 `json:"digest"`
}

// AttemptIdentity distinguishes stale Job and tool results from the current execution.
type AttemptIdentity struct {
	ID string `json:"id"`
	// +kubebuilder:validation:Minimum=1
	Number    int32                   `json:"number"`
	StartedAt *metav1.Time            `json:"startedAt,omitempty"`
	JobRef    *corev1.ObjectReference `json:"jobRef,omitempty"`
}

// ToolResultReference permits restart-safe publication before Job cleanup.
type ToolResultReference struct {
	SchemaVersion   string             `json:"schemaVersion"`
	AttemptID       string             `json:"attemptID"`
	ResourceUID     string             `json:"resourceUID"`
	ToolImageDigest string             `json:"toolImageDigest"`
	SummaryRef      *SnapshotReference `json:"summaryRef,omitempty"`
	ReportPath      string             `json:"reportPath,omitempty"`
	Digest          string             `json:"digest,omitempty"`
	Complete        bool               `json:"complete"`
}

// +kubebuilder:validation:Enum=Passed;Failed;Skipped;NotObserved
type CheckOutcome string

// Diagnostic is bounded evidence rather than unstructured tool output.
type Diagnostic struct {
	Code string `json:"code"`
	// +kubebuilder:validation:MaxLength=2048
	Message string `json:"message"`
	Path    string `json:"path,omitempty"`
}
