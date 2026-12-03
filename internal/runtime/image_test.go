package runtime

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestImageInputs(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	for _, image := range []string{"repo@" + digest, "private.example:5000/org/model@" + digest} {
		got, err := ResolveImage(context.Background(), image)
		if err != nil || got != image {
			t.Fatalf("%s: %s %v", image, got, err)
		}
	}
	for _, image := range []string{"", "repo@sha256:bad", "repo@sha512:" + strings.Repeat("a", 64), "bad name@" + digest, "https://host/repo", "user:pass@host/repo", "host/repo?secret", "org/../repo", "org//repo", "repo:", "repo:bad/tag", "repo\n@" + digest} {
		if _, err := parseImage(image); err == nil {
			t.Errorf("accepted %q", image)
		}
	}
	r, err := parseImage("ubuntu:24.04")
	if err != nil || r.repository != "library/ubuntu" || r.registry != "registry-1.docker.io" || r.tag != "24.04" {
		t.Fatalf("bad docker normalization %+v %v", r, err)
	}
}

func TestResolveManifestAndBearer(t *testing.T) {
	body := `{"schemaVersion":2,"manifests":[]}`
	sum := sha256.Sum256([]byte(body))
	digest := fmt.Sprintf("sha256:%x", sum)
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		switch calls {
		case 1:
			r := response(401, "")
			r.Header.Set("WWW-Authenticate", `Bearer realm="https://auth.example/token?secret=ignored",service="registry"`)
			return r, nil
		case 2:
			if req.URL.Query().Get("secret") != "" || req.URL.Query().Get("scope") != "repository:org/model:pull" {
				t.Fatal("unsafe token query")
			}
			return response(200, `{"token":"private-token"}`), nil
		default:
			if req.Header.Get("Authorization") != "Bearer private-token" {
				t.Fatal("missing token")
			}
			r := response(200, body)
			r.Header.Set("Docker-Content-Digest", digest)
			return r, nil
		}
	})}
	got, err := resolveImage(context.Background(), "registry.example/org/model:latest", client)
	if err != nil || got != "registry.example/org/model@"+digest || calls != 3 {
		t.Fatalf("got %q calls %d err %v", got, calls, err)
	}
}

func TestResolveFailureDoesNotLeak(t *testing.T) {
	for _, tc := range []struct {
		body, header string
		status       int
	}{{"<html>", "", 200}, {`{"schemaVersion":2}`, "sha256:" + strings.Repeat("0", 64), 200}, {"", "", 302}, {"private-token", "", 500}} {
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			r := response(tc.status, tc.body)
			r.Header.Set("Docker-Content-Digest", tc.header)
			return r, nil
		})}
		_, err := resolveImage(context.Background(), "registry.example/org/model", client)
		if err == nil || strings.Contains(err.Error(), "private-token") {
			t.Fatalf("unsafe error %v", err)
		}
	}
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, fmt.Errorf("private-token") })}
	_, err := resolveImage(context.Background(), "registry.example/org/model", client)
	if err == nil || strings.Contains(err.Error(), "private-token") {
		t.Fatalf("transport error leaked %v", err)
	}
}
