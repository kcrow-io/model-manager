package artifact

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Endpoints are fixed in production; package tests use local TLS servers.
var sourceEndpoints = map[string]string{"HuggingFace": "https://huggingface.co", "ModelScope": "https://www.modelscope.cn"}

type sourceClient struct {
	source              Source
	base, authorization string
	http                *http.Client
}
type remoteFile struct {
	Path              string
	Size              int64
	Digest, Algorithm string
}

func remotePath(p string) error {
	safe, err := SafePath(p)
	if err != nil || safe == "." {
		return errors.New("unsafe remote path")
	}
	return nil
}
func newSourceClient(source Source, credentials string) (*sourceClient, error) {
	if err := remotePath(source.Repository); err != nil {
		return nil, err
	}
	c := &sourceClient{source: source, base: sourceEndpoints[source.Type]}
	if c.base == "" {
		return nil, errors.New("unsupported source type")
	}
	if credentials != "" {
		f, err := os.Open(credentials)
		if err != nil {
			return nil, errors.New("cannot read credentials file")
		}
		defer f.Close()
		b, err := io.ReadAll(io.LimitReader(f, 65537))
		if err != nil || len(b) > 65536 || uniqueJSON(b) != nil {
			return nil, errors.New("invalid credentials JSON")
		}
		var v struct {
			Token string `json:"token"`
		}
		if json.Unmarshal(b, &v) != nil || v.Token == "" || strings.ContainsAny(v.Token, "\r\n\x00") {
			return nil, errors.New("invalid credentials token")
		}
		c.authorization = "Bearer " + v.Token
	}
	transport := &http.Transport{Proxy: http.ProxyFromEnvironment, DialContext: (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext, TLSHandshakeTimeout: 15 * time.Second, ResponseHeaderTimeout: 60 * time.Second, IdleConnTimeout: 90 * time.Second, DisableCompression: true}
	c.http = &http.Client{Transport: transport, Timeout: 24 * time.Hour, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		// Signed CDN URLs must not leak through automatically generated Referer headers.
		req.Header.Del("Referer")
		if len(via) >= 10 || req.URL.Scheme != "https" || req.URL.User != nil || req.URL.Opaque != "" {
			return errors.New("unsafe redirect")
		}
		// Never forward credentials to another origin (including a subdomain).
		if !sameOrigin(req.URL, via[0].URL) {
			req.Header.Del("Authorization")
			req.Header.Del("Cookie")
			req.Header.Del("Proxy-Authorization")
		}
		return nil
	}}
	return c, nil
}
func sameOrigin(a, b *url.URL) bool { return a.Scheme == b.Scheme && strings.EqualFold(a.Host, b.Host) }
func (c *sourceClient) get(ctx context.Context, endpoint string, headers http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return nil, errors.New("invalid source request")
	}
	req.Header = headers.Clone()
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	base, _ := url.Parse(c.base)
	if sameOrigin(req.URL, base) {
		authorization := c.authorization
		if c.source.Type == "ModelScope" && strings.HasSuffix(req.URL.Path, ".git/info/refs") && authorization != "" {
			authorization = "Basic " + base64.StdEncoding.EncodeToString([]byte("oauth2:"+strings.TrimPrefix(authorization, "Bearer ")))
		}
		req.Header.Set("Authorization", authorization)
		if c.source.Type == "ModelScope" && !strings.HasSuffix(req.URL.Path, ".git/info/refs") && c.authorization != "" {
			req.AddCookie(&http.Cookie{Name: "m_session_id", Value: strings.TrimPrefix(c.authorization, "Bearer ")})
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("source request failed (details redacted)")
	}
	return resp, nil
}
func (c *sourceClient) read(ctx context.Context, endpoint string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	resp, err := c.get(ctx, endpoint, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("source metadata HTTP status %d", resp.StatusCode)
	}
	if resp.Header.Get("Link") != "" {
		return errors.New("paginated metadata is not a complete listing")
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadata+1))
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil || len(b) > maxMetadata {
		return errors.New("source metadata incomplete or oversized")
	}
	if uniqueJSON(b) != nil || json.Unmarshal(b, out) != nil {
		return errors.New("invalid source metadata")
	}
	return nil
}
func (c *sourceClient) hfInfo(ctx context.Context, revision string) (string, []remoteFile, error) {
	var info struct {
		SHA      string `json:"sha"`
		Siblings []struct {
			Path string `json:"rfilename"`
			Size *int64 `json:"size"`
			Blob string `json:"blobId"`
			LFS  *struct {
				SHA  string `json:"sha256"`
				Size *int64 `json:"size"`
			} `json:"lfs"`
		} `json:"siblings"`
	}
	endpoint := c.base + "/api/models/" + escapePath(c.source.Repository) + "/revision/" + url.PathEscape(revision) + "?blobs=true"
	if err := c.read(ctx, endpoint, &info); err != nil {
		return "", nil, err
	}
	if !validHex(info.SHA, 40) {
		return "", nil, errors.New("source did not return immutable commit")
	}
	files := make([]remoteFile, 0, len(info.Siblings))
	for _, s := range info.Siblings {
		if s.Size == nil {
			return "", nil, errors.New("missing remote file size")
		}
		f := remoteFile{Path: s.Path, Size: *s.Size, Digest: s.Blob, Algorithm: "git-sha1"}
		if s.LFS != nil {
			if s.LFS.Size == nil || *s.LFS.Size != f.Size {
				return "", nil, errors.New("inconsistent LFS metadata")
			}
			f.Digest = s.LFS.SHA
			f.Algorithm = "sha256"
		}
		if f.Digest != "" && !validHex(f.Digest, map[string]int{"sha256": 64, "git-sha1": 40}[f.Algorithm]) {
			return "", nil, errors.New("invalid remote digest")
		}
		files = append(files, f)
	}
	return strings.ToLower(info.SHA), files, nil
}
func validHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}
func (c *sourceClient) resolve(ctx context.Context, revision string) (string, error) {
	if c.source.Type == "HuggingFace" {
		commit, _, err := c.hfInfo(ctx, revision)
		return commit, err
	}
	if validHex(revision, 40) {
		return strings.ToLower(revision), nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	resp, err := c.get(ctx, c.base+"/"+escapePath(c.source.Repository)+".git/info/refs?service=git-upload-pack", http.Header{"Git-Protocol": []string{"version=0"}})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("source refs HTTP status %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadata+1))
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil || len(b) > maxMetadata {
		return "", errors.New("incomplete Git refs")
	}
	return parseRefs(b, revision)
}
func parseRefs(b []byte, revision string) (string, error) {
	refs := map[string]string{}
	for len(b) > 0 {
		if len(b) < 4 {
			return "", errors.New("truncated Git packet")
		}
		n, err := strconv.ParseUint(string(b[:4]), 16, 16)
		if err != nil {
			return "", errors.New("invalid Git packet")
		}
		b = b[4:]
		if n == 0 {
			continue
		}
		if n < 4 || int(n)-4 > len(b) {
			return "", errors.New("invalid Git packet length")
		}
		line := strings.TrimSpace(strings.SplitN(string(b[:int(n)-4]), "\x00", 2)[0])
		b = b[int(n)-4:]
		fields := strings.SplitN(line, " ", 2)
		if len(fields) == 2 && validHex(fields[0], 40) {
			if _, ok := refs[fields[1]]; ok {
				return "", errors.New("duplicate Git ref")
			}
			refs[fields[1]] = strings.ToLower(fields[0])
		}
	}
	candidates := []string{revision}
	if revision != "HEAD" && !strings.HasPrefix(revision, "refs/") {
		candidates = []string{"refs/heads/" + revision, "refs/tags/" + revision}
	}
	matches := map[string]bool{}
	for _, name := range candidates {
		if commit, ok := refs[name]; ok {
			if peeled, ok := refs[name+"^{}"]; ok {
				commit = peeled
			}
			matches[commit] = true
		}
	}
	if len(matches) != 1 {
		return "", errors.New("revision missing or ambiguous")
	}
	for commit := range matches {
		return commit, nil
	}
	panic("unreachable")
}
func (c *sourceClient) listing(ctx context.Context) ([]remoteFile, error) {
	if c.source.Type == "HuggingFace" {
		commit, files, err := c.hfInfo(ctx, c.source.Commit)
		if err == nil && commit != c.source.Commit {
			err = errors.New("source commit mismatch")
		}
		return files, err
	}
	entries, err := c.msEntries(ctx, "", true)
	if err != nil {
		return nil, err
	}
	var files []remoteFile
	for _, s := range entries {
		if err := remotePath(s.Path); err != nil {
			return nil, err
		}
		if s.Type == "tree" {
			continue
		}
		if s.Type != "blob" && s.Type != "" {
			return nil, errors.New("unknown remote entry type")
		}
		if s.Size == nil {
			return nil, errors.New("missing remote file size")
		}
		if s.Sha256 != "" && !validHex(s.Sha256, 64) {
			return nil, errors.New("invalid remote digest")
		}
		files = append(files, remoteFile{Path: s.Path, Size: *s.Size, Digest: s.Sha256, Algorithm: "sha256"})
	}
	return files, nil
}

type msEntry struct {
	Path, Type, Sha256 string
	Size               *int64
}

func (c *sourceClient) msEntries(ctx context.Context, root string, recursive bool) ([]msEntry, error) {
	if root != "" && (remotePath(root) != nil || strings.Count(root, "/") >= 100) {
		return nil, errors.New("unsafe or too deep source directory")
	}
	var response struct {
		Code    int
		Success *bool
		Data    json.RawMessage
	}
	q := url.Values{"Revision": {c.source.Commit}, "Recursive": {strconv.FormatBool(recursive)}}
	if root != "" {
		q.Set("Root", root)
	}
	if err := c.read(ctx, c.base+"/api/v1/models/"+escapePath(c.source.Repository)+"/repo/files?"+q.Encode(), &response); err != nil {
		return nil, err
	}
	if response.Code != 200 || response.Success != nil && !*response.Success || len(response.Data) == 0 {
		return nil, errors.New("source file listing failed")
	}
	var entries []msEntry
	if response.Data[0] == '[' {
		if json.Unmarshal(response.Data, &entries) != nil {
			return nil, errors.New("invalid source file listing")
		}
	} else {
		var d struct {
			Files                []msEntry
			IsTruncated, HasMore bool
			NextPageToken        string
			TotalCount           *int
		}
		if json.Unmarshal(response.Data, &d) != nil || d.IsTruncated || d.HasMore || d.NextPageToken != "" || d.TotalCount != nil && *d.TotalCount != len(d.Files) {
			return nil, errors.New("incomplete source file listing")
		}
		entries = d.Files
	}
	// The legacy API silently caps responses at 3000 entries. Enumerate shallow
	// directories instead; a single capped directory cannot be proven complete.
	if len(entries) >= 3000 {
		if !recursive {
			return nil, errors.New("source directory listing reached server limit")
		}
		shallow, err := c.msEntries(ctx, root, false)
		if err != nil {
			return nil, err
		}
		entries = nil
		for _, entry := range shallow {
			entries = append(entries, entry)
			if entry.Type == "tree" {
				children, err := c.msEntries(ctx, entry.Path, true)
				if err != nil {
					return nil, err
				}
				entries = append(entries, children...)
			}
		}
	}
	seen := map[string]bool{}
	for _, entry := range entries {
		if remotePath(entry.Path) != nil || seen[entry.Path] || root != "" && !strings.HasPrefix(entry.Path, root+"/") {
			return nil, errors.New("unsafe or duplicate source entry")
		}
		seen[entry.Path] = true
	}
	return entries, nil
}
func (c *sourceClient) fileURL(f remoteFile) string {
	if c.source.Type == "HuggingFace" {
		return c.base + "/" + escapePath(c.source.Repository) + "/resolve/" + c.source.Commit + "/" + escapePath(f.Path)
	}
	return c.base + "/api/v1/models/" + escapePath(c.source.Repository) + "/repo?" + (url.Values{"Revision": {c.source.Commit}, "FilePath": {f.Path}}).Encode()
}
func escapePath(s string) string {
	parts := strings.Split(s, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}
func nativeDownload(ctx context.Context, req DownloadRequest) error {
	c, err := newSourceClient(req.Source, req.CredentialsFile)
	if err != nil {
		return err
	}
	defer c.http.CloseIdleConnections()
	files, err := c.listing(ctx)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return errors.New("empty remote repository listing")
	}
	expected := map[string]bool{}
	for _, f := range files {
		if remotePath(f.Path) != nil || f.Size < 0 {
			return errors.New("invalid remote file metadata")
		}
		if expected[f.Path] {
			return errors.New("duplicate remote file")
		}
		expected[f.Path] = true
	}
	// Reject file/directory conflicts before writing any repository content.
	for p := range expected {
		for parent := path.Dir(p); parent != "."; parent = path.Dir(parent) {
			if expected[parent] {
				return errors.New("remote file directory conflict")
			}
		}
	}
	for _, name := range []string{"cache", "staging"} {
		if err := checkTree(filepath.Join(req.WorkDir, name)); err != nil {
			return err
		}
	}
	root, err := openRoot(req.WorkDir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := fs.WalkDir(root.FS(), "staging", func(p string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if !d.IsDir() && !expected[strings.TrimPrefix(p, "staging/")] {
			return errors.New("extra staging file")
		}
		return nil
	}); err != nil {
		return err
	}
	for _, f := range files {
		if err := c.downloadFile(ctx, root, f); err != nil {
			return err
		}
	}
	return nil
}
func digestFile(ctx context.Context, root *os.Root, name string, f remoteFile) (bool, error) {
	in, err := root.Open(name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return false, err
	}
	if !st.Mode().IsRegular() || st.Size() != f.Size || f.Digest == "" {
		return false, nil
	}
	var h hash.Hash = sha256.New()
	if f.Algorithm == "git-sha1" {
		h = sha1.New()
		fmt.Fprintf(h, "blob %d\x00", f.Size)
	}
	if _, err := io.Copy(h, contextReader{ctx, in}); err != nil {
		return false, err
	}
	return strings.EqualFold(hex.EncodeToString(h.Sum(nil)), f.Digest), nil
}
func (c *sourceClient) downloadFile(ctx context.Context, root *os.Root, f remoteFile) error {
	key := sha256.Sum256([]byte(c.source.Type + "\x00" + c.source.Repository + "\x00" + c.source.Commit + "\x00" + f.Path))
	name := "cache/" + hex.EncodeToString(key[:])
	part := name + ".part"
	valid, err := digestFile(ctx, root, name, f)
	if err != nil {
		return err
	}
	if !valid {
		offset := int64(0)
		if st, e := root.Lstat(part); e == nil {
			if !st.Mode().IsRegular() {
				return errors.New("unsafe cache entry")
			}
			if f.Digest != "" && st.Size() < f.Size {
				offset = st.Size()
			}
		} else if !errors.Is(e, os.ErrNotExist) {
			return e
		}
		headers := http.Header{}
		if offset > 0 {
			headers.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		}
		resp, err := c.get(ctx, c.fileURL(f), headers)
		if err != nil {
			return err
		}
		if resp.StatusCode == 200 {
			offset = 0
		} else if resp.StatusCode != 206 || offset == 0 {
			resp.Body.Close()
			return fmt.Errorf("source download HTTP status %d", resp.StatusCode)
		}
		if resp.StatusCode == 206 && resp.Header.Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", offset, f.Size-1, f.Size) {
			resp.Body.Close()
			return errors.New("invalid download range")
		}
		if resp.Header.Get("Content-Encoding") != "" && resp.Header.Get("Content-Encoding") != "identity" {
			resp.Body.Close()
			return errors.New("encoded file response rejected")
		}
		if resp.ContentLength >= 0 && resp.ContentLength != f.Size-offset {
			resp.Body.Close()
			return errors.New("remote file size mismatch")
		}
		flags := os.O_WRONLY | os.O_CREATE
		if offset == 0 {
			flags |= os.O_TRUNC
		} else {
			flags |= os.O_APPEND
		}
		out, err := root.OpenFile(part, flags, 0600)
		if err != nil {
			resp.Body.Close()
			return err
		}
		n, copyErr := io.Copy(out, io.LimitReader(contextReader{ctx, resp.Body}, f.Size-offset+1))
		resp.Body.Close()
		syncErr := out.Sync()
		closeErr := out.Close()
		if copyErr != nil {
			if errors.Is(copyErr, syscall.ENOSPC) {
				return errors.New("download failed: no space left on device (ENOSPC)")
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("source file transfer interrupted")
		}
		if syncErr != nil {
			return syncErr
		}
		if closeErr != nil {
			return closeErr
		}
		if n != f.Size-offset {
			return errors.New("incomplete remote file")
		}
		if f.Digest != "" {
			ok, err := digestFile(ctx, root, part, f)
			if err != nil {
				return err
			}
			if !ok { // Discard the invalid prefix so a retry can recover.
				out, e := root.OpenFile(part, os.O_WRONLY|os.O_TRUNC, 0600)
				if e == nil {
					out.Close()
				}
				return errors.New("remote file digest mismatch")
			}
		}
		if err := root.Rename(part, name); err != nil {
			return err
		}
		if err := syncDir(root, "cache"); err != nil {
			return err
		}
	}
	// Materialize from verified cache, never from same-sized staging content.
	if err := root.MkdirAll("staging/"+path.Dir(f.Path), 0700); err != nil {
		return err
	}
	in, err := root.Open(name)
	if err != nil {
		return err
	}
	defer in.Close()
	// A deterministic exclusive temporary is unnecessary: cache blob remains intact
	// if interrupted; this scratch file is always truncated before reuse.
	tmp := name + ".materialize"
	out, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, contextReader{ctx, in})
	syncErr := out.Sync()
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if syncErr != nil {
		return syncErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err := root.Rename(tmp, "staging/"+f.Path); err != nil {
		return err
	}
	return syncDir(root, "staging/"+path.Dir(f.Path))
}
