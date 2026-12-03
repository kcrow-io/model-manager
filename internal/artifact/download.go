package artifact

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Resolve must run once before Download. Persist its commit before creating a
// download attempt; subsequent attempts must reuse that commit. Credentials are
// optional and supplied as a JSON file {"token":"..."}, never in args/results.
func Resolve(ctx context.Context, req ResolveRequest, credentialsFile string) (ResolveResult, error) {
	result := ResolveResult{Identity: req.Identity, Source: req.Source}
	if err := validateIdentity(req.Identity); err != nil {
		return result, err
	}
	if req.Source.Type != "HuggingFace" && req.Source.Type != "ModelScope" {
		return result, errors.New("unsupported source type")
	}
	if req.Source.Repository == "" {
		return result, errors.New("repository required")
	}
	if req.Source.Commit != "" {
		if err := validateSource(req.Source); err != nil {
			return result, err
		}
		return result, nil
	}
	if req.Revision == "" {
		return result, errors.New("revision required")
	}
	client, err := newSourceClient(req.Source, credentialsFile)
	if err != nil {
		return result, err
	}
	defer client.http.CloseIdleConnections()
	commit, err := client.resolve(ctx, req.Revision)
	if err != nil {
		return result, err
	}
	result.Source.Commit = strings.ToLower(commit)
	if err := validateSource(result.Source); err != nil {
		return result, err
	}
	return result, nil
}

// Download retains staging and cache on failure for same-commit resumable retry.
// It never publishes or silently repins the requested source. Only the download
// container should receive CredentialsFile. Scan does not invoke this helper.
func Download(ctx context.Context, req DownloadRequest) (DownloadResult, error) {
	result := DownloadResult{Identity: req.Identity, Source: req.Source, StagingPath: filepath.Join(req.WorkDir, "staging")}
	if err := validateIdentity(req.Identity); err != nil {
		return result, err
	}
	if err := validateSource(req.Source); err != nil {
		return result, err
	}
	if err := os.MkdirAll(req.WorkDir, 0700); err != nil {
		return result, err
	}
	root, err := openRoot(req.WorkDir)
	if err != nil {
		return result, err
	}
	defer root.Close()
	if yes, err := exists(root, "artifact"); err != nil {
		return result, err
	} else if yes {
		metadata, err := openRoot(filepath.Join(req.WorkDir, "metadata"))
		if err != nil {
			return result, err
		}
		defer metadata.Close()
		var previous PublishResult
		marker := "complete.json"
		if complete, err := exists(metadata, marker); err != nil {
			return result, err
		} else if !complete {
			marker = "pending.json"
		}
		if err := readAt(metadata, marker, &previous); err != nil {
			return result, fmt.Errorf("existing artifact lacks valid publication identity: %w", err)
		}
		// Publish verifies preparation ownership, metadata and full content before
		// issuing a retry result; no network/credentials are used on this path.
		if previous.ResourceUID != req.ResourceUID || previous.Source != req.Source {
			return result, errors.New("existing artifact belongs to different source or resource")
		}
		if _, err := Publish(ctx, PublishRequest{Identity: req.Identity, Source: req.Source, WorkDir: req.WorkDir, ModelPath: previous.ModelPath}); err != nil {
			return result, err
		}
		result.StagingPath = filepath.Join(req.WorkDir, "artifact")
		return result, nil
	}
	var owner preparation
	hasOwner, err := exists(root, "preparation.json")
	if err != nil {
		return result, err
	}
	if hasOwner {
		if err := readAt(root, "preparation.json", &owner); err != nil {
			return result, err
		}
		if owner.ResourceUID != req.ResourceUID || owner.Source != req.Source {
			return result, errors.New("refusing resume for different resource or commit")
		}
	} else {
		// Never adopt unexplained partial data from a different source.
		for _, p := range []string{"staging", "cache", "metadata"} {
			if yes, err := exists(root, p); err != nil {
				return result, err
			} else if yes {
				return result, fmt.Errorf("unowned work directory contains %s", p)
			}
		}
		if err := atomicJSON(root, "preparation.json", preparation{Identity: req.Identity, Source: req.Source}); err != nil {
			return result, err
		}
	}
	for _, p := range []string{"staging", "cache"} {
		if err := root.MkdirAll(p, 0700); err != nil {
			return result, err
		}
		r, err := openRoot(filepath.Join(req.WorkDir, p))
		if err != nil {
			return result, err
		}
		r.Close()
	}
	// Check preexisting partial entries before the downloader touches them.
	if err := checkTree(result.StagingPath); err != nil {
		return result, err
	}
	err = nativeDownload(ctx, req)
	if err != nil {
		return result, err
	}
	if err := checkTree(result.StagingPath); err != nil {
		return result, err
	}
	return result, nil
}

func checkTree(name string) error {
	root, err := openRoot(name)
	if err != nil {
		return err
	}
	defer root.Close()
	return fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if _, e := SafePath(p); e != nil {
			return e
		}
		info, e := d.Info()
		if e != nil {
			return e
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("%s: nonregular entry", p)
		}
		return nil
	})
}
