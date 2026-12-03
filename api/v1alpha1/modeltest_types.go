package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const CancelAnnotation = "models.modelmanager.io/cancel"

// +kubebuilder:validation:Enum=Online;Isolated
type TestMode string

// +kubebuilder:validation:Enum=Startup;MinimalRequest;Quality;Performance
type TestCheck string

// +kubebuilder:validation:Enum=Pending;Preparing;Running;Succeeded;Failed;Cancelled;TimedOut
type TestPhase string

type FixtureAssertions struct {
	// +kubebuilder:validation:Minimum=1
	ExpectedDimensions *int32 `json:"expectedDimensions,omitempty"`
	// +kubebuilder:validation:Minimum=1
	ExpectedItems *int32 `json:"expectedItems,omitempty"`
	// +kubebuilder:validation:Minimum=1
	ImageWidth *int32 `json:"imageWidth,omitempty"`
	// +kubebuilder:validation:Minimum=1
	ImageHeight *int32 `json:"imageHeight,omitempty"`
	// +kubebuilder:validation:Minimum=1
	SampleRate *int32 `json:"sampleRate,omitempty"`
}

// TestFixture supplies fixed-protocol input, not a script or arbitrary request template.
// Media paths refer to the read-only dataset mount.
type TestFixture struct {
	// +kubebuilder:validation:MinLength=1
	Name string   `json:"name"`
	Task TaskType `json:"task"`
	// +kubebuilder:validation:MaxLength=16384
	TextInput string        `json:"textInput,omitempty"`
	AudioPath *RelativePath `json:"audioPath,omitempty"`
	ImagePath *RelativePath `json:"imagePath,omitempty"`
	// +kubebuilder:validation:MaxItems=128
	Documents []string `json:"documents,omitempty"`
	// +kubebuilder:validation:MaxItems=32
	References []string           `json:"references,omitempty"`
	Assertions *FixtureAssertions `json:"assertions,omitempty"`
}

type DatasetSpec struct {
	PVCRef LocalObjectReference `json:"pvcRef"`
	Path   RelativePath         `json:"path"`
}

// PositiveDuration is bounded to avoid effectively unbounded Jobs.
// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(h|m|s|ms))+$`
// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s') && duration(self) <= duration('168h')",message="duration must be positive and at most 168h"
type PositiveDuration string

// +kubebuilder:validation:XValidation:rule="has(self.requestCount) != has(self.duration)",message="specify exactly one of requestCount or duration"
type PerformanceSpec struct {
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1024
	Concurrency int32 `json:"concurrency,omitempty"`
	// +kubebuilder:validation:Minimum=1
	RequestCount *int64            `json:"requestCount,omitempty"`
	Duration     *PositiveDuration `json:"duration,omitempty"`
	// +kubebuilder:default=false
	Streaming bool `json:"streaming,omitempty"`
}

