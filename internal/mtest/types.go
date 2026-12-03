// Package mtest implements the fixed, offline-configured model test executor.
// It does not select deployments, start engines, or interpret Kubernetes APIs.
package mtest

import (
	"context"
	"net/http"
	"time"
)

const SchemaVersion = "mtest/v1"
const NormalizationVersion = "unicode-lower-whitespace-v1"

type Protocol string

const (
	Chat       Protocol = "OpenAIChat"
	Completion Protocol = "OpenAICompletion"
	Embedding  Protocol = "OpenAIEmbedding"
	Rerank     Protocol = "Rerank"
	ASR        Protocol = "OpenAITranscription"
	Image      Protocol = "OpenAIImage"
	Speech     Protocol = "OpenAISpeech"
)

type Check string

const (
	Startup        Check = "Startup"
	MinimalRequest Check = "MinimalRequest"
	Quality        Check = "Quality"
	Performance    Check = "Performance"
)

type Outcome string

const (
	Passed      Outcome = "Passed"
	Failed      Outcome = "Failed"
	Skipped     Outcome = "Skipped"
	NotObserved Outcome = "NotObserved"
)

type Identity struct {
	SchemaVersion string `json:"schemaVersion"`
	ResourceUID   string `json:"resourceUID"`
	ExecutionID   string `json:"executionID"`
	ToolVersion   string `json:"toolVersion"`
}
type Assertions struct {
	ExpectedDimensions int     `json:"expectedDimensions,omitempty"`
	ExpectedItems      int     `json:"expectedItems,omitempty"`
	ImageWidth         int     `json:"imageWidth,omitempty"`
	ImageHeight        int     `json:"imageHeight,omitempty"`
	SampleRate         int     `json:"sampleRate,omitempty"`
	MinAudioDuration   float64 `json:"minAudioDuration,omitempty"`
	MaxAudioDuration   float64 `json:"maxAudioDuration,omitempty"`
}
type Fixture struct {
	Text       string     `json:"text,omitempty"`
	Documents  []string   `json:"documents,omitempty"`
	Audio      []byte     `json:"audio,omitempty"`
	Assertions Assertions `json:"assertions,omitempty"`
}
type TaskSpec struct {
	Name             string   `json:"name"`
	Protocol         Protocol `json:"protocol"`
	InputModalities  []string `json:"inputModalities"`
	OutputModalities []string `json:"outputModalities"`
	Fixture          *Fixture `json:"fixture,omitempty"`
}
type PerformanceConfig struct {
	Concurrency  int           `json:"concurrency"`
	RequestCount int           `json:"requestCount,omitempty"`
	Duration     time.Duration `json:"duration,omitempty"`
	Streaming    bool          `json:"streaming,omitempty"`
}
type Request struct {
	Identity
	Engine         string            `json:"engine"`
	EngineVersion  string            `json:"engineVersion"`
	BaseURL        string            `json:"baseURL"`
	Model          string            `json:"model"`
	Tasks          []TaskSpec        `json:"tasks"`
	Checks         []Check           `json:"checks"`
	DatasetRoot    string            `json:"datasetRoot,omitempty"`
	DatasetPath    string            `json:"datasetPath,omitempty"`
	Performance    PerformanceConfig `json:"performance,omitempty"`
	RequestTimeout time.Duration     `json:"requestTimeout,omitempty"`
	StartupTimeout time.Duration     `json:"startupTimeout,omitempty"`
	// StartupObserved must come from the controller's immutable execution evidence.
	StartupObserved bool   `json:"startupObserved,omitempty"`
	Online          bool   `json:"online,omitempty"`
	ReportDir       string `json:"reportDir,omitempty"`
	MaxReportBytes  int64  `json:"maxReportBytes,omitempty"`
	// Client supports deterministic static-response tests without a server.
	Client *http.Client `json:"-"`
	// TargetGuard is called before each request. Controllers own target identity checks.
	TargetGuard func(context.Context) error `json:"-"`
}
type Observation struct {
	Text                string         `json:"text,omitempty"`
	Items               int            `json:"items,omitempty"`
	Dimensions          int            `json:"dimensions,omitempty"`
	AudioSeconds        float64        `json:"audioSeconds,omitempty"`
	SampleRate          int            `json:"sampleRate,omitempty"`
	Width               int            `json:"width,omitempty"`
	Height              int            `json:"height,omitempty"`
	OutputTokens        *int64         `json:"outputTokens,omitempty"`
	FirstContentLatency *time.Duration `json:"firstContentLatency,omitempty"`
	NotObserved         []string       `json:"notObserved,omitempty"`
}
type QualityMetrics struct {
	Samples             int      `json:"samples"`
	Normalization       string   `json:"normalization"`
	ExactMatch          *float64 `json:"exactMatch,omitempty"`
	TokenF1             *float64 `json:"tokenF1,omitempty"`
	CER                 *float64 `json:"cer,omitempty"`
	WER                 *float64 `json:"wer,omitempty"`
	CharacterEdits      int      `json:"characterEdits,omitempty"`
	ReferenceCharacters int      `json:"referenceCharacters,omitempty"`
	WordEdits           int      `json:"wordEdits,omitempty"`
	ReferenceWords      int      `json:"referenceWords,omitempty"`
	EmptyReferences     int      `json:"emptyReferences,omitempty"`
}
type PerformanceMetrics struct {
	LimitReached          bool           `json:"limitReached,omitempty"`
	Completed             int            `json:"completed"`
	Failed                int            `json:"failed"`
	TimedOut              int            `json:"timedOut"`
	SuccessRate           float64        `json:"successRate"`
	Window                time.Duration  `json:"window"`
	RequestsPerSecond     float64        `json:"requestsPerSecond"`
	P50                   time.Duration  `json:"p50"`
	P90                   time.Duration  `json:"p90"`
	P99                   time.Duration  `json:"p99"`
	FirstContentP50       *time.Duration `json:"firstContentP50,omitempty"`
	OutputTokensPerSecond *float64       `json:"outputTokensPerSecond,omitempty"`
	UnitsPerSecond        *float64       `json:"unitsPerSecond,omitempty"`
	Unit                  string         `json:"unit,omitempty"`
	RealTimeFactor        *float64       `json:"realTimeFactor,omitempty"`
	NotObserved           []string       `json:"notObserved,omitempty"`
	Policy                string         `json:"policy"`
	NonExclusive          bool           `json:"nonExclusive"`
}
type CheckResult struct {
	Task        string              `json:"task,omitempty"`
	Check       Check               `json:"check"`
	Outcome     Outcome             `json:"outcome"`
	Reason      string              `json:"reason,omitempty"`
	Dependency  bool                `json:"dependency,omitempty"`
	Observation *Observation        `json:"observation,omitempty"`
	Quality     *QualityMetrics     `json:"quality,omitempty"`
	Performance *PerformanceMetrics `json:"performance,omitempty"`
}
type DatasetManifest struct {
	SHA256  string        `json:"sha256"`
	Files   []DatasetFile `json:"files"`
	Samples int           `json:"samples"`
	Policy  string        `json:"policy"`
}
type DatasetFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}
type Report struct {
	Identity
	FixtureVersion string           `json:"fixtureVersion"`
	Started        time.Time        `json:"started"`
	Finished       time.Time        `json:"finished"`
	Results        []CheckResult    `json:"results"`
	Dataset        *DatasetManifest `json:"dataset,omitempty"`
	Complete       bool             `json:"complete"`
	Saved          bool             `json:"saved"`
	Error          string           `json:"error,omitempty"`
}
