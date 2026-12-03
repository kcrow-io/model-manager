package mtest

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Normalize preserves punctuation and Unicode code points, lowercases with Go's
// Unicode mapping, and collapses Unicode whitespace. No locale/NFKC heuristics.
func Normalize(s string) string {
	return strings.Join(strings.Fields(strings.Map(unicode.ToLower, s)), " ")
}

// TextScores uses whitespace-delimited evaluation tokens (not model tokens).
// Each metric independently selects its best reference; two empty answers score 1.
func TextScores(prediction string, references []string) (em, f1 float64) {
	p := Normalize(prediction)
	for _, r := range references {
		r = Normalize(r)
		if p == r {
			em = 1
		}
		a, b := strings.Fields(p), strings.Fields(r)
		score := 0.0
		if len(a) == 0 && len(b) == 0 {
			score = 1
		} else if len(a) > 0 && len(b) > 0 {
			counts := map[string]int{}
			for _, t := range b {
				counts[t]++
			}
			common := 0
			for _, t := range a {
				if counts[t] > 0 {
					common++
					counts[t]--
				}
			}
			score = 2 * float64(common) / float64(len(a)+len(b))
		}
		if score > f1 {
			f1 = score
		}
	}
	return
}
func distance[T comparable](a, b []T) int {
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i, x := range a {
		prev := row[0]
		row[0] = i + 1
		for j, y := range b {
			old := row[j+1]
			cost := 1
			if x == y {
				cost = 0
			}
			row[j+1] = min(row[j+1]+1, row[j]+1, prev+cost)
			prev = old
		}
	}
	return row[len(b)]
}

// ASRErrors counts code points excluding whitespace for CER and whitespace
// tokens for WER. Punctuation is preserved. Empty references retain insertion
// edits in the corpus numerator and contribute zero denominator; a wholly empty
// reference corpus has missing CER/WER, never a fabricated zero or infinity.
func ASRErrors(prediction, reference string) (characterEdits, characters, wordEdits, words int) {
	p, r := Normalize(prediction), Normalize(reference)
	a, b := []rune(strings.Join(strings.Fields(p), "")), []rune(strings.Join(strings.Fields(r), ""))
	return distance(a, b), len(b), distance(strings.Fields(p), strings.Fields(r)), len(strings.Fields(r))
}

type Sample struct {
	SchemaVersion string   `json:"schemaVersion"`
	Task          string   `json:"task,omitempty"`
	Input         string   `json:"input,omitempty"`
	AudioPath     string   `json:"audioPath,omitempty"`
	Reference     *string  `json:"reference,omitempty"`
	References    []string `json:"references,omitempty"`
}

func (s Sample) refs() []string {
	if s.Reference != nil {
		return append([]string{*s.Reference}, s.References...)
	}
	return s.References
}

const maxDatasetBytes = 32 << 20
const maxAudioBytes = 16 << 20
const maxSamples = 10000

func hasParentComponent(path string) bool {
	for _, p := range strings.Split(filepath.ToSlash(path), "/") {
		if p == ".." {
			return true
		}
	}
	return false
}

// ReadDatasetFile reads one bounded regular file within the dataset mount.
func ReadDatasetFile(root, relative string, limit int64) ([]byte, error) {
	if relative == "" || filepath.IsAbs(relative) || strings.Contains(relative, "\\") || !filepath.IsLocal(relative) || hasParentComponent(relative) {
		return nil, errors.New("unsafe dataset path")
	}
	if root == BuiltinDatasetRoot {
		b, err := readBuiltinDataset(relative)
		if err != nil {
			return nil, err
		}
		if int64(len(b)) > limit {
			return nil, errors.New("dataset file exceeds byte limit")
		}
		return b, nil
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	parts := strings.Split(filepath.Clean(relative), string(filepath.Separator))
	path := ""
	for _, part := range parts {
		path = filepath.Join(path, part)
		info, e := r.Lstat(path)
		if e != nil {
			return nil, e
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("dataset symlinks forbidden")
		}
		if path == filepath.Clean(relative) && !info.Mode().IsRegular() {
			return nil, errors.New("dataset must be a regular file")
		}
	}
	f, err := r.Open(relative)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("dataset must be a regular file")
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, errors.New("dataset file exceeds byte limit")
	}
	return b, nil
}
func datasetFile(path string, b []byte) DatasetFile {
	h := sha256.Sum256(b)
	return DatasetFile{Path: filepath.ToSlash(filepath.Clean(path)), SHA256: hex.EncodeToString(h[:]), Bytes: int64(len(b))}
}

