package artifact

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeInterruptedTransferAndUntrustedPrefix(t *testing.T) {
	downloads := 0
	badRange := false
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/api/") {
			fmt.Fprint(w, hfMetadata("file"))
			return
		}
		downloads++
		if downloads == 1 {
			w.Header().Set("Content-Length", "6")
			fmt.Fprint(w, "abc")
			return
		}
		if r.Header.Get("Range") != "" {
			if badRange {
				w.Header().Set("Content-Range", "bytes 2-5/6")
			} else {
				w.Header().Set("Content-Range", "bytes 3-5/6")
			}
			w.WriteHeader(206)
			fmt.Fprint(w, "def")
			return
		}
		fmt.Fprint(w, "abcdef")
	}))
	defer s.Close()
	testEndpoint(t, "HuggingFace", s.URL)
	req := DownloadRequest{Identity: identity(), Source: source(), WorkDir: t.TempDir()}
	if _, err := Download(context.Background(), req); err == nil {
		t.Fatal("short body accepted")
	}
	part := filepath.Join(req.WorkDir, cacheName(req, "file")+".part")
	b, err := os.ReadFile(part)
	if err != nil || string(b) != "abc" {
		t.Fatalf("partial not retained: %q %v", b, err)
	}
	badRange = true
	if _, err := Download(context.Background(), req); err == nil {
		t.Fatal("bad content range accepted")
	}
	badRange = false
	put(t, req.WorkDir, cacheName(req, "file")+".part", "xxx")
	if _, err := Download(context.Background(), req); err == nil {
		t.Fatal("tampered resumed prefix accepted")
	}
	if _, err := Download(context.Background(), req); err != nil {
		t.Fatalf("retry after rejected prefix: %v", err)
	}
}
func TestNativeNoDigestDoesNotResumeOrTrustCache(t *testing.T) {
	requests := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/api/") {
			fmt.Fprintf(w, `{"sha":%q,"siblings":[{"rfilename":"file","size":6}]}`, source().Commit)
			return
		}
		requests++
		if r.Header.Get("Range") != "" {
			t.Error("unverified partial resumed")
		}
		fmt.Fprint(w, "abcdef")
	}))
	defer s.Close()
	testEndpoint(t, "HuggingFace", s.URL)
	req := DownloadRequest{Identity: identity(), Source: source(), WorkDir: t.TempDir()}
	b, _ := json.Marshal(preparation{Identity: req.Identity, Source: req.Source})
	put(t, req.WorkDir, "preparation.json", string(b))
	put(t, req.WorkDir, "staging/file", "xxxxxx")
	put(t, req.WorkDir, cacheName(req, "file")+".part", "xxx")
	for i := 0; i < 2; i++ {
		if _, err := Download(context.Background(), req); err != nil {
			t.Fatal(err)
		}
	}
	if requests != 2 {
		t.Fatal("unverified cache trusted")
	}
}
func TestNativeRepositoryURLAndModelScopeArray(t *testing.T) {
	repo := "org/model?#%name"
	s := source()
	s.Type = "ModelScope"
	s.Repository = repo
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == "" || r.URL.Fragment != "" || !strings.Contains(r.URL.Path, repo) {
			t.Errorf("repository URL injection: %s", r.URL.String())
		}
		fmt.Fprint(w, `{"Code":200,"Data":[{"Path":"file","Type":"blob","Size":6}]}`)
	}))
	defer server.Close()
	testEndpoint(t, "ModelScope", server.URL)
	c, err := newSourceClient(s, "")
	if err != nil {
		t.Fatal(err)
	}
	defer c.http.CloseIdleConnections()
	files, err := c.listing(context.Background())
	if err != nil || len(files) != 1 {
		t.Fatalf("array listing %v %v", files, err)
	}
}
func TestNativeModelScopeSilentTruncation(t *testing.T) {
	oversized := make([]map[string]any, 3000)
	for i := range oversized {
		oversized[i] = map[string]any{"Path": fmt.Sprintf("sub/file%d", i), "Type": "blob", "Size": 6}
	}
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		var entries any = oversized
		if r.URL.Query().Get("Recursive") == "false" {
			entries = []any{map[string]any{"Path": "sub", "Type": "tree"}}
		} else if r.URL.Query().Get("Root") == "sub" {
			entries = []any{map[string]any{"Path": "sub/file", "Type": "blob", "Size": 6}}
		}
		json.NewEncoder(w).Encode(map[string]any{"Code": 200, "Data": entries})
	}))
	defer server.Close()
	testEndpoint(t, "ModelScope", server.URL)
	s := source()
	s.Type = "ModelScope"
	c, err := newSourceClient(s, "")
	if err != nil {
		t.Fatal(err)
	}
	defer c.http.CloseIdleConnections()
	files, err := c.listing(context.Background())
	if err != nil || len(files) != 1 || files[0].Path != "sub/file" || requests != 3 {
		t.Fatalf("recursive fallback %v %v requests=%d", files, err, requests)
	}
}
