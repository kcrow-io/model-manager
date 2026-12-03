package artifact

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

// SafePath accepts only portable relative paths. An empty model path means '.'.
func SafePath(p string) (string, error) {
	if p == "" || p == "." {
		return ".", nil
	}
	if !utf8.ValidString(p) || strings.ContainsAny(p, "\\:\x00\r\n") || strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("unsafe relative path %q", p)
	}
	for _, c := range strings.Split(p, "/") {
		if c == "" || c == "." || c == ".." {
			return "", fmt.Errorf("unsafe relative path %q", p)
		}
	}
	return p, nil
}

// openRoot rejects even in-tree symbolic links, including ancestor components.
// os.Root additionally constrains accesses if a directory is concurrently renamed.
func openRoot(name string) (*os.Root, error) {
	absolute, err := filepath.Abs(name)
	if err != nil {
		return nil, err
	}
	for current := absolute; ; current = filepath.Dir(current) {
		st, e := os.Lstat(current)
		if e != nil {
			return nil, e
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("symlink directory: %s", current)
		}
		if current == filepath.Dir(current) {
			break
		}
	}
	return os.OpenRoot(absolute)
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func Scan(ctx context.Context, req ScanRequest) (ScanResult, error) {
	result := ScanResult{Identity: req.Identity, Source: req.Source, RulesVersion: RulesVersion, Manifest: Manifest{Version: ManifestVersion, Files: []File{}}, Facts: map[string]Fact{}, Checked: []string{"paths", "file-types", "complete-sha256", "lfs-pointers", "index-shards", "safetensors-metadata"}, Unchecked: []string{"engine-compatibility", "weight-values", "pickle-content", "remote-code"}}
	model, err := SafePath(req.ModelPath)
	if err != nil {
		return result, err
	}
	result.ModelPath = model
	root, err := openRoot(req.Root)
	if err != nil {
		return result, err
	}
	defer root.Close()
	st, err := root.Lstat(model)
	if err != nil {
		return result, err
	}
	if !st.IsDir() {
		return result, errors.New("modelPath must be a directory")
	}
	files := map[string]bool{}
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := SafePath(p); err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s: only regular files and directories allowed", p)
		}
		f, err := root.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		before, err := f.Stat()
		if err != nil {
			return err
		}
		if !before.Mode().IsRegular() {
			return fmt.Errorf("%s: file type changed", p)
		}
		prefix := make([]byte, 256)
		n, err := io.ReadFull(f, prefix)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return err
		}
		if strings.HasPrefix(string(prefix[:n]), "version https://git-lfs.github.com/spec/v1") {
			return fmt.Errorf("%s: unresolved LFS pointer", p)
		}
		if _, err = f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		h := sha256.New()
		count, err := io.Copy(h, contextReader{ctx, f})
		if err != nil {
			return err
		}
		after, err := f.Stat()
		if err != nil {
			return err
		}
		if count != before.Size() || count != after.Size() || !before.ModTime().Equal(after.ModTime()) {
			return fmt.Errorf("%s: file changed during scan", p)
		}
		result.Manifest.Files = append(result.Manifest.Files, File{Path: p, Size: count, SHA256: hex.EncodeToString(h.Sum(nil))})
		result.TotalBytes += count
		files[p] = true
		return nil
	})
	if err != nil {
		return result, err
	}
	if len(files) == 0 {
		return result, errors.New("empty repository")
	}
	sort.Slice(result.Manifest.Files, func(i, j int) bool { return result.Manifest.Files[i].Path < result.Manifest.Files[j].Path })
	formats := map[string]bool{}
	for _, f := range result.Manifest.Files {
		if strings.HasSuffix(f.Path, ".index.json") {
			if err := checkIndex(root, f.Path, files); err != nil {
				return result, err
			}
		}
		if strings.HasSuffix(f.Path, ".safetensors") {
			if err := checkSafetensors(root, f.Path); err != nil {
				return result, err
			}
		}
		if model != "." && !strings.HasPrefix(f.Path, model+"/") {
			continue
		}
		switch path.Ext(f.Path) {
		case ".safetensors":
			formats["safetensors"] = true
		case ".bin", ".pt", ".pth", ".pkl", ".pickle":
			formats["pickle-or-opaque"] = true
		case ".gguf":
			formats["gguf"] = true
		}
	}
	for _, key := range []string{"architecture", "weightFormat", "quantization", "candidateTasks", "inputModalities", "outputModalities", "tokenizer", "chatTemplate", "dimensions", "embeddingDimensions"} {
		result.Facts[key] = Fact{Status: "Unknown", Reason: "no conclusive static metadata"}
	}
	if len(formats) > 0 {
		values := []string{}
		for f := range formats {
			values = append(values, f)
		}
		sort.Strings(values)
		result.Facts["weightFormat"] = Fact{Status: "Known", Value: values, Evidence: []Evidence{{Path: model, Pointer: "file extensions; not deserialization validation"}}}
	}
	if formats["pickle-or-opaque"] {
		result.Warnings = append(result.Warnings, "pickle/opaque weights were hashed but never deserialized")
	}
	configPath := path.Join(model, "config.json")
	if files[configPath] {
		var cfg map[string]json.RawMessage
		if err := readJSON(root, configPath, &cfg); err != nil {
			return result, err
		}
		if cfg == nil {
			return result, fmt.Errorf("%s: expected JSON object", configPath)
		}
		if _, ok := cfg["hidden_size"]; ok {
			result.Facts["embeddingDimensions"] = Fact{Status: "Unknown", Reason: "hidden_size is not evidence of the final embedding dimensions", Evidence: []Evidence{{Path: configPath, Pointer: "/hidden_size"}}}
		}
		for key, field := range map[string]string{"architecture": "architectures", "quantization": "quantization_config", "dimensions": "hidden_size"} {
			if raw, ok := cfg[field]; ok && string(raw) != "null" {
				var v any
				if err := json.Unmarshal(raw, &v); err != nil {
					return result, err
				}
				valid := false
				switch key {
				case "architecture":
					values, ok := v.([]any)
					valid = ok && len(values) > 0
					for _, value := range values {
						s, ok := value.(string)
						valid = valid && ok && s != ""
					}
				case "quantization":
					values, ok := v.(map[string]any)
					valid = ok && len(values) > 0
				case "dimensions":
					var dimension uint64
					valid = json.Unmarshal(raw, &dimension) == nil && dimension > 0
				}
				if valid {
					result.Facts[key] = Fact{Status: "Known", Value: v, Evidence: []Evidence{{Path: configPath, Pointer: "/" + field}}}
				} else {
					result.Facts[key] = Fact{Status: "Unknown", Reason: "metadata field has an unrecognized type or empty value", Evidence: []Evidence{{Path: configPath, Pointer: "/" + field}}}
				}
			}
		}
	}
	for key, name := range map[string]string{"tokenizer": "tokenizer.json", "chatTemplate": "chat_template.jinja"} {
		p := path.Join(model, name)
		if files[p] {
			result.Facts[key] = Fact{Status: "Known", Value: "present; not executed", Evidence: []Evidence{{Path: p, Pointer: "file presence"}}}
		}
	}
	result.FileCount = len(result.Manifest.Files)
	encoded, err := json.Marshal(result.Manifest)
	if err != nil {
		return result, err
	}
	sum := sha256.Sum256(encoded)
	result.ManifestSHA256 = hex.EncodeToString(sum[:])
	return result, nil
}

