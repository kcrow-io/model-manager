package controller

import (
	"encoding/json"
	"fmt"
	"sort"

	api "github.com/kcrow-io/model-manager/api/v1alpha1"
	"github.com/kcrow-io/model-manager/internal/artifact"
)

func artifactFact(f artifact.Fact) *api.FactEvidence {
	out := &api.FactEvidence{State: f.Status, Reason: f.Reason}
	if out.State != "Known" {
		out.State = "Unknown"
	}
	if f.Value != nil {
		switch v := f.Value.(type) {
		case string:
			out.Values = []string{v}
		case []string:
			out.Values = v
		case []any:
			for _, x := range v {
				out.Values = append(out.Values, fmt.Sprint(x))
			}
		default:
			b, _ := json.Marshal(v)
			out.Values = []string{string(b)}
		}
	}
	for _, e := range f.Evidence {
		out.Paths = append(out.Paths, e.Path)
	}
	sort.Strings(out.Paths)
	return out
}
func artifactScanStatus(a *api.ModelArtifact, s *artifact.ScanResult, image string) {
	if s == nil {
		return
	}
	a.Status.Scan = &api.ScanSummary{ToolImageDigest: image, RulesVersion: s.RulesVersion, Checked: s.Checked}
	for _, v := range s.Unchecked {
		if len(a.Status.Scan.Unchecked) == 128 {
			break
		}
		a.Status.Scan.Unchecked = append(a.Status.Scan.Unchecked, api.Diagnostic{Code: "Unchecked", Message: v})
	}
	for _, v := range s.Warnings {
		if len(a.Status.Scan.Warnings) == 64 {
			break
		}
		a.Status.Scan.Warnings = append(a.Status.Scan.Warnings, api.Diagnostic{Code: "ScanWarning", Message: v})
	}
	if len(a.Status.Scan.Checked) > 128 {
		a.Status.Scan.Checked = a.Status.Scan.Checked[:128]
	}
	a.Status.Facts = &api.ArtifactFacts{}
	fields := map[string]**api.FactEvidence{"architecture": &a.Status.Facts.Architecture, "weightFormat": &a.Status.Facts.WeightFormats, "quantization": &a.Status.Facts.Quantization, "candidateTasks": &a.Status.Facts.CandidateTasks, "inputModalities": &a.Status.Facts.InputModalities, "outputModalities": &a.Status.Facts.OutputModalities, "tokenizer": &a.Status.Facts.Tokenizer, "chatTemplate": &a.Status.Facts.ChatTemplate, "embeddingDimensions": &a.Status.Facts.EmbeddingDimensions}
	for name, p := range fields {
		if f, ok := s.Facts[name]; ok {
			*p = artifactFact(f)
		} else {
			*p = &api.FactEvidence{State: "Unknown", Reason: "NotReported"}
		}
	}
}
