package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +kubebuilder:validation:Enum=HuggingFace;ModelScope
type SourceType string

// ArtifactSource is immutable, including the credential reference; Secret contents may rotate.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="source is immutable; rotate credentials in the referenced Secret"
type ArtifactSource struct {
	Type SourceType `json:"type"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Repository string `json:"repository"`
	// +kubebuilder:default=main
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Revision             string                `json:"revision,omitempty"`
	CredentialsSecretRef *LocalObjectReference `json:"credentialsSecretRef,omitempty"`
}

// RelativePath rejects absolute paths, backslashes and parent traversal. Symlinks require tool-side checks.
// +kubebuilder:validation:Pattern=`^([.]|([.]?[^./\\][^/\\]*|[.][.][^/\\]+))(/([.]|[.]?[^./\\][^/\\]*|[.][.][^/\\]+))*$`
// +kubebuilder:validation:MaxLength=1024
type RelativePath string

// +kubebuilder:validation:XValidation:rule="quantity(string(self.size)).compareTo(quantity(string(oldSelf.size))) >= 0",message="storage size may only increase"
// +kubebuilder:validation:XValidation:rule="has(self.storageClassName) == has(oldSelf.storageClassName)",message="storageClassName presence is immutable"
type ArtifactStorageSpec struct {
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="storageClassName is immutable"
	// +kubebuilder:validation:Optional
	StorageClassName *string `json:"storageClassName,omitempty"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=3
	// +listType=set
	// +kubebuilder:validation:items:Enum=ReadWriteOnce;ReadOnlyMany;ReadWriteMany;ReadWriteOncePod
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="accessModes are immutable"
	AccessModes []corev1.PersistentVolumeAccessMode `json:"accessModes"`
	// +kubebuilder:validation:XValidation:rule="quantity(string(self)).compareTo(quantity('0')) > 0",message="size must be positive"
	Size resource.Quantity `json:"size"`
}

type ModelArtifactSpec struct {
	Source ArtifactSource `json:"source"`
	// +kubebuilder:default="."
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="modelPath is immutable"
	ModelPath RelativePath        `json:"modelPath,omitempty"`
	Storage   ArtifactStorageSpec `json:"storage"`
	// +kubebuilder:validation:Enum=Retain;Delete
	// +kubebuilder:default=Retain
	DeletionPolicy string `json:"deletionPolicy,omitempty"`
	// +kubebuilder:validation:MaxLength=128
	RetryNonce string `json:"retryNonce,omitempty"`
}

// +kubebuilder:validation:Enum=Pending;Resolving;Downloading;Scanning;Ready;Failed
type ArtifactPhase string

type ResolvedSource struct {
	Type       SourceType  `json:"type"`
	Repository string      `json:"repository"`
	Commit     string      `json:"commit"`
	ResolvedAt metav1.Time `json:"resolvedAt"`
}

type ArtifactStorageStatus struct {
	PVCRef            corev1.ObjectReference `json:"pvcRef"`
	RequestedCapacity resource.Quantity      `json:"requestedCapacity"`
	ActualCapacity    resource.Quantity      `json:"actualCapacity"`
	// ExpansionState follows observed PVC conditions, independently of artifact readiness.
	ExpansionState string `json:"expansionState,omitempty"`
}

type ArtifactContent struct {
	FileCount      int64        `json:"fileCount"`
	TotalBytes     int64        `json:"totalBytes"`
	ManifestDigest string       `json:"manifestDigest"`
	ManifestPath   string       `json:"manifestPath"`
	ModelEntry     RelativePath `json:"modelEntry"`
}

// FactEvidence records why an individual fact is known or unknown.
type FactEvidence struct {
	// +kubebuilder:validation:Enum=Known;Unknown
	State  string   `json:"state"`
	Values []string `json:"values,omitempty"`
	// Paths point to metadata files; snippets never execute remote code.
	Paths  []string `json:"paths,omitempty"`
	Reason string   `json:"reason,omitempty"`
}

type ArtifactFacts struct {
	Architecture        *FactEvidence `json:"architecture,omitempty"`
	WeightFormats       *FactEvidence `json:"weightFormats,omitempty"`
	Quantization        *FactEvidence `json:"quantization,omitempty"`
	CandidateTasks      *FactEvidence `json:"candidateTasks,omitempty"`
	InputModalities     *FactEvidence `json:"inputModalities,omitempty"`
	OutputModalities    *FactEvidence `json:"outputModalities,omitempty"`
	Tokenizer           *FactEvidence `json:"tokenizer,omitempty"`
	ChatTemplate        *FactEvidence `json:"chatTemplate,omitempty"`
	EmbeddingDimensions *FactEvidence `json:"embeddingDimensions,omitempty"`
}

type ScanSummary struct {
	ToolImageDigest string `json:"toolImageDigest"`
	RulesVersion    string `json:"rulesVersion"`
	// +kubebuilder:validation:MaxItems=128
	Checked []string `json:"checked,omitempty"`
	// +kubebuilder:validation:MaxItems=128
	Unchecked []Diagnostic `json:"unchecked,omitempty"`
	// +kubebuilder:validation:MaxItems=64
	Errors []Diagnostic `json:"errors,omitempty"`
	// +kubebuilder:validation:MaxItems=64
	Warnings []Diagnostic `json:"warnings,omitempty"`
}

type ModelArtifactStatus struct {
	ObservedGeneration int64         `json:"observedGeneration,omitempty"`
	Phase              ArtifactPhase `json:"phase,omitempty"`
	// +listType=map
	// +listMapKey=type
	Conditions     []metav1.Condition     `json:"conditions,omitempty"`
	Attempt        *AttemptIdentity       `json:"attempt,omitempty"`
	ResolvedSource *ResolvedSource        `json:"resolvedSource,omitempty"`
	Storage        *ArtifactStorageStatus `json:"storage,omitempty"`
	Content        *ArtifactContent       `json:"content,omitempty"`
	Facts          *ArtifactFacts         `json:"facts,omitempty"`
	Scan           *ScanSummary           `json:"scan,omitempty"`
	ToolResult     *ToolResultReference   `json:"toolResult,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=ma
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
type ModelArtifact struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ModelArtifactSpec   `json:"spec"`
	Status            ModelArtifactStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ModelArtifactList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ModelArtifact `json:"items"`
}
