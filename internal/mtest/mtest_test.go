package mtest

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestResponseValidity(t *testing.T) {
	tests := []struct {
		name string
		p    Protocol
		body string
		ok   bool
		a    Assertions
	}{
		{"chat", Chat, `{"choices":[{"message":{"content":"Hi"},"finish_reason":"stop"}]}`, true, Assertions{}},
		{"empty", Chat, `{"choices":[{"message":{"content":" "},"finish_reason":"stop"}]}`, false, Assertions{}},
		{"error", Chat, `{"error":{"message":"secret"},"choices":[{"message":{"content":"Hi"},"finish_reason":"stop"}]}`, false, Assertions{}},
		{"missing finish", Completion, `{"choices":[{"text":"Hi"}]}`, false, Assertions{}},
		{"embedding", Embedding, `{"data":[{"index":0,"embedding":[0,1.5]}]}`, true, Assertions{ExpectedDimensions: 2}},
		{"NaN", Embedding, `{"data":[{"index":0,"embedding":[NaN]}]}`, false, Assertions{}},
		{"overflow", Embedding, `{"data":[{"index":0,"embedding":[1e999]}]}`, false, Assertions{}},
		{"null embedding", Embedding, `{"data":[{"index":0,"embedding":null}]}`, false, Assertions{}},
		{"null element", Embedding, `{"data":[{"index":0,"embedding":[null]}]}`, false, Assertions{}},
		{"wrong dimensions", Embedding, `{"data":[{"index":0,"embedding":[1]}]}`, false, Assertions{ExpectedDimensions: 2}},
		{"unequal dimensions", Embedding, `{"data":[{"index":0,"embedding":[1]},{"index":1,"embedding":[1,2]}]}`, false, Assertions{ExpectedItems: 2}},
		{"rerank", Rerank, `{"results":[{"index":1,"relevance_score":0.9},{"index":0,"relevance_score":0.1}]}`, true, Assertions{}},
		{"duplicate", Rerank, `{"results":[{"index":0,"relevance_score":0.9},{"index":0,"relevance_score":0.1}]}`, false, Assertions{}},
		{"illegal index", Rerank, `{"results":[{"index":2,"relevance_score":0.9},{"index":0,"relevance_score":0.1}]}`, false, Assertions{}},
		{"missing score", Rerank, `{"results":[{"index":0},{"index":1,"relevance_score":0.1}]}`, false, Assertions{}},
		{"asr", ASR, `{"text":"hello"}`, true, Assertions{}},
		{"missing asr", ASR, `{}`, false, Assertions{}},
		{"bad image", Image, `{"data":[{"b64_json":"aW52YWxpZA=="}]}`, false, Assertions{}},
		{"url image", Image, `{"data":[{"url":"http://localhost/secret"}]}`, false, Assertions{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseResponse(tt.p, 200, "application/json", []byte(tt.body), tt.a)
			if (err == nil) != tt.ok {
				t.Fatalf("err=%v", err)
			}
		})
	}
	if _, err := ParseResponse(Chat, 401, "", []byte(`{}`), Assertions{}); err == nil {
		t.Fatal("accepted HTTP error")
	}
}
func TestMedia(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 2, 3))
	img.Set(0, 0, color.White)
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	payload := `{"data":[{"b64_json":"` + base64.StdEncoding.EncodeToString(b.Bytes()) + `"}]}`
	if out, err := ParseResponse(Image, 200, "", []byte(payload), Assertions{ImageWidth: 2, ImageHeight: 3}); err != nil || out.Height != 3 {
		t.Fatal(out, err)
	}
	if _, err := ParseResponse(Image, 200, "", []byte(payload), Assertions{ImageWidth: 3}); err == nil {
		t.Fatal("accepted wrong size")
	}
	audio := BuiltinFixture(ASR).Audio
	out, err := ParseResponse(Speech, 200, "audio/wav", audio, Assertions{SampleRate: 22050, MinAudioDuration: .1})
	if err != nil || out.AudioSeconds <= 0 {
		t.Fatal(out, err)
	}
	for _, bad := range [][]byte{nil, audio[:20], append([]byte(nil), audio[:len(audio)-1]...)} {
		if _, err := ParseResponse(Speech, 200, "audio/wav", bad, Assertions{}); err == nil {
			t.Fatal("accepted broken wav")
		}
	}
}
func TestStream(t *testing.T) {
	role := "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n"
	content := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hi\"}}]}\n\n"
	finish := "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"
	done := "data: [DONE]\n\n"
	good := role + content + finish + "data: {\"choices\":[],\"usage\":{\"completion_tokens\":1}}\n\n" + done
	calls := 0
	out, err := ParseStream(Chat, strings.NewReader(good), Assertions{}, func() { calls++ })
	if err != nil || out.Text != "Hi" || calls != 1 || out.OutputTokens == nil || *out.OutputTokens != 1 {
		t.Fatal(out, calls, err)
	}
	for _, bad := range []string{strings.ReplaceAll(good, `"index":0,`, ""), strings.ReplaceAll(good, `"index":0`, `"index":null`), role + finish + done, role + content + finish, role + content + done, strings.TrimSuffix(good, "\n"), good + content, content + "event: error\ndata: {}\n\n" + finish + done, content + finish + "data: {\"error\":{\"message\":\"failure\"}}\n\n" + done} {
		if _, err := ParseStream(Chat, strings.NewReader(bad), Assertions{}, nil); err == nil {
			t.Fatalf("accepted invalid stream %q", bad)
		}
	}
}
func TestASREmptyReferenceQuality(t *testing.T) {
	r := requestForTest()
	r.Tasks = []TaskSpec{{Name: "ASR", Protocol: ASR, InputModalities: []string{"Audio"}, OutputModalities: []string{"Text"}}}
	r.Checks = []Check{Quality}
	r.DatasetRoot = t.TempDir()
	r.DatasetPath = "d"
	if err := os.WriteFile(filepath.Join(r.DatasetRoot, "a.wav"), BuiltinFixture(ASR).Audio, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.DatasetRoot, "d"), []byte(`{"schemaVersion":"mtest/v1","audioPath":"a.wav","reference":""}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	r.Client = &http.Client{Transport: staticTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"text":"hello"}`))}, nil
	})}
	report, err := Run(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	q := report.Results[1].Quality
	if q.CER != nil || q.WER != nil || q.EmptyReferences != 1 || q.CharacterEdits != 5 {
		t.Fatal(q)
	}
}

