package mtest

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
)

type Support struct {
	Engine    string   `json:"engine"`
	Version   string   `json:"version"`
	Task      string   `json:"task"`
	Protocol  Protocol `json:"protocol"`
	Path      string   `json:"path"`
	Input     string   `json:"input"`
	Output    string   `json:"output"`
	Streaming bool     `json:"streaming"`
}

// SupportMatrix is a closed contract, not a claim that model weights or a
// deployment have been GPU-tested. Unknown versions and joint modalities are rejected.
func SupportMatrix() []Support {
	return []Support{
		{"vllm", "v0.32.0", "TextGeneration", Chat, "/v1/chat/completions", "Text", "Text", true},
		{"vllm", "v0.32.0", "TextGeneration", Completion, "/v1/completions", "Text", "Text", true},
		{"vllm", "v0.32.0", "Embedding", Embedding, "/v1/embeddings", "Text", "Embedding", false},
		{"vllm", "v0.32.0", "Rerank", Rerank, "/rerank", "Text", "Text", false},
		{"vllm", "v0.32.0", "ASR", ASR, "/v1/audio/transcriptions", "Audio", "Text", false},
		{"vllm-omni", "v0.32.0", "TextGeneration", Chat, "/v1/chat/completions", "Text", "Text", true},
		{"vllm-omni", "v0.32.0", "ImageGeneration", Image, "/v1/images/generations", "Text", "Image", false},
		{"vllm-omni", "v0.32.0", "TTS", Speech, "/v1/audio/speech", "Text", "Audio", false},
	}
}
func support(engine, version string, t TaskSpec) (Support, error) {
	for _, s := range SupportMatrix() {
		if s.Engine == engine && s.Version == version && s.Task == t.Name && s.Protocol == t.Protocol {
			if len(t.InputModalities) != 1 || len(t.OutputModalities) != 1 || t.InputModalities[0] != s.Input || t.OutputModalities[0] != s.Output {
				return Support{}, errors.New("unsupported declared modality combination")
			}
			return s, nil
		}
	}
	return Support{}, errors.New("unsupported engine/version/task/protocol combination")
}

// hello.wav was generated with eSpeak 1.48.15: espeak -w hello.wav -s 140 'Hello world'.
// It is a fixed mono PCM16 22050 Hz speech fixture, not an accuracy reference.
//
//go:embed hello.wav
var helloAudio []byte

// BuiltinFixture returns a fresh copy of the versioned fixed input.
func BuiltinFixture(p Protocol) Fixture {
	f := Fixture{Text: "Say hello.", Assertions: Assertions{ExpectedItems: 1}}
	switch p {
	case Embedding:
		f.Text = "A small test sentence."
	case Rerank:
		f.Text = "cat"
		f.Documents = []string{"A cat is an animal.", "The sky is blue."}
		f.Assertions.ExpectedItems = 2
	case ASR:
		f.Audio = append([]byte(nil), helloAudio...)
	case Image:
		f.Text = "A small red square on a white background."
	case Speech:
		f.Text = "Hello world."
	}
	return f
}
func makeRequest(ctxReq *http.Request, s Support, model string, f Fixture, stream bool) (*http.Request, error) {
	var body io.Reader
	contentType := "application/json"
	if s.Protocol == ASR {
		var b bytes.Buffer
		w := multipart.NewWriter(&b)
		if err := w.WriteField("model", model); err != nil {
			return nil, err
		}
		if err := w.WriteField("response_format", "json"); err != nil {
			return nil, err
		}
		p, err := w.CreateFormFile("file", "sample.wav")
		if err != nil {
			return nil, err
		}
		if _, err = p.Write(f.Audio); err != nil {
			return nil, err
		}
		if err = w.Close(); err != nil {
			return nil, err
		}
		body = &b
		contentType = w.FormDataContentType()
	} else {
		payload := map[string]any{"model": model}
		switch s.Protocol {
		case Chat:
			payload["messages"] = []map[string]string{{"role": "user", "content": f.Text}}
			payload["max_tokens"] = 32
		case Completion:
			payload["prompt"] = f.Text
			payload["max_tokens"] = 32
		case Embedding:
			payload["input"] = []string{f.Text}
		case Rerank:
			payload["query"] = f.Text
			payload["documents"] = f.Documents
			payload["top_n"] = len(f.Documents)
		case Image:
			payload["prompt"] = f.Text
			payload["n"] = 1
			payload["response_format"] = "b64_json"
			payload["output_format"] = "png"
		case Speech:
			payload["input"] = f.Text
			payload["response_format"] = "wav"
			payload["stream"] = false
		default:
			return nil, errors.New("unsupported request protocol")
		}
		if s.Streaming {
			payload["stream"] = stream
			if stream {
				payload["stream_options"] = map[string]bool{"include_usage": true}
			}
		}
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctxReq.Context(), http.MethodPost, ctxReq.URL.String(), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	return req, nil
}
func endpoint(base, path string) (string, error) {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("invalid base URL: credentials and query forbidden")
	}
	u.Path = strings.TrimRight(u.Path, "/") + path
	return u.String(), nil
}
