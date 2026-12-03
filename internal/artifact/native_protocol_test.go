package artifact

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNativeGitBlobAndEscapedPaths(t *testing.T) {
	repo := "org/model?x#y"
	file := "a?b#c%"
	h := sha1.New()
	fmt.Fprint(h, "blob 6\x00abcdef")
	digest := hex.EncodeToString(h.Sum(nil))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/api/models/") {
			if r.URL.Path != "/api/models/"+repo+"/revision/"+source().Commit || r.URL.Query().Get("blobs") != "true" {
				t.Errorf("wrong metadata URL %s", r.URL)
			}
			json.NewEncoder(w).Encode(map[string]any{"sha": source().Commit, "siblings": []any{map[string]any{"rfilename": file, "size": 6, "blobId": digest}}})
			return
		}
		if r.URL.Path != "/"+repo+"/resolve/"+source().Commit+"/"+file || r.URL.RawQuery != "" {
			t.Errorf("file URL injection %s", r.URL)
		}
		fmt.Fprint(w, "abcdef")
	}))
	defer server.Close()
	testEndpoint(t, "HuggingFace", server.URL)
	src := source()
	src.Repository = repo
	if _, err := Download(context.Background(), DownloadRequest{Identity: identity(), Source: src, WorkDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
}
func TestNativeModelScopeCrossOriginCookie(t *testing.T) {
	var auth, cookie string
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		cookie = r.Header.Get("Cookie")
		fmt.Fprint(w, "ok")
	}))
	defer target.Close()
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" || r.Header.Get("Cookie") != "m_session_id=secret" {
			t.Error("missing source credentials")
		}
		http.Redirect(w, r, target.URL, 302)
	}))
	defer origin.Close()
	testEndpoint(t, "ModelScope", origin.URL)
	creds := t.TempDir()
	put(t, creds, "token", `{"token":"secret"}`)
	src := source()
	src.Type = "ModelScope"
	c, err := newSourceClient(src, creds+"/token")
	if err != nil {
		t.Fatal(err)
	}
	c.http.Transport = target.Client().Transport
	defer c.http.CloseIdleConnections()
	resp, err := c.get(context.Background(), origin.URL+"/repo", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if auth != "" || cookie != "" {
		t.Fatal("cross-origin credentials leaked")
	}
}
func TestNativeRedirectDoesNotLeakSignedURL(t *testing.T) {
	var referer string
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		referer = r.Header.Get("Referer")
		fmt.Fprint(w, "ok")
	}))
	defer target.Close()
	cdn := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer cdn.Close()
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, cdn.URL+"/object?signature=secret", http.StatusFound)
	}))
	defer origin.Close()
	testEndpoint(t, "HuggingFace", origin.URL)
	c, err := newSourceClient(source(), "")
	if err != nil {
		t.Fatal(err)
	}
	c.http.Transport = target.Client().Transport
	defer c.http.CloseIdleConnections()
	resp, err := c.get(context.Background(), origin.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if referer != "" {
		t.Fatal("signed URL leaked in Referer")
	}
}

func TestNativeModelScopeDirectoryCycleRejected(t *testing.T) {
	entries := make([]map[string]any, 3000)
	for i := range entries {
		entries[i] = map[string]any{"Path": fmt.Sprintf("sub/file%d", i), "Type": "blob", "Size": 6}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var result any = entries
		if r.URL.Query().Get("Recursive") == "false" {
			result = []any{map[string]any{"Path": "sub", "Type": "tree"}}
		}
		json.NewEncoder(w).Encode(map[string]any{"Code": 200, "Data": result})
	}))
	defer server.Close()
	testEndpoint(t, "ModelScope", server.URL)
	src := source()
	src.Type = "ModelScope"
	c, err := newSourceClient(src, "")
	if err != nil {
		t.Fatal(err)
	}
	defer c.http.CloseIdleConnections()
	if _, err := c.listing(context.Background()); err == nil {
		t.Fatal("directory cycle accepted")
	}
}
