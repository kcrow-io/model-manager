package artifact

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

func identity() Identity {
	return Identity{SchemaVersion: SchemaVersion, ResourceUID: "uid-1", Attempt: "attempt-1", ToolVersion: "sha256:tool"}
}
func source() Source {
	return Source{Type: "HuggingFace", Repository: "org/model", Commit: strings.Repeat("a", 40)}
}
func put(t *testing.T, root, name, data string) {
	t.Helper()
	p := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}
func scan(t *testing.T, root string) (ScanResult, error) {
	t.Helper()
	return Scan(context.Background(), ScanRequest{Identity: identity(), Source: source(), Root: root, ModelPath: "."})
}
func safeTensor(header string, data []byte) []byte {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint64(b, uint64(len(header)))
	return append(append(b, []byte(header)...), data...)
}

func TestSafePath(t *testing.T) {
	for _, p := range []string{"", ".", "model", "a/b", "模型/config.json"} {
		if _, err := SafePath(p); err != nil {
			t.Errorf("%q: %v", p, err)
		}
	}
	for _, p := range []string{"/etc/passwd", "../x", "a/../x", "a/./b", "a//b", "a/", "C:/x", `a\b`, "x\x00y", "x\ny", string([]byte{0xff})} {
		if _, err := SafePath(p); err == nil {
			t.Errorf("accepted %q", p)
		}
	}
}
func TestManifestCompleteStable(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "z.bin", "opaque pickle bytes")
	put(t, dir, "config.json", `{"architectures":["FutureModel"],"hidden_size":42}`)
	put(t, dir, "nested/file.txt", "data")
	a, err := scan(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	if a.FileCount != 3 || a.TotalBytes != int64(len("opaque pickle bytes")+len(`{"architectures":["FutureModel"],"hidden_size":42}`)+4) {
		t.Fatalf("incomplete: %+v", a)
	}
	encoded, _ := json.Marshal(a.Manifest)
	sum := sha256.Sum256(encoded)
	if a.ManifestSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatal("wrong manifest hash")
	}
	if a.Manifest.Files[0].Path != "config.json" || a.Manifest.Files[2].Path != "z.bin" {
		t.Fatal("not sorted")
	}
	if err := os.Chmod(filepath.Join(dir, "z.bin"), 0400); err != nil {
		t.Fatal(err)
	}
	b, err := scan(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	if a.ManifestSHA256 != b.ManifestSHA256 {
		t.Fatal("mode changed hash")
	}
	if a.Facts["architecture"].Status != "Known" || len(a.Facts["architecture"].Evidence) != 1 || a.Facts["candidateTasks"].Status != "Unknown" || a.Facts["candidateTasks"].Reason == "" {
		t.Fatal("facts need evidence or Unknown")
	}
	for _, key := range []string{"inputModalities", "outputModalities", "embeddingDimensions"} {
		if f := a.Facts[key]; f.Status != "Unknown" || f.Reason == "" {
			t.Errorf("%s must explicitly report Unknown: %+v", key, f)
		}
	}
	if f := a.Facts["embeddingDimensions"]; len(f.Evidence) != 1 || f.Evidence[0].Pointer != "/hidden_size" || a.Facts["dimensions"].Status != "Known" {
		t.Fatal("hidden size must remain distinct from embedding dimensions")
	}
	if err := os.Chmod(filepath.Join(dir, "z.bin"), 0600); err != nil {
		t.Fatal(err)
	}
	put(t, dir, "z.bin", "changed")
	c, err := scan(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	if c.ManifestSHA256 == a.ManifestSHA256 {
		t.Fatal("content change not hashed")
	}
}
func TestUnsafeEntries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		create func(string) error
	}{
		{"outside-link", func(d string) error { return os.Symlink("/etc/passwd", filepath.Join(d, "link")) }},
		{"inside-link", func(d string) error { return os.Symlink("config.json", filepath.Join(d, "link")) }},
		{"directory-link", func(d string) error { return os.Symlink(".", filepath.Join(d, "link")) }},
		{"fifo", func(d string) error { return syscall.Mkfifo(filepath.Join(d, "fifo"), 0600) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := t.TempDir()
			put(t, d, "config.json", `{}`)
			if err := tc.create(d); err != nil {
				t.Fatal(err)
			}
			if _, err := scan(t, d); err == nil {
				t.Fatal("unsafe entry accepted")
			}
		})
	}
	t.Run("root-link", func(t *testing.T) {
		d := t.TempDir()
		put(t, d, "real/config.json", `{}`)
		if err := os.Symlink(filepath.Join(d, "real"), filepath.Join(d, "alias")); err != nil {
			t.Fatal(err)
		}
		if _, err := scan(t, filepath.Join(d, "alias")); err == nil {
			t.Fatal("root link accepted")
		}
	})
}
func TestLFSAndIndex(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		valid bool
	}{
		{"lfs", map[string]string{"weights.bin": "version https://git-lfs.github.com/spec/v1\noid sha256:abc\nsize 42\n"}, false},
		{"missing", map[string]string{"model.index.json": `{"weight_map":{"layer":"missing.bin"}}`}, false},
		{"traversal", map[string]string{"model.index.json": `{"weight_map":{"layer":"../outside.bin"}}`}, false},
		{"empty", map[string]string{"model.index.json": `{"weight_map":{}}`}, false},
		{"duplicate", map[string]string{"model.index.json": `{"weight_map":{"x":"a.bin","x":"b.bin"}}`, "a.bin": "a", "b.bin": "b"}, false},
		{"nested-valid", map[string]string{"nested/model.index.json": `{"weight_map":{"layer":"part.bin"}}`, "nested/part.bin": "abc"}, true},
		{"non-weight-index", map[string]string{"search.index.json": `{"documents":["readme.md"]}`}, true},
		{"safetensors-index-missing-map", map[string]string{"model.safetensors.index.json": `{}`}, false},
		{"pytorch-index-missing-map", map[string]string{"pytorch_model.bin.index.json": `{}`}, false},
		{"custom-index-null-map", map[string]string{"custom.index.json": `{"weight_map":null}`}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := t.TempDir()
			for p, v := range tc.files {
				put(t, d, p, v)
			}
			_, err := scan(t, d)
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v: %v", tc.valid, err)
			}
		})
	}
}
func TestSafetensors(t *testing.T) {
	for _, tc := range []struct {
		name, header string
		data         []byte
		valid        bool
	}{
		{"valid", `{"weight":{"dtype":"F32","shape":[1],"data_offsets":[0,4]},"__metadata__":{"format":"pt"}}`, make([]byte, 4), true},
		{"empty-tensor", `{"weight":{"dtype":"F32","shape":[0],"data_offsets":[0,0]}}`, nil, true},
		{"out-of-bounds", `{"weight":{"dtype":"F32","shape":[1],"data_offsets":[0,8]}}`, make([]byte, 4), false},
		{"wrong-size", `{"weight":{"dtype":"F32","shape":[2],"data_offsets":[0,4]}}`, make([]byte, 4), false},
		{"overlap", `{"a":{"dtype":"F32","shape":[1],"data_offsets":[0,4]},"b":{"dtype":"F32","shape":[1],"data_offsets":[0,4]}}`, make([]byte, 4), false},
		{"bad-metadata", `{"__metadata__":{"code":42}}`, nil, false},
		{"duplicate", `{"a":{},"a":{}}`, nil, false},
		{"trailing", `{}`, []byte{1}, false},
		{"negative", `{"weight":{"dtype":"F32","shape":[-1],"data_offsets":[0,0]}}`, nil, false},
		{"overflow", `{"weight":{"dtype":"F32","shape":[18446744073709551615,2],"data_offsets":[0,0]}}`, nil, false},
		{"null", `null`, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := t.TempDir()
			if err := os.WriteFile(filepath.Join(d, "model.safetensors"), safeTensor(tc.header, tc.data), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := scan(t, d)
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v: %v", tc.valid, err)
			}
		})
	}
	t.Run("huge-header", func(t *testing.T) {
		d := t.TempDir()
		b := make([]byte, 8)
		binary.LittleEndian.PutUint64(b, ^uint64(0))
		if err := os.WriteFile(filepath.Join(d, "bad.safetensors"), b, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := scan(t, d); err == nil {
			t.Fatal("huge header accepted")
		}
	})
}

