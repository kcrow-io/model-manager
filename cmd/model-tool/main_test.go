package main

import (
	"context"
	"errors"
	"flag"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kcrow-io/model-manager/internal/artifact"
)

func TestArtifactSubcommands(t *testing.T) {
	ctx := context.Background()
	for _, command := range []string{"resolve", "download", "scan", "publish"} {
		t.Run(command, func(t *testing.T) {
			if err := run(ctx, []string{command, "--help"}); !errors.Is(err, flag.ErrHelp) {
				t.Fatalf("missing command help: %v", err)
			}
			if err := run(ctx, []string{command}); err == nil || !strings.Contains(err.Error(), "--request") {
				t.Fatalf("missing request accepted: %v", err)
			}
			if err := run(ctx, []string{command, "--request", "unused", "extra"}); err == nil || !strings.Contains(err.Error(), "positional") {
				t.Fatalf("extra argument accepted: %v", err)
			}
		})
	}
	if err := run(ctx, []string{"unknown"}); err == nil || !strings.Contains(err.Error(), "unknown subcommand") {
		t.Fatalf("unknown command accepted: %v", err)
	}
	if err := run(ctx, []string{"--help"}); err != nil {
		t.Fatal(err)
	}
}

func TestResolvePinnedCommitWithoutExternalTools(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	request := filepath.Join(t.TempDir(), "request.json")
	req := artifact.ResolveRequest{
		Identity: artifact.Identity{SchemaVersion: artifact.SchemaVersion, ResourceUID: "resource-uid", Attempt: "attempt-1", ToolVersion: "v1"},
		Source:   artifact.Source{Type: "HuggingFace", Repository: "org/model", Commit: strings.Repeat("a", 40)},
	}
	if err := writeJSON(request, req); err != nil {
		t.Fatal(err)
	}
	if err := run(context.Background(), []string{"resolve", "--request", request}); err != nil {
		t.Fatal(err)
	}
}
