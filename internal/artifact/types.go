// Package artifact prepares immutable model repositories without executing model code.
// Callers must keep the work directory private from concurrent external writers.
package artifact

const SchemaVersion = "artifact.modelmanager.io/v1alpha1"
const RulesVersion = "static-v1"
const ManifestVersion = "sha256-json-v1"

type Identity struct {
	SchemaVersion string `json:"schemaVersion"`
	ResourceUID   string `json:"resourceUID"`
	Attempt       string `json:"attempt"`
	ToolVersion   string `json:"toolVersion"`
}

type Source struct {
	Type       string `json:"type"` // HuggingFace or ModelScope
	Repository string `json:"repository"`
	Commit     string `json:"commit"` // full immutable 40-character commit ID
}

type ResolveRequest struct {
	Identity
	Source   Source `json:"source"`
	Revision string `json:"revision"`
}
type ResolveResult struct {
	Identity
	Source Source `json:"source"`
}

type DownloadRequest struct {
	Identity
	Source  Source `json:"source"`
	WorkDir string `json:"workDir"`
	// Credentials are read only by the source client. Never included in results or args.
	CredentialsFile string `json:"credentialsFile,omitempty"`
}
type DownloadResult struct {
	Identity
	Source      Source `json:"source"`
	StagingPath string `json:"stagingPath"`
}

type ScanRequest struct {
	Identity
	Root      string `json:"root"`
	ModelPath string `json:"modelPath"`
	Source    Source `json:"source"`
}
type File struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Manifest is hashed as encoding/json.Marshal of this struct, with sorted Files,
// slash-separated UTF-8 paths, lowercase hex hashes, and no trailing newline.
// Every regular repository file is included; modes, mtimes and metadata are not.
type Manifest struct {
	Version string `json:"version"`
	Files   []File `json:"files"`
}
type Evidence struct {
	Path    string `json:"path"`
	Pointer string `json:"pointer"`
}
type Fact struct {
	Status   string     `json:"status"` // Known or Unknown, never a compatibility promise
	Value    any        `json:"value,omitempty"`
	Evidence []Evidence `json:"evidence,omitempty"`
	Reason   string     `json:"reason,omitempty"`
}
type ScanResult struct {
	Identity
	Source         Source          `json:"source"`
	RulesVersion   string          `json:"rulesVersion"`
	ModelPath      string          `json:"modelPath"`
	Manifest       Manifest        `json:"manifest"`
	ManifestSHA256 string          `json:"manifestSHA256"`
	FileCount      int             `json:"fileCount"`
	TotalBytes     int64           `json:"totalBytes"`
	Facts          map[string]Fact `json:"facts"`
	Checked        []string        `json:"checked"`
	Unchecked      []string        `json:"unchecked"`
	Warnings       []string        `json:"warnings,omitempty"`
}
type PublishRequest struct {
	Identity
	Source    Source `json:"source"`
	WorkDir   string `json:"workDir"`
	ModelPath string `json:"modelPath"`
}
type PublishResult struct {
	Identity
	Source         Source      `json:"source"`
	ArtifactPath   string      `json:"artifactPath"`
	ManifestPath   string      `json:"manifestPath"`
	ScanPath       string      `json:"scanPath"`
	Scan           *ScanResult `json:"scan,omitempty"` // bounded summary; Files omitted
	ModelPath      string      `json:"modelPath"`
	ManifestSHA256 string      `json:"manifestSHA256"`
	FileCount      int         `json:"fileCount"`
	TotalBytes     int64       `json:"totalBytes"`
}
