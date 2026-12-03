package artifact

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
)

// scanSummary caps every fact independently; large metadata stays in scan.json.
func scanSummary(scan ScanResult) *ScanResult {
	scan.Manifest.Files = nil
	facts := make(map[string]Fact, len(scan.Facts))
	for key, fact := range scan.Facts {
		encoded, err := json.Marshal(fact)
		if err != nil || len(encoded) > 2048 {
			fact = Fact{Status: "Unknown", Reason: "fact exceeds result summary limit; inspect full scan report"}
		}
		facts[key] = fact
	}
	scan.Facts = facts
	scan.Warnings = append([]string(nil), scan.Warnings...)
	if len(scan.Warnings) > 16 {
		scan.Warnings = scan.Warnings[:16]
	}
	for i, w := range scan.Warnings {
		if len(w) > 512 {
			scan.Warnings[i] = w[:512] + "..."
		}
	}
	return &scan
}

func validateIdentity(id Identity) error {
	if id.SchemaVersion != SchemaVersion || id.ResourceUID == "" || id.Attempt == "" || id.ToolVersion == "" {
		return errors.New("schemaVersion, resourceUID, attempt and toolVersion are required")
	}
	return nil
}
func validateSource(s Source) error {
	if s.Type != "HuggingFace" && s.Type != "ModelScope" {
		return errors.New("unsupported source type")
	}
	if s.Repository == "" {
		return errors.New("repository is required")
	}
	if len(s.Commit) != 40 {
		return errors.New("full immutable 40-character commit required")
	}
	for _, c := range s.Commit {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return errors.New("commit must be lowercase hexadecimal")
		}
	}
	return nil
}

type preparation struct {
	Identity
	Source Source `json:"source"`
}

func readAt(root *os.Root, name string, v any) error {
	st, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("%s: metadata must be a regular file", name)
	}
	if st.Size() > maxMetadata {
		return errors.New("metadata exceeds size limit")
	}
	b, err := root.ReadFile(name)
	if err != nil {
		return err
	}
	if err := uniqueJSON(b); err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// atomicJSON never follows an existing temporary symlink and fsyncs before rename.