func TestMetrics(t *testing.T) {
	em, f1 := TextScores(" A  cat cat! ", []string{"a cat cat!", "other"})
	if em != 1 || f1 != 1 {
		t.Fatal(em, f1)
	}
	em, f1 = TextScores("a a", []string{"a b"})
	if em != 0 || f1 != .5 {
		t.Fatal(em, f1)
	}
	em, f1 = TextScores("", []string{""})
	if em != 1 || f1 != 1 {
		t.Fatal(em, f1)
	}
	ce, rc, we, rw := ASRErrors("Hello brave world", "hello world")
	if ce != 5 || rc != 10 || we != 1 || rw != 2 {
		t.Fatal(ce, rc, we, rw)
	}
	ce, rc, we, rw = ASRErrors("你好", "")
	if ce != 2 || rc != 0 || we != 1 || rw != 0 {
		t.Fatal(ce, rc, we, rw)
	}
	if percentile([]time.Duration{1, 2, 3, 4}, .5) != 2 {
		t.Fatal("percentile policy")
	}
}
func TestDatasetFixtureFileSafety(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "sample.wav"), []byte("audio"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sample.wav", filepath.Join(root, "link.wav")); err != nil {
		t.Fatal(err)
	}
	if b, err := ReadDatasetFile(root, "sample.wav", 5); err != nil || string(b) != "audio" {
		t.Fatal(string(b), err)
	}
	for _, path := range []string{"link.wav", ".", "../sample.wav", "/sample.wav"} {
		if _, err := ReadDatasetFile(root, path, 5); err == nil {
			t.Fatalf("accepted unsafe or nonregular fixture %q", path)
		}
	}
	if _, err := ReadDatasetFile(root, "sample.wav", 4); err == nil {
		t.Fatal("accepted oversized fixture")
	}
}