func prepare(t *testing.T) PublishRequest {
	t.Helper()
	d := t.TempDir()
	put(t, d, "staging/config.json", `{"architectures":["UnknownFuture"]}`)
	b, _ := json.Marshal(preparation{Identity: identity(), Source: source()})
	put(t, d, "preparation.json", string(b))
	return PublishRequest{Identity: identity(), Source: source(), WorkDir: d, ModelPath: "."}
}
func TestPublishIdempotent(t *testing.T) {
	req := prepare(t)
	a, err := Publish(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(req.WorkDir, "staging")); !os.IsNotExist(err) {
		t.Fatal("staging not renamed")
	}
	b, err := Publish(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a, b) {
		t.Fatal("not idempotent")
	}
	if _, err := os.Stat(filepath.Join(req.WorkDir, "metadata/complete.json")); err != nil {
		t.Fatal(err)
	}
	changed := req
	changed.Source.Commit = strings.Repeat("b", 40)
	if _, err := Publish(context.Background(), changed); err == nil {
		t.Fatal("different commit accepted")
	}
	changed = req
	changed.Attempt = "stale"
	if recovered, err := Publish(context.Background(), changed); err != nil || recovered.Attempt != changed.Attempt || recovered.ManifestSHA256 != a.ManifestSHA256 {
		t.Fatalf("retry result recovery failed: %+v %v", recovered, err)
	}
	put(t, req.WorkDir, "artifact/config.json", `{}`)
	if _, err := Publish(context.Background(), req); err == nil {
		t.Fatal("modified publication accepted")
	}
}
func TestPublishInterrupted(t *testing.T) {
	req := prepare(t)
	expected, err := Publish(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a crash after artifact rename and before metadata/complete writes.
	for _, name := range []string{"complete.json", "manifest.json", "scan.json"} {
		p := filepath.Join(req.WorkDir, "metadata", name)
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	actual, err := Publish(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(expected, actual) {
		t.Fatal("recovery changed result")
	}
}
func TestPublishRejectsUnsafeMetadata(t *testing.T) {
	req := prepare(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(req.WorkDir, "metadata")); err != nil {
		t.Fatal(err)
	}
	if _, err := Publish(context.Background(), req); err == nil {
		t.Fatal("metadata link accepted")
	}
	if _, err := os.Stat(filepath.Join(outside, "pending.json")); !os.IsNotExist(err) {
		t.Fatal("wrote outside work directory")
	}
}
func TestDownloadValidationAndOwnership(t *testing.T) {
	req := DownloadRequest{Identity: identity(), Source: source(), WorkDir: t.TempDir()}
	bad := req
	bad.Source.Commit = "main"
	if _, err := Download(context.Background(), bad); err == nil {
		t.Fatal("mutable commit accepted")
	}
	put(t, req.WorkDir, "preparation.json", `{"source":{"type":"HuggingFace","repository":"other","commit":"`+strings.Repeat("a", 40)+`"},"resourceUID":"other"}`)
	if _, err := Download(context.Background(), req); err == nil {
		t.Fatal("different preparation adopted")
	}
}
func TestDownloadPublishedRecovery(t *testing.T) {
	req := prepare(t)
	a, err := Publish(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	next := req.Identity
	next.Attempt = "retry-2"
	out, err := Download(context.Background(), DownloadRequest{Identity: next, Source: req.Source, WorkDir: req.WorkDir})
	if err != nil {
		t.Fatal(err)
	}
	if out.StagingPath != a.ArtifactPath || out.Attempt != next.Attempt {
		t.Fatalf("bad recovery: %+v", out)
	}
	changed := req.Source
	changed.Commit = strings.Repeat("b", 40)
	if _, err := Download(context.Background(), DownloadRequest{Identity: next, Source: changed, WorkDir: req.WorkDir}); err == nil {
		t.Fatal("adopted different commit")
	}
}

func TestSummaryBounded(t *testing.T) {
	s := ScanResult{Manifest: Manifest{Files: []File{{Path: "a"}}}, Facts: map[string]Fact{"architecture": {Status: "Known", Value: strings.Repeat("x", 10000)}}}
	result := scanSummary(s)
	if len(result.Manifest.Files) != 0 || result.Facts["architecture"].Status != "Unknown" {
		t.Fatal("unbounded summary")
	}
	if len(s.Manifest.Files) != 1 || s.Facts["architecture"].Status != "Known" {
		t.Fatal("summary mutated full report")
	}
}

func TestMalformedFactsUnknown(t *testing.T) {
	d := t.TempDir()
	put(t, d, "config.json", `{"architectures":42,"hidden_size":-1,"quantization_config":[]}`)
	out, err := scan(t, d)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"architecture", "dimensions", "quantization"} {
		if out.Facts[key].Status != "Unknown" {
			t.Fatalf("invalid metadata became fact: %s", key)
		}
	}
}

func TestCancelledScan(t *testing.T) {
	d := t.TempDir()
	put(t, d, "weights.bin", "abc")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Scan(ctx, ScanRequest{Root: d}); err != context.Canceled {
		t.Fatalf("got %v", err)
	}
}
