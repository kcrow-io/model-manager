package controller

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	api "github.com/kcrow-io/model-manager/api/v1alpha1"
	"github.com/kcrow-io/model-manager/internal/artifact"
)

func TestArtifactScanUnknownFactsReachStatus(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(`{"hidden_size":768}`), 0600); err != nil {
		t.Fatal(err)
	}
	scan, err := artifact.Scan(context.Background(), artifact.ScanRequest{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	a := &api.ModelArtifact{}
	artifactScanStatus(a, &scan, "tool-digest")
	for name, f := range map[string]*api.FactEvidence{"inputModalities": a.Status.Facts.InputModalities, "outputModalities": a.Status.Facts.OutputModalities, "embeddingDimensions": a.Status.Facts.EmbeddingDimensions} {
		if f == nil || f.State != "Unknown" || f.Reason == "" || f.Reason == "NotReported" {
			t.Errorf("%s lost explicit scanner Unknown: %+v", name, f)
		}
	}
	f := a.Status.Facts.EmbeddingDimensions
	if len(f.Values) != 0 || len(f.Paths) != 1 || f.Paths[0] != "config.json" {
		t.Fatalf("hidden_size was promoted or its evidence lost: %+v", f)
	}
}