type TestTimeout struct {
	// +kubebuilder:default="60m"
	Total PositiveDuration `json:"total,omitempty"`
	// +kubebuilder:default="20m"
	Startup PositiveDuration `json:"startup,omitempty"`
	// +kubebuilder:default="2m"
	Request PositiveDuration `json:"request,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="test spec is immutable; create a new ModelTest to rerun"
// +kubebuilder:validation:XValidation:rule="!self.checks.exists(c, c == 'Quality') || has(self.dataset)",message="Quality requires a dataset"
// +kubebuilder:validation:XValidation:rule="!self.checks.exists(c, c == 'Performance') || has(self.performance)",message="Performance requires performance settings"
type ModelTestSpec struct {
	DeployRef LocalObjectReference `json:"deployRef"`
	// +kubebuilder:default=Online
	Mode TestMode `json:"mode,omitempty"`
	// Empty means all tasks declared by the execution-time deployment snapshot.
	// +kubebuilder:validation:MaxItems=32
	// +listType=set
	Tasks []TaskType `json:"tasks,omitempty"`
	// +kubebuilder:default={MinimalRequest}
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=4
	// +listType=set
	Checks []TestCheck `json:"checks,omitempty"`
	// +kubebuilder:validation:MaxItems=64
	// +listType=map
	// +listMapKey=name
	Fixtures    []TestFixture    `json:"fixtures,omitempty"`
	Dataset     *DatasetSpec     `json:"dataset,omitempty"`
	Performance *PerformanceSpec `json:"performance,omitempty"`
	// +kubebuilder:default={total:"60m",startup:"20m",request:"2m"}
	Timeout TestTimeout `json:"timeout,omitempty"`
}

// ExecutionSnapshot is persisted before authorization, and never selected at object creation.
type ExecutionSnapshot struct {
	DeployRef        corev1.ObjectReference  `json:"deployRef"`
	DeployGeneration int64                   `json:"deployGeneration"`
	RuntimeRevision  string                  `json:"runtimeRevision"`
	Runtime          ResolvedRuntime         `json:"runtime"`
	ToolImageDigest  string                  `json:"toolImageDigest"`
	TargetPodRef     *corev1.ObjectReference `json:"targetPodRef,omitempty"`
	Dataset          *InputIdentity          `json:"dataset,omitempty"`
	Fixtures         *InputIdentity          `json:"fixtures,omitempty"`
	Tasks            []ServingCapability     `json:"tasks"`
	// Snapshots are test-owned so a Running isolated test survives deployment deletion.
	Snapshots []SnapshotReference `json:"snapshots,omitempty"`
}

type InputIdentity struct {
	Ref            *corev1.ObjectReference `json:"ref,omitempty"`
	Version        string                  `json:"version"`
	ManifestDigest string                  `json:"manifestDigest"`
}

// ExecutionAuthorization is a durable handshake for the controlled engine launcher.
type ExecutionAuthorization struct {
	AttemptID        string             `json:"attemptID"`
	RuntimeRevision  string             `json:"runtimeRevision"`
	SnapshotDigest   string             `json:"snapshotDigest"`
	AuthorizedAt     metav1.Time        `json:"authorizedAt"`
	AuthorizationRef *SnapshotReference `json:"authorizationRef,omitempty"`
}

// MetricValue is decimal text because Kubernetes schemas do not support non-finite numbers.
// +kubebuilder:validation:Pattern=`^-?[0-9]+(\.[0-9]+)?([eE][+-]?[0-9]+)?$`
type MetricValue string

type QualityMetrics struct {
	EvaluatedSamples     int64        `json:"evaluatedSamples"`
	FailedSamples        int64        `json:"failedSamples"`
	NormalizationVersion string       `json:"normalizationVersion"`
	ExactMatch           *MetricValue `json:"exactMatch,omitempty"`
	TokenF1              *MetricValue `json:"tokenF1,omitempty"`
	CER                  *MetricValue `json:"cer,omitempty"`
	WER                  *MetricValue `json:"wer,omitempty"`
}

type LatencyMetrics struct {
	P50 *MetricValue `json:"p50,omitempty"`
	P90 *MetricValue `json:"p90,omitempty"`
	P95 *MetricValue `json:"p95,omitempty"`
	P99 *MetricValue `json:"p99,omitempty"`
}

type PerformanceMetrics struct {
	CompletedRequests        int64           `json:"completedRequests"`
	FailedRequests           int64           `json:"failedRequests"`
	TimedOutRequests         int64           `json:"timedOutRequests"`
	WindowSeconds            MetricValue     `json:"windowSeconds"`
	WarmupIncluded           bool            `json:"warmupIncluded"`
	NonExclusive             bool            `json:"nonExclusive"`
	SuccessRate              *MetricValue    `json:"successRate,omitempty"`
	RequestsPerSecond        *MetricValue    `json:"requestsPerSecond,omitempty"`
	LatencyMilliseconds      *LatencyMetrics `json:"latencyMilliseconds,omitempty"`
	FirstContentMilliseconds *LatencyMetrics `json:"firstContentMilliseconds,omitempty"`
	OutputTokensPerSecond    *MetricValue    `json:"outputTokensPerSecond,omitempty"`
	VectorsPerSecond         *MetricValue    `json:"vectorsPerSecond,omitempty"`
	ImagesPerSecond          *MetricValue    `json:"imagesPerSecond,omitempty"`
	InputAudioSeconds        *MetricValue    `json:"inputAudioSeconds,omitempty"`
	OutputAudioSeconds       *MetricValue    `json:"outputAudioSeconds,omitempty"`
	RealTimeFactor           *MetricValue    `json:"realTimeFactor,omitempty"`
}

type ResultArtifact struct {
	Path      RelativePath `json:"path"`
	Kind      string       `json:"kind"`
	Digest    string       `json:"digest,omitempty"`
	SizeBytes int64        `json:"sizeBytes,omitempty"`
	Complete  bool         `json:"complete"`
	Truncated bool         `json:"truncated,omitempty"`
	Reason    string       `json:"reason,omitempty"`
}

type TestCheckResult struct {
	Task       TaskType     `json:"task,omitempty"`
	Check      TestCheck    `json:"check"`
	Outcome    CheckOutcome `json:"outcome"`
	Dependency bool         `json:"dependency"`
	Reason     string       `json:"reason,omitempty"`
	// +kubebuilder:validation:MaxLength=2048
	Message     string              `json:"message,omitempty"`
	Quality     *QualityMetrics     `json:"quality,omitempty"`
	Performance *PerformanceMetrics `json:"performance,omitempty"`
	// Missing observations must be explicit, not zero-valued measurements.
	// +kubebuilder:validation:MaxItems=64
	Unobserved []Diagnostic `json:"unobserved,omitempty"`
	// +kubebuilder:validation:MaxItems=32
	Artifacts []ResultArtifact `json:"artifacts,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="!has(oldSelf.phase) || !(oldSelf.phase in ['Succeeded', 'Failed', 'Cancelled', 'TimedOut']) || self == oldSelf",message="terminal test status is frozen"
type ModelTestStatus struct {
	ObservedGeneration int64     `json:"observedGeneration,omitempty"`
	Phase              TestPhase `json:"phase,omitempty"`
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	Deadline   *metav1.Time       `json:"deadline,omitempty"`
	StartedAt  *metav1.Time       `json:"startedAt,omitempty"`
	FinishedAt *metav1.Time       `json:"finishedAt,omitempty"`
	// Once set, cancellation is never cleared by the controller.
	CancelAcceptedAt *metav1.Time            `json:"cancelAcceptedAt,omitempty"`
	Attempt          *AttemptIdentity        `json:"attempt,omitempty"`
	Execution        *ExecutionSnapshot      `json:"execution,omitempty"`
	Authorization    *ExecutionAuthorization `json:"authorization,omitempty"`
	ToolResult       *ToolResultReference    `json:"toolResult,omitempty"`
	// +kubebuilder:validation:MaxItems=256
	Results []TestCheckResult `json:"results,omitempty"`
	// +kubebuilder:validation:MaxItems=32
	Artifacts []ResultArtifact `json:"artifacts,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=mt
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
type ModelTest struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ModelTestSpec   `json:"spec"`
	Status            ModelTestStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ModelTestList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ModelTest `json:"items"`
}
