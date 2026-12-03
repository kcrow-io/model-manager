package mtest

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestBuiltinQualityExecution(t *testing.T) {
	r := requestForTest()
	r.Checks = []Check{Quality}
	r.DatasetRoot = BuiltinDatasetRoot
	r.DatasetPath = "text-generation.jsonl"
	r.Client = &http.Client{Transport: staticTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"hello"},"finish_reason":"stop"}]}`))}, nil
	})}
	report, err := Run(context.Background(), r)
	if err != nil || !report.Complete || report.Dataset == nil || report.Dataset.Samples != 3 {
		t.Fatal(report, err)
	}
	if len(report.Results) != 2 || report.Results[1].Quality == nil || report.Results[1].Quality.Samples != 3 {
		t.Fatal(report.Results)
	}
}

func TestBuiltinDatasets(t *testing.T) {
	for _, tc := range []struct {
		path    string
		task    string
		samples int
		files   int
	}{
		{"text-generation.jsonl", "TextGeneration", 3, 1},
		{"asr.jsonl", "ASR", 1, 2},
	} {
		samples, manifest, err := LoadDataset(BuiltinDatasetRoot, tc.path)
		if err != nil {
			t.Fatal(err)
		}
		if len(samples) != tc.samples || manifest.Samples != tc.samples || len(manifest.Files) != tc.files || len(manifest.SHA256) != 64 {
			t.Fatalf("invalid builtin dataset %s: %+v", tc.path, manifest)
		}
		for _, sample := range samples {
			if sample.Task != tc.task || len(sample.refs()) == 0 {
				t.Fatalf("invalid sample: %+v", sample)
			}
			if sample.AudioPath != "" {
				audio, err := ReadDatasetFile(BuiltinDatasetRoot, sample.AudioPath, maxAudioBytes)
				if err != nil || len(audio) < 44 || string(audio[:4]) != "RIFF" {
					t.Fatal("missing builtin WAV audio", err)
				}
			}
		}
	}
	for _, path := range []string{"../hello.wav", "/hello.wav", "datasets/asr.jsonl", "missing.jsonl"} {
		if _, err := ReadDatasetFile(BuiltinDatasetRoot, path, maxDatasetBytes); err == nil {
			t.Fatalf("accepted unsupported builtin path %q", path)
		}
	}
	if _, err := ReadDatasetFile(BuiltinDatasetRoot, "text-generation.jsonl", 1); err == nil {
		t.Fatal("ignored builtin byte limit")
	}
}