func TestDatasetAndAtomicReport(t *testing.T) {
	dir := t.TempDir()
	data := `{"schemaVersion":"mtest/v1","input":"question","reference":""}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "data.jsonl"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	samples, m, err := LoadDataset(dir, "data.jsonl")
	if err != nil || len(samples) != 1 || len(m.SHA256) != 64 {
		t.Fatal(samples, m, err)
	}
	_, m2, err := LoadDataset(dir, "data.jsonl")
	if err != nil || m.SHA256 != m2.SHA256 {
		t.Fatal("unstable digest", err)
	}
	if err = os.Symlink(filepath.Join(dir, "data.jsonl"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"../data.jsonl", "/etc/passwd", "link"} {
		if _, _, e := LoadDataset(dir, p); e == nil {
			t.Fatal("accepted path", p)
		}
	}
	for _, s := range []string{`{"schemaVersion":"bad","input":"x","reference":"y"}`, `{"schemaVersion":"mtest/v1","input":"x"}`, data + "{}", data + "\n"} {
		if err = os.WriteFile(filepath.Join(dir, "bad"), []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
		if _, _, e := LoadDataset(dir, "bad"); e == nil {
			t.Fatal("accepted invalid dataset", s)
		}
	}
	r := Report{Identity: Identity{SchemaVersion: SchemaVersion}, Complete: true}
	if err = WriteReport(dir, r, 2048); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(dir, "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	r.Error = strings.Repeat("x", 4096)
	if err = WriteReport(dir, r, 2048); err == nil {
		t.Fatal("accepted oversized report")
	}
	after, _ := os.ReadFile(filepath.Join(dir, "report.json"))
	if !bytes.Equal(before, after) {
		t.Fatal("damaged earlier report")
	}
	if trunc, e := WriteLog(dir, strings.NewReader("abcdef"), 3); !trunc || e != nil {
		t.Fatal(trunc, e)
	}
	log, _ := os.ReadFile(filepath.Join(dir, "executor.log"))
	if string(log) != "abc" {
		t.Fatal(string(log))
	}
	other := t.TempDir()
	if err = os.Symlink(filepath.Join(dir, "report.json"), filepath.Join(other, "report.json")); err != nil {
		t.Fatal(err)
	}
	if err = WriteReport(other, Report{}, 2048); err == nil {
		t.Fatal("accepted report symlink")
	}
}

type staticTransport func(*http.Request) (*http.Response, error)

func (f staticTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func requestForTest() Request {
	return Request{Identity: Identity{SchemaVersion: SchemaVersion, ResourceUID: "uid", ExecutionID: "attempt", ToolVersion: "test"}, Engine: "vllm", EngineVersion: "v0.32.0", BaseURL: "http://unused.invalid", Model: "test", Tasks: []TaskSpec{{Name: "TextGeneration", Protocol: Chat, InputModalities: []string{"Text"}, OutputModalities: []string{"Text"}}}, Checks: []Check{Performance}, Performance: PerformanceConfig{Concurrency: 3, RequestCount: 7}}
}
func TestRunStaticTransport(t *testing.T) {
	r := requestForTest()
	var calls atomic.Int32
	r.Client = &http.Client{Transport: staticTransport(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		if req.URL.Path != "/v1/chat/completions" {
			t.Error(req.URL.Path)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"hello"},"finish_reason":"stop"}],"usage":{"completion_tokens":1}}`))}, nil
	})}
	r.ReportDir = t.TempDir()
	report, err := Run(context.Background(), r)
	if err != nil || !report.Saved || len(report.Results) != 2 || calls.Load() != 8 {
		t.Fatal(report, err, calls.Load())
	}
	p := report.Results[1].Performance
	if p.Completed != 7 || p.Failed != 0 || p.SuccessRate != 1 || p.OutputTokensPerSecond == nil {
		t.Fatal(p)
	}
	raw, e := os.ReadFile(filepath.Join(r.ReportDir, "report.json"))
	if e != nil {
		t.Fatal(e)
	}
	var saved Report
	if e = json.Unmarshal(raw, &saved); e != nil || !saved.Saved {
		t.Fatal(e)
	}
	r.TargetGuard = func(context.Context) error { return errors.New("do not leak token-secret") }
	report, err = Run(context.Background(), r)
	if err == nil || report.Results[1].Outcome != Skipped || strings.Contains(report.Results[0].Reason, "secret") {
		t.Fatal(report, err)
	}
	r.TargetGuard = nil
	r.EngineVersion = "v0.1"
	before := calls.Load()
	if _, e = Run(context.Background(), r); e == nil || calls.Load() != before {
		t.Fatal("unsupported matrix executed")
	}
}
func TestStreamingContentType(t *testing.T) {
	for _, contentType := range []string{"text/event-stream", "text/event-stream;charset=UTF-8", `text/event-stream; charset="utf-8"`, "text/event-stream; charset=utf-8; version=1", "application/json", "text/event-stream; charset"} {
		t.Run(contentType, func(t *testing.T) {
			r := requestForTest()
			r.Client = &http.Client{Transport: staticTransport(func(*http.Request) (*http.Response, error) {
				body := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{contentType}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			s, err := support(r.Engine, r.EngineVersion, r.Tasks[0])
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = execute(context.Background(), r, s, BuiltinFixture(Chat), true)
			valid := contentType != "application/json" && contentType != "text/event-stream; charset"
			if (err == nil) != valid {
				t.Fatalf("content type %q: %v", contentType, err)
			}
		})
	}
}

func TestTaskIsolationAndVisiblePerformanceFailure(t *testing.T) {
	r := requestForTest()
	r.Tasks = append(r.Tasks, TaskSpec{Name: "Embedding", Protocol: Embedding, InputModalities: []string{"Text"}, OutputModalities: []string{"Embedding"}})
	var paths []string
	r.Performance.Concurrency = 1
	r.Performance.RequestCount = 2
	r.Client = &http.Client{Transport: staticTransport(func(req *http.Request) (*http.Response, error) {
		paths = append(paths, req.URL.Path)
		body := `{"error":{"message":"bad"}}`
		if req.URL.Path == "/v1/embeddings" && len(paths) == 2 {
			body = `{"data":[{"index":0,"embedding":[1,2]}]}`
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	report, err := Run(context.Background(), r)
	if err == nil || report.Complete || len(report.Results) != 4 {
		t.Fatal(report, err)
	}
	if report.Results[0].Outcome != Failed || report.Results[1].Outcome != Skipped || report.Results[2].Outcome != Passed || report.Results[3].Outcome != Failed || report.Results[3].Performance.Failed != 2 {
		t.Fatal(report.Results)
	}
	if len(paths) != 4 || paths[0] != "/v1/chat/completions" || paths[1] != "/v1/embeddings" {
		t.Fatal(paths)
	}
	r.Tasks[1].OutputModalities = []string{"Text"}
	before := len(paths)
	if e := Validate(r); e == nil || len(paths) != before {
		t.Fatal("preflight must reject without HTTP")
	}
}

func TestQualityDoesNotGateAndCancellation(t *testing.T) {
	r := requestForTest()
	r.Checks = []Check{Quality}
	r.DatasetRoot = t.TempDir()
	r.DatasetPath = "d"
	if err := os.WriteFile(filepath.Join(r.DatasetRoot, "d"), []byte(`{"schemaVersion":"mtest/v1","input":"x","references":["wrong"]}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	r.Client = &http.Client{Transport: staticTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"hello"},"finish_reason":"stop"}]}`))}, nil
	})}
	report, err := Run(context.Background(), r)
	if err != nil || report.Results[1].Quality.ExactMatch == nil || *report.Results[1].Quality.ExactMatch != 0 || report.Results[1].Outcome != Passed {
		t.Fatal(report, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = Run(ctx, r); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