// LoadDataset reads but never modifies a bounded JSONL dataset and referenced
// audio. The digest describes observed bytes, not a storage-atomic snapshot.
func LoadDataset(root, path string) ([]Sample, DatasetManifest, error) {
	b, err := ReadDatasetFile(root, path, maxDatasetBytes)
	if err != nil {
		return nil, DatasetManifest{}, err
	}
	manifest := DatasetManifest{Files: []DatasetFile{datasetFile(path, b)}, Policy: "observed bytes, not an atomic storage snapshot"}
	samples := []Sample{}
	seen := map[string]bool{filepath.Clean(path): true}
	total := int64(len(b))
	scanner := bufio.NewScanner(strings.NewReader(string(b)))
	scanner.Buffer(make([]byte, 4096), 1<<20)
	line := 0
	for scanner.Scan() {
		line++
		if strings.TrimSpace(scanner.Text()) == "" {
			return nil, manifest, fmt.Errorf("dataset line %d is empty", line)
		}
		if !utf8.ValidString(scanner.Text()) {
			return nil, manifest, fmt.Errorf("dataset line %d: invalid UTF-8", line)
		}
		var s Sample
		d := json.NewDecoder(strings.NewReader(scanner.Text()))
		d.DisallowUnknownFields()
		if err = d.Decode(&s); err != nil {
			return nil, manifest, fmt.Errorf("dataset line %d: invalid JSON", line)
		}
		if d.Decode(new(any)) != io.EOF {
			return nil, manifest, fmt.Errorf("dataset line %d: trailing JSON", line)
		}
		if len(s.refs()) > 16 || utf8.RuneCountInString(s.Input) > 4096 {
			return nil, manifest, fmt.Errorf("dataset line %d: evaluation length limit", line)
		}
		for _, ref := range s.refs() {
			if utf8.RuneCountInString(ref) > 4096 {
				return nil, manifest, fmt.Errorf("dataset line %d: reference length limit", line)
			}
		}
		if s.SchemaVersion != SchemaVersion || len(s.refs()) == 0 || (s.AudioPath != "" && s.Input != "") {
			return nil, manifest, fmt.Errorf("dataset line %d: invalid schema, references or input", line)
		}
		if s.AudioPath != "" {
			if filepath.IsAbs(s.AudioPath) || !filepath.IsLocal(s.AudioPath) || hasParentComponent(s.AudioPath) || strings.Contains(s.AudioPath, "\\") {
				return nil, manifest, fmt.Errorf("dataset line %d: unsafe audio path", line)
			}
			key := filepath.Clean(s.AudioPath)
			if !seen[key] {
				audio, e := ReadDatasetFile(root, s.AudioPath, maxAudioBytes)
				if e != nil {
					return nil, manifest, fmt.Errorf("dataset line %d: unsafe or unreadable audio", line)
				}
				total += int64(len(audio))
				if total > 64<<20 {
					return nil, manifest, errors.New("dataset aggregate byte limit exceeded")
				}
				manifest.Files = append(manifest.Files, datasetFile(s.AudioPath, audio))
				seen[key] = true
			}
		}
		samples = append(samples, s)
		if len(samples) > maxSamples {
			return nil, manifest, errors.New("dataset sample limit exceeded")
		}
	}
	if err = scanner.Err(); err != nil {
		return nil, manifest, errors.New("dataset line exceeds limit or read failed")
	}
	if len(samples) == 0 {
		return nil, manifest, errors.New("empty dataset")
	}
	sort.Slice(manifest.Files, func(i, j int) bool { return manifest.Files[i].Path < manifest.Files[j].Path })
	hash := sha256.New()
	for _, f := range manifest.Files {
		fmt.Fprintf(hash, "%s\x00%d\x00%s\n", f.Path, f.Bytes, f.SHA256)
	}
	manifest.SHA256 = hex.EncodeToString(hash.Sum(nil))
	manifest.Samples = len(samples)
	return samples, manifest, nil
}
