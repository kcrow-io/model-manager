package artifact

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testEndpoint(t *testing.T, kind, endpoint string) {
	t.Helper()
	old := sourceEndpoints[kind]
	sourceEndpoints[kind] = endpoint
	t.Cleanup(func() { sourceEndpoints[kind] = old })
}
func sha(data string) string { sum := sha256.Sum256([]byte(data)); return hex.EncodeToString(sum[:]) }
func hfMetadata(paths ...string) string {
	var siblings []any
	for _, p := range paths {
		siblings = append(siblings, map[string]any{"rfilename": p, "size": 6, "lfs": map[string]any{"size": 6, "sha256": sha("abcdef")}})
	}
	b, _ := json.Marshal(map[string]any{"sha": source().Commit, "siblings": siblings})
	return string(b)
}
func cacheName(req DownloadRequest, p string) string {
	key := sha256.Sum256([]byte(req.Source.Type + "\x00" + req.Source.Repository + "\x00" + req.Source.Commit + "\x00" + p))
	return "cache/" + hex.EncodeToString(key[:])
}
func TestNativeHFResolveDownloadResume(t *testing.T) {
	ranges := []string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/api/models/") {
			if r.URL.Query().Get("blobs") != "true" {
				t.Error("missing full metadata")
			}
			fmt.Fprint(w, hfMetadata("nested/config.json"))
			return
		}
		ranges = append(ranges, r.Header.Get("Range"))
		if r.Header.Get("Range") == "bytes=3-" {
			w.Header().Set("Content-Range", "bytes 3-5/6")
			w.WriteHeader(206)
			fmt.Fprint(w, "def")
			return
		}
		fmt.Fprint(w, "abcdef")
	}))
	defer server.Close()
	testEndpoint(t, "HuggingFace", server.URL)
	resolved, err := Resolve(context.Background(), ResolveRequest{Identity: identity(), Source: Source{Type: "HuggingFace", Repository: "org/model"}, Revision: "main"}, "")
	if err != nil || resolved.Source != source() {
		t.Fatalf("resolve %+v %v", resolved, err)
	}
	req := DownloadRequest{Identity: identity(), Source: source(), WorkDir: t.TempDir()}
	// Create an owned interrupted attempt without trusting staged bytes.
	b, _ := json.Marshal(preparation{Identity: req.Identity, Source: req.Source})
	put(t, req.WorkDir, "preparation.json", string(b))
	put(t, req.WorkDir, cacheName(req, "nested/config.json")+".part", "abc")
	put(t, req.WorkDir, "staging/nested/config.json", "xxxxxx")
	if _, err := Download(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	b, err = os.ReadFile(filepath.Join(req.WorkDir, "staging/nested/config.json"))
	if err != nil || string(b) != "abcdef" {
		t.Fatalf("staged %q %v", b, err)
	}
	if len(ranges) != 1 || ranges[0] != "bytes=3-" {
		t.Fatalf("no resume: %v", ranges)
	}
	// Cached complete bytes are rehashed; staging is always replaced.
	put(t, req.WorkDir, "staging/nested/config.json", "xxxxxx")
	if _, err := Download(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if len(ranges) != 1 {
		t.Fatal("valid cache not reused")
	}
	put(t, req.WorkDir, cacheName(req, "nested/config.json"), "xxxxxx")
	if _, err := Download(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if len(ranges) != 2 {
		t.Fatal("tampered cache trusted")
	}
}
func packet(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }
func TestNativeModelScope(t *testing.T) {
	token := "private-token"
	auths := map[string]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auths[r.URL.Path] = r.Header.Get("Authorization")
		switch {
		case strings.HasSuffix(r.URL.Path, ".git/info/refs"):
			fmt.Fprint(w, packet("# service=git-upload-pack\n")+"0000"+packet(strings.Repeat("b", 40)+" refs/tags/v1\x00caps\n")+packet(source().Commit+" refs/tags/v1^{}\n")+"0000")
		case strings.HasSuffix(r.URL.Path, "/repo/files"):
			if r.URL.Query().Get("Revision") != source().Commit || r.URL.Query().Get("Recursive") != "true" {
				t.Error("unpinned or incomplete listing")
			}
			fmt.Fprintf(w, `{"Code":200,"Success":true,"Data":{"Files":[{"Path":"nested","Type":"tree"},{"Path":"nested/file.bin","Type":"blob","Size":6,"Sha256":%q}]}}`, sha("abcdef"))
		default:
			if r.URL.Query().Get("FilePath") != "nested/file.bin" || r.URL.Query().Get("Revision") != source().Commit {
				t.Error("wrong download")
			}
			fmt.Fprint(w, "abcdef")
		}
	}))
	defer server.Close()
	testEndpoint(t, "ModelScope", server.URL)
	creds := filepath.Join(t.TempDir(), "credentials")
	put(t, filepath.Dir(creds), "credentials", `{"token":"`+token+`"}`)
	s := source()
	s.Type = "ModelScope"
	s.Commit = ""
	result, err := Resolve(context.Background(), ResolveRequest{Identity: identity(), Source: s, Revision: "v1"}, creds)
	if err != nil || result.Source.Commit != source().Commit {
		t.Fatalf("%+v %v", result, err)
	}
	if _, err := Download(context.Background(), DownloadRequest{Identity: identity(), Source: result.Source, WorkDir: t.TempDir(), CredentialsFile: creds}); err != nil {
		t.Fatal(err)
	}
	for p, a := range auths {
		expected := "Bearer " + token
		if strings.Contains(p, ".git/") {
			expected = "Basic " + base64.StdEncoding.EncodeToString([]byte("oauth2:"+token))
		}
		if a != expected {
			t.Errorf("wrong auth scheme for %s", p)
		}
	}
	for _, body := range []string{packet(source().Commit+" refs/heads/main\n") + packet(strings.Repeat("b", 40)+" refs/tags/main\n"), "zzzz", "0008x"} {
		if _, err := parseRefs([]byte(body), "main"); err == nil {
			t.Fatal("invalid/ambiguous refs accepted")
		}
	}
}
func TestNativeRejectsRemotePathsAndIncompleteListings(t *testing.T) {
	for _, body := range []string{hfMetadata("../outside"), hfMetadata("."), hfMetadata("/outside"), hfMetadata("a\\b"), hfMetadata("file", "file"), hfMetadata("file", "file/nested"), `{"sha":"` + source().Commit + `","siblings":[{"rfilename":"file"}]}`} {
		t.Run(body, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }))
			defer s.Close()
			testEndpoint(t, "HuggingFace", s.URL)
			if _, err := Download(context.Background(), DownloadRequest{Identity: identity(), Source: source(), WorkDir: t.TempDir()}); err == nil {
				t.Fatal("unsafe listing accepted")
			}
		})
	}
	for _, extra := range []string{`"IsTruncated":true`, `"HasMore":true`, `"NextPageToken":"next"`, `"TotalCount":2`} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"Code":200,"Data":{"Files":[],`+extra+`}}`)
		}))
		testEndpoint(t, "ModelScope", s.URL)
		src := source()
		src.Type = "ModelScope"
		if _, err := Download(context.Background(), DownloadRequest{Identity: identity(), Source: src, WorkDir: t.TempDir()}); err == nil {
			t.Fatal("truncated listing accepted")
		}
		s.Close()
	}
}
func TestNativeBoundaries(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/api/") {
			fmt.Fprint(w, hfMetadata("file"))
			return
		}
		fmt.Fprint(w, "abcdef")
	}))
	defer server.Close()
	testEndpoint(t, "HuggingFace", server.URL)
	for _, kind := range []string{"extra", "cache-link", "stage-link", "bad-prefix"} {
		t.Run(kind, func(t *testing.T) {
			req := DownloadRequest{Identity: identity(), Source: source(), WorkDir: t.TempDir()}
			b, _ := json.Marshal(preparation{Identity: req.Identity, Source: req.Source})
			put(t, req.WorkDir, "preparation.json", string(b))
			put(t, req.WorkDir, "staging/file", "abcdef")
			put(t, req.WorkDir, "cache/scratch", "")
			switch kind {
			case "extra":
				put(t, req.WorkDir, "staging/extra", "x")
			case "cache-link":
				if err := os.Symlink("/etc/passwd", filepath.Join(req.WorkDir, cacheName(req, "file"))); err != nil {
					t.Fatal(err)
				}
			case "stage-link":
				if err := os.Symlink("file", filepath.Join(req.WorkDir, "staging/link")); err != nil {
					t.Fatal(err)
				}
			case "bad-prefix":
				put(t, req.WorkDir, cacheName(req, "file")+".part", "xxx")
			}
			// Server ignores Range, so an invalid prefix is safely replaced by 200.
			_, err := Download(context.Background(), req)
			if kind == "bad-prefix" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil {
				t.Fatal("unsafe local state accepted")
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Resolve(ctx, ResolveRequest{Identity: identity(), Source: Source{Type: "HuggingFace", Repository: "org/model"}, Revision: "main"}, ""); err != context.Canceled {
		t.Fatalf("cancel: %v", err)
	}
}
func TestNativeRedirectCredentialsAndErrors(t *testing.T) {
	var gotAuth string
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		fmt.Fprint(w, "ok")
	}))
	defer target.Close()
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/object?signature=secret", 302)
	}))
	defer origin.Close()
	testEndpoint(t, "HuggingFace", origin.URL)
	creds := filepath.Join(t.TempDir(), "credentials")
	put(t, filepath.Dir(creds), "credentials", `{"token":"secret-token"}`)
	c, err := newSourceClient(source(), creds)
	if err != nil {
		t.Fatal(err)
	}
	defer c.http.CloseIdleConnections()
	c.http.Transport = target.Client().Transport
	resp, err := c.get(context.Background(), origin.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if gotAuth != "" {
		t.Fatal("cross-origin credentials leaked")
	}
	// Downgrades and userinfo are forbidden before any second request.
	for _, location := range []string{"http://127.0.0.1/object?secret=token", "https://secret-token@example.com/object"} {
		s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, location, 302) }))
		_, err := c.get(context.Background(), s.URL, nil)
		s.Close()
		if err == nil || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "http:") {
			t.Fatalf("unsafe redirect/error: %v", err)
		}
	}
	for _, body := range []string{`{"token":"x","token":"y"}`, `{"token":"bad\nheader"}`, `{"token":3}`, `not JSON`} {
		put(t, filepath.Dir(creds), "credentials", body)
		if _, err := newSourceClient(source(), creds); err == nil || strings.Contains(err.Error(), body) {
			t.Fatal("credential validation/leak")
		}
	}
}