func atomicJSON(root *os.Root, name string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	// Random exclusive names allow recovery even after an interrupted writer left
	// a temporary file with the same container PID.
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	tmp := name + ".tmp-" + hex.EncodeToString(nonce[:])
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := root.Rename(tmp, name); err != nil {
		return err
	}
	return syncDir(root, filepath.Dir(name))
}
func syncDir(root *os.Root, name string) error {
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
func exists(root *os.Root, p string) (bool, error) {
	_, err := root.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// Publish scans staging, atomically renames it to artifact, then commits complete.json
// last. Interrupted publication is recoverable; conflicting identity/content is not
// overwritten. WorkDir must be private, on one filesystem, and have one writer.
func Publish(ctx context.Context, req PublishRequest) (PublishResult, error) {
	var zero PublishResult
	if err := validateIdentity(req.Identity); err != nil {
		return zero, err
	}
	if err := validateSource(req.Source); err != nil {
		return zero, err
	}
	model, err := SafePath(req.ModelPath)
	if err != nil {
		return zero, err
	}
	root, err := openRoot(req.WorkDir)
	if err != nil {
		return zero, err
	}
	defer root.Close()
	var owner preparation
	if err := readAt(root, "preparation.json", &owner); err != nil {
		return zero, fmt.Errorf("preparation identity: %w", err)
	}
	if owner.ResourceUID != req.ResourceUID || owner.Source != req.Source {
		return zero, errors.New("preparation source or resource identity mismatch")
	}
	if err := root.MkdirAll("metadata", 0700); err != nil {
		return zero, err
	}
	// Strictly reject symlink metadata paths before any writes.
	metadata, err := openRoot(filepath.Join(req.WorkDir, "metadata"))
	if err != nil {
		return zero, err
	}
	defer metadata.Close()
	hasComplete, err := exists(metadata, "complete.json")
	if err != nil {
		return zero, err
	}
	if hasComplete {
		var complete PublishResult
		if err := readAt(metadata, "complete.json", &complete); err != nil {
			return zero, err
		}
		if complete.SchemaVersion != req.SchemaVersion || complete.ResourceUID != req.ResourceUID || complete.Source != req.Source || complete.ModelPath != model {
			return zero, errors.New("published identity mismatch")
		}
		// Re-entry verifies bytes rather than trusting an unvalidated completion marker.
		scan, err := Scan(ctx, ScanRequest{Identity: req.Identity, Source: req.Source, Root: filepath.Join(req.WorkDir, "artifact"), ModelPath: model})
		if err != nil {
			return zero, err
		}
		if scan.ManifestSHA256 != complete.ManifestSHA256 || scan.FileCount != complete.FileCount || scan.TotalBytes != complete.TotalBytes {
			return zero, errors.New("published content changed")
		}
		var savedManifest Manifest
		var savedScan ScanResult
		if err := readAt(metadata, "manifest.json", &savedManifest); err != nil {
			return zero, err
		}
		if err := readAt(metadata, "scan.json", &savedScan); err != nil {
			return zero, err
		}
		if !reflect.DeepEqual(savedManifest, scan.Manifest) || savedScan.Identity != complete.Identity || savedScan.Source != req.Source || savedScan.ManifestSHA256 != scan.ManifestSHA256 || !reflect.DeepEqual(savedScan.Manifest, scan.Manifest) {
			return zero, errors.New("published metadata mismatch")
		}
		// The frozen marker remains unchanged. A fresh attempt may safely attest
		// the same immutable content when a previous result delivery was lost.
		complete.Identity = req.Identity
		complete.Scan = scanSummary(scan)
		return complete, nil
	}
	hasArtifact, err := exists(root, "artifact")
	if err != nil {
		return zero, err
	}
	content := "staging"
	if hasArtifact {
		content = "artifact"
	}
	scan, err := Scan(ctx, ScanRequest{Identity: req.Identity, Source: req.Source, Root: filepath.Join(req.WorkDir, content), ModelPath: model})
	if err != nil {
		return zero, err
	}
	pending := PublishResult{Identity: req.Identity, Source: req.Source, ArtifactPath: filepath.Join(req.WorkDir, "artifact"), ManifestPath: filepath.Join(req.WorkDir, "metadata", "manifest.json"), ScanPath: filepath.Join(req.WorkDir, "metadata", "scan.json"), ModelPath: model, ManifestSHA256: scan.ManifestSHA256, FileCount: scan.FileCount, TotalBytes: scan.TotalBytes}
	if hasArtifact {
		var intent PublishResult
		if err := readAt(metadata, "pending.json", &intent); err != nil {
			return zero, fmt.Errorf("uncommitted artifact lacks publication intent: %w", err)
		}
		if intent.ResourceUID != req.ResourceUID || intent.SchemaVersion != req.SchemaVersion {
			return zero, errors.New("publication intent identity mismatch")
		}
		intent.Identity = req.Identity // same content can finish under a retry attempt
		if !reflect.DeepEqual(intent, pending) {
			return zero, errors.New("publication intent mismatch")
		}
	} else {
		if err := atomicJSON(metadata, "pending.json", pending); err != nil {
			return zero, err
		}
		if err := root.Rename("staging", "artifact"); err != nil {
			return zero, err
		}
		if err := syncDir(root, "."); err != nil {
			return zero, err
		}
	}
	if err := atomicJSON(metadata, "manifest.json", scan.Manifest); err != nil {
		return zero, err
	}
	if err := atomicJSON(metadata, "scan.json", scan); err != nil {
		return zero, err
	}
	pending.Scan = scanSummary(scan)
	if err := atomicJSON(metadata, "complete.json", pending); err != nil {
		return zero, err
	}
	return pending, nil
}