const maxMetadata = 16 << 20

func readJSON(root *os.Root, p string, out any) error {
	f, err := root.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxMetadata+1))
	if err != nil {
		return err
	}
	if len(b) > maxMetadata {
		return fmt.Errorf("%s: metadata exceeds limit", p)
	}
	if err := uniqueJSON(b); err != nil {
		return fmt.Errorf("%s: %w", p, err)
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("%s: %w", p, err)
	}
	return nil
}

// Reject ambiguous duplicate object keys in security-sensitive metadata.
func uniqueJSON(b []byte) error {
	d := json.NewDecoder(strings.NewReader(string(b)))
	d.UseNumber()
	var value func(int) error
	value = func(depth int) error {
		if depth > 100 {
			return errors.New("JSON nesting too deep")
		}
		t, err := d.Token()
		if err != nil {
			return err
		}
		delim, ok := t.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			seen := map[string]bool{}
			for d.More() {
				k, err := d.Token()
				if err != nil {
					return err
				}
				s, ok := k.(string)
				if !ok || seen[s] {
					return errors.New("duplicate or invalid JSON key")
				}
				seen[s] = true
				if err := value(depth + 1); err != nil {
					return err
				}
			}
		case '[':
			for d.More() {
				if err := value(depth + 1); err != nil {
					return err
				}
			}
		default:
			return errors.New("unexpected JSON delimiter")
		}
		_, err = d.Token()
		return err
	}
	if err := value(0); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("trailing JSON content")
	}
	return nil
}
func checkIndex(root *os.Root, p string, files map[string]bool) error {
	// Repositories may contain unrelated JSON indexes. Only explicit weight
	// indexes and objects declaring weight_map carry the shard contract.
	var fields map[string]json.RawMessage
	if err := readJSON(root, p, &fields); err != nil {
		return err
	}
	if _, ok := fields["weight_map"]; !ok && !strings.HasSuffix(p, ".safetensors.index.json") && !strings.HasSuffix(p, ".bin.index.json") {
		return nil
	}
	var weightMap map[string]string
	if raw, ok := fields["weight_map"]; ok {
		if err := json.Unmarshal(raw, &weightMap); err != nil {
			return fmt.Errorf("%s: invalid weight_map: %w", p, err)
		}
	}
	if len(weightMap) == 0 {
		return fmt.Errorf("%s: missing or empty weight_map", p)
	}
	for _, shard := range weightMap {
		safe, err := SafePath(shard)
		if err != nil || safe == "." {
			return fmt.Errorf("%s: unsafe shard reference %q", p, shard)
		}
		target := path.Join(path.Dir(p), safe)
		if !files[target] {
			return fmt.Errorf("%s: missing shard %s", p, target)
		}
	}
	return nil
}
func checkSafetensors(root *os.Root, p string) error {
	fail := func(s string) error { return fmt.Errorf("%s: invalid safetensors: %s", p, s) }
	f, err := root.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	var size uint64
	if err := binary.Read(f, binary.LittleEndian, &size); err != nil {
		return fail("missing header length")
	}
	if size == 0 || size > maxMetadata || st.Size() < 8 || size > uint64(st.Size()-8) {
		return fail("header length out of bounds")
	}
	b := make([]byte, int(size))
	if _, err := io.ReadFull(f, b); err != nil {
		return err
	}
	if len(b) == 0 || b[0] != '{' {
		return fail("header must begin with object")
	}
	if err := uniqueJSON(b); err != nil {
		return fail(err.Error())
	}
	var header map[string]json.RawMessage
	if err := json.Unmarshal(b, &header); err != nil {
		return fail(err.Error())
	}
	if header == nil {
		return fail("header is not an object")
	}
	type interval struct{ start, end uint64 }
	ranges := []interval{}
	dataSize := uint64(st.Size()-8) - size
	widths := map[string]uint64{"BOOL": 1, "U8": 1, "I8": 1, "F8_E4M3": 1, "F8_E5M2": 1, "I16": 2, "U16": 2, "F16": 2, "BF16": 2, "I32": 4, "U32": 4, "F32": 4, "I64": 8, "U64": 8, "F64": 8}
	for name, raw := range header {
		if name == "__metadata__" {
			var meta map[string]string
			if err := json.Unmarshal(raw, &meta); err != nil || meta == nil {
				return fail("metadata must map strings to strings")
			}
			continue
		}
		var tensor struct {
			DType   string   `json:"dtype"`
			Shape   []uint64 `json:"shape"`
			Offsets []uint64 `json:"data_offsets"`
		}
		if err := json.Unmarshal(raw, &tensor); err != nil {
			return fail(err.Error())
		}
		if tensor.Shape == nil || len(tensor.Offsets) != 2 {
			return fail("missing shape or offsets")
		}
		start, end := tensor.Offsets[0], tensor.Offsets[1]
		if start > end || end > dataSize {
			return fail("offsets out of bounds")
		}
		width, ok := widths[tensor.DType]
		if !ok {
			return fail("unknown dtype " + tensor.DType)
		}
		elements := uint64(1)
		for _, dim := range tensor.Shape {
			if dim != 0 && elements > ^uint64(0)/dim {
				return fail("shape overflows")
			}
			elements *= dim
		}
		if elements > ^uint64(0)/width || elements*width != end-start {
			return fail("shape/dtype byte size mismatch")
		}
		ranges = append(ranges, interval{start, end})
	}
	sort.Slice(ranges, func(i, j int) bool {
		if ranges[i].start == ranges[j].start {
			return ranges[i].end < ranges[j].end
		}
		return ranges[i].start < ranges[j].start
	})
	cursor := uint64(0)
	for _, r := range ranges {
		if r.start != cursor {
			return fail("overlapping or incomplete data offsets")
		}
		cursor = r.end
	}
	if cursor != dataSize {
		return fail("unindexed trailing data")
	}
	return nil
}
