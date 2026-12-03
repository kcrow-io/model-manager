package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var (
	digestPattern       = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	repositoryComponent = regexp.MustCompile(`^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*$`)
	imageTag            = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	registryHost        = regexp.MustCompile(`^(localhost|[a-zA-Z0-9]([a-zA-Z0-9.-]*[a-zA-Z0-9])?)(:[0-9]{1,5})?$`)
	bearerAttribute     = regexp.MustCompile(`([a-z]+)="([^"]*)"`)
)

type imageReference struct{ registry, repository, tag, name, digest string }

func parseImage(image string) (imageReference, error) {
	var r imageReference
	if image == "" || len(image) > 1024 || strings.ContainsAny(image, " \t\r\n?#%\\") {
		return r, fmt.Errorf("invalid image reference")
	}
	name, digest, hasDigest := strings.Cut(image, "@")
	if hasDigest && !digestPattern.MatchString(digest) {
		return r, fmt.Errorf("invalid image digest")
	}
	r.name = name
	r.digest = digest
	r.tag = "latest"
	parts := strings.Split(name, "/")
	r.registry = "registry-1.docker.io"
	if len(parts) > 1 && (strings.ContainsAny(parts[0], ".:") || parts[0] == "localhost") {
		r.registry = parts[0]
		parts = parts[1:]
		if !registryHost.MatchString(r.registry) {
			return r, fmt.Errorf("invalid registry host")
		}
		u, err := url.Parse("https://" + r.registry)
		if err != nil || u.Hostname() == "" || u.User != nil {
			return r, fmt.Errorf("invalid registry host")
		}
	}
	if r.registry == "docker.io" {
		r.registry = "registry-1.docker.io"
	}
	last := parts[len(parts)-1]
	if base, tag, ok := strings.Cut(last, ":"); ok {
		parts[len(parts)-1] = base
		r.tag = tag
		r.name = strings.TrimSuffix(name, ":"+tag)
	}
	if !imageTag.MatchString(r.tag) {
		return r, fmt.Errorf("invalid image tag")
	}
	for _, p := range parts {
		if !repositoryComponent.MatchString(p) {
			return r, fmt.Errorf("invalid image repository")
		}
	}
	if r.registry == "registry-1.docker.io" && len(parts) == 1 {
		parts = append([]string{"library"}, parts...)
	}
	r.repository = strings.Join(parts, "/")
	return r, nil
}

// ResolveImage resolves an anonymous registry manifest. Private images must be
// supplied by digest. Redirects are not followed: authorization tokens never
// leave the exact HTTPS endpoint that received them.
func ResolveImage(ctx context.Context, image string) (string, error) {
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	return resolveImage(ctx, image, client)
}

func resolveImage(ctx context.Context, image string, client *http.Client) (string, error) {
	ref, err := parseImage(image)
	if err != nil {
		return "", err
	}
	if ref.digest != "" {
		return image, nil
	}
	endpoint := "https://" + ref.registry + "/v2/" + ref.repository + "/manifests/" + ref.tag
	request := func(token string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, fmt.Errorf("invalid registry request")
		}
		req.Header.Set("Accept", "application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("registry request failed")
		}
		return resp, nil
	}
	resp, err := request("")
	if err != nil {
		return "", err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		challenge := resp.Header.Get("WWW-Authenticate")
		resp.Body.Close()
		if !strings.HasPrefix(strings.ToLower(challenge), "bearer ") {
			return "", fmt.Errorf("registry requires authentication; supply digest")
		}
		attrs := map[string]string{}
		for _, m := range bearerAttribute.FindAllStringSubmatch(challenge, -1) {
			attrs[m[1]] = m[2]
		}
		authURL, err := url.Parse(attrs["realm"])
		if err != nil || authURL.Scheme != "https" || authURL.Host == "" || authURL.User != nil || authURL.Fragment != "" {
			return "", fmt.Errorf("unsafe registry authentication realm")
		}
		// Ignore supplied queries so a malicious challenge cannot inject credentials.
		q := url.Values{}
		q.Set("service", attrs["service"])
		q.Set("scope", "repository:"+ref.repository+":pull")
		authURL.RawQuery = q.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, authURL.String(), nil)
		if err != nil {
			return "", fmt.Errorf("invalid authentication request")
		}
		auth, err := client.Do(req)
		if err != nil {
			return "", fmt.Errorf("registry authentication request failed")
		}
		var token struct {
			Token       string `json:"token"`
			AccessToken string `json:"access_token"`
		}
		err = json.NewDecoder(io.LimitReader(auth.Body, 1<<20)).Decode(&token)
		auth.Body.Close()
		if err != nil || auth.StatusCode != 200 {
			return "", fmt.Errorf("registry authentication failed")
		}
		if token.Token == "" {
			token.Token = token.AccessToken
		}
		if token.Token == "" {
			return "", fmt.Errorf("registry token missing")
		}
		resp, err = request(token.Token)
		if err != nil {
			return "", err
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("registry manifest status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20+1))
	if err != nil {
		return "", fmt.Errorf("registry manifest read failed")
	}
	if len(data) > 8<<20 {
		return "", fmt.Errorf("registry manifest too large")
	}
	// A successful HTML proxy response must not become a supposedly usable digest.
	var manifest struct {
		SchemaVersion int `json:"schemaVersion"`
	}
	if json.Unmarshal(data, &manifest) != nil || manifest.SchemaVersion != 2 {
		return "", fmt.Errorf("invalid registry manifest")
	}
	sum := sha256.Sum256(data)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	if expected := resp.Header.Get("Docker-Content-Digest"); expected != "" && expected != digest {
		return "", fmt.Errorf("registry digest mismatch")
	}
	return ref.name + "@" + digest, nil
}
