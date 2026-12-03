package mtest

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"strings"
	"time"
	"unicode/utf8"
)

const MaxResponseBytes = 16 << 20

func decodeJSON(b []byte, v any) error {
	if !utf8.Valid(b) {
		return errors.New("invalid UTF-8 JSON")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	if err := d.Decode(v); err != nil {
		return errors.New("invalid response JSON")
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("trailing response JSON")
	}
	return nil
}
func validImage(b []byte, a Assertions) (Observation, error) {
	config, _, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil {
		return Observation{}, errors.New("image decode failed")
	}
	if config.Width <= 0 || config.Height <= 0 || int64(config.Width)*int64(config.Height) > 32<<20 {
		return Observation{}, errors.New("image dimensions exceed safety limit")
	}
	img, _, err := image.Decode(bytes.NewReader(b))
	if err != nil || img == nil {
		return Observation{}, errors.New("image decode failed")
	}
	if a.ImageWidth > 0 && config.Width != a.ImageWidth || a.ImageHeight > 0 && config.Height != a.ImageHeight {
		return Observation{}, errors.New("image dimensions mismatch")
	}
	return Observation{Items: 1, Width: config.Width, Height: config.Height}, nil
}

// WAV is intentionally the only speech output codec in the fixed contract.
// PCM16 WAV allows stdlib-only complete structural and sample validation.
func validWAV(b []byte, a Assertions) (Observation, error) {
	if len(b) < 12 || string(b[:4]) != "RIFF" || string(b[8:12]) != "WAVE" || int64(binary.LittleEndian.Uint32(b[4:8]))+8 != int64(len(b)) {
		return Observation{}, errors.New("invalid WAV envelope")
	}
	rate, channels, bits, align, data := 0, 0, 0, 0, 0
	format := false
	for offset := 12; offset < len(b); {
		if offset+8 > len(b) {
			return Observation{}, errors.New("truncated WAV chunk")
		}
		n := int(binary.LittleEndian.Uint32(b[offset+4 : offset+8]))
		start := offset + 8
		if n > len(b)-start {
			return Observation{}, errors.New("truncated WAV data")
		}
		switch string(b[offset : offset+4]) {
		case "fmt ":
			if format || n < 16 {
				return Observation{}, errors.New("invalid WAV format")
			}
			format = true
			if binary.LittleEndian.Uint16(b[start:start+2]) != 1 {
				return Observation{}, errors.New("only PCM WAV supported")
			}
			channels = int(binary.LittleEndian.Uint16(b[start+2 : start+4]))
			rate = int(binary.LittleEndian.Uint32(b[start+4 : start+8]))
			align = int(binary.LittleEndian.Uint16(b[start+12 : start+14]))
			bits = int(binary.LittleEndian.Uint16(b[start+14 : start+16]))
			if channels < 1 || channels > 8 || rate < 1000 || rate > 384000 || bits != 16 || align != channels*2 || uint64(binary.LittleEndian.Uint32(b[start+8:start+12])) != uint64(rate*align) {
				return Observation{}, errors.New("invalid WAV sample format")
			}
		case "data":
			data += n
		}
		offset = start + n + (n % 2)
		if offset > len(b) {
			return Observation{}, errors.New("missing WAV padding")
		}
	}
	if !format || data == 0 || data%align != 0 {
		return Observation{}, errors.New("missing or unaligned WAV samples")
	}
	seconds := float64(data) / float64(rate*align)
	if a.SampleRate > 0 && rate != a.SampleRate || a.MinAudioDuration > 0 && seconds < a.MinAudioDuration || a.MaxAudioDuration > 0 && seconds > a.MaxAudioDuration {
		return Observation{}, errors.New("audio assertion mismatch")
	}
	return Observation{Items: 1, AudioSeconds: seconds, SampleRate: rate}, nil
}

// ParseResponse validates fixed protocol structure, never treating error payloads
// as output. It cannot fetch remote image URLs or execute remote content.
func ParseResponse(protocol Protocol, status int, contentType string, b []byte, a Assertions) (Observation, error) {
	if len(b) > MaxResponseBytes {
		return Observation{}, errors.New("response exceeds limit")
	}
	if status < 200 || status >= 300 {
		return Observation{}, fmt.Errorf("HTTP status %d", status)
	}
	if protocol == Speech {
		return validWAV(b, a)
	}
	if strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		return ParseStream(protocol, bytes.NewReader(b), a, nil)
	}
	var envelope struct {
		Error json.RawMessage `json:"error"`
	}
	if err := decodeJSON(b, &envelope); err != nil {
		return Observation{}, err
	}
	if len(envelope.Error) > 0 && string(envelope.Error) != "null" {
		return Observation{}, errors.New("engine error response")
	}
	var out Observation
	switch protocol {
	case Chat, Completion:
		var v struct {
			Choices []struct {
				Text    string `json:"text"`
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
				Finish *string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				Tokens *int64 `json:"completion_tokens"`
			} `json:"usage"`
		}
		if err := decodeJSON(b, &v); err != nil {
			return out, err
		}
		if len(v.Choices) != 1 || v.Choices[0].Finish == nil || *v.Choices[0].Finish == "" {
			return out, errors.New("invalid text choices or termination")
		}
		out.Text = v.Choices[0].Text
		if protocol == Chat {
			out.Text = v.Choices[0].Message.Content
		}
		if strings.TrimSpace(out.Text) == "" {
			return out, errors.New("empty text content")
		}
		if v.Usage != nil {
			out.OutputTokens = v.Usage.Tokens
		}
		if out.OutputTokens != nil && *out.OutputTokens < 0 {
			return out, errors.New("negative output usage")
		}
		if out.OutputTokens == nil {
			out.NotObserved = append(out.NotObserved, "output tokens: engine usage missing")
		}
	case Embedding:
		var v struct {
			Data []struct {
				Index     *int       `json:"index"`
				Embedding []*float64 `json:"embedding"`
			} `json:"data"`
		}
		if err := decodeJSON(b, &v); err != nil {
			return out, err
		}
		expected := a.ExpectedItems
		if expected == 0 {
			expected = 1
		}
		if len(v.Data) != expected {
			return out, errors.New("embedding item count mismatch")
		}
		seen := map[int]bool{}
		for _, item := range v.Data {
			if item.Index == nil || *item.Index < 0 || *item.Index >= expected || seen[*item.Index] || len(item.Embedding) == 0 {
				return out, errors.New("invalid embedding index or dimension")
			}
			seen[*item.Index] = true
			if out.Dimensions == 0 {
				out.Dimensions = len(item.Embedding)
			}
			if len(item.Embedding) != out.Dimensions || a.ExpectedDimensions > 0 && out.Dimensions != a.ExpectedDimensions {
				return out, errors.New("embedding dimension mismatch")
			}
			for _, x := range item.Embedding {
				if x == nil || math.IsNaN(*x) || math.IsInf(*x, 0) {
					return out, errors.New("non-finite embedding")
				}
			}
		}
		out.Items = len(v.Data)
		if a.ExpectedDimensions == 0 {
			out.NotObserved = append(out.NotObserved, "expected embedding dimension not declared")
		}
	case Rerank:
		var v struct {
			Results []struct {
				Index *int     `json:"index"`
				Score *float64 `json:"relevance_score"`
			} `json:"results"`
		}
		if err := decodeJSON(b, &v); err != nil {
			return out, err
		}
		expected := a.ExpectedItems
		if expected == 0 {
			expected = 2
		}
		if len(v.Results) != expected {
			return out, errors.New("rerank count mismatch")
		}
		seen := map[int]bool{}
		for _, r := range v.Results {
			if r.Index == nil || *r.Index < 0 || *r.Index >= expected || seen[*r.Index] || r.Score == nil || math.IsNaN(*r.Score) || math.IsInf(*r.Score, 0) {
				return out, errors.New("invalid rerank index or score")
			}
			seen[*r.Index] = true
		}
		out.Items = len(v.Results)
	case ASR:
		var v struct {
			Text *string `json:"text"`
		}
		if err := decodeJSON(b, &v); err != nil {
			return out, err
		}
		if v.Text == nil || strings.TrimSpace(*v.Text) == "" {
			return out, errors.New("missing transcription")
		}
		out.Text = *v.Text
	case Image:
		var v struct {
			Data []struct {
				B64 string `json:"b64_json"`
			} `json:"data"`
		}
		if err := decodeJSON(b, &v); err != nil {
			return out, err
		}
		if len(v.Data) != 1 {
			return out, errors.New("image count mismatch")
		}
		raw, err := base64.StdEncoding.DecodeString(v.Data[0].B64)
		if err != nil {
			return out, errors.New("invalid base64 image")
		}
		return validImage(raw, a)
	default:
		return out, errors.New("unsupported protocol")
	}
	return out, nil
}

// ParseStream consumes SSE incrementally. Every event must end with a blank
// line, choices require a finish_reason, and [DONE] is mandatory. Role-only or
// empty deltas never count as first content. observe runs at first real content.
func ParseStream(protocol Protocol, r io.Reader, a Assertions, observe func()) (Observation, error) {
	var out Observation
	if protocol != Chat && protocol != Completion {
		return out, errors.New("streaming unsupported for protocol")
	}
	scanner := bufio.NewScanner(io.LimitReader(r, MaxResponseBytes+1))
	scanner.Buffer(make([]byte, 4096), 1<<20)
	var data []string
	done, finished, content := false, false, false
	total := 0
	process := func() error {
		if len(data) == 0 {
			return nil
		}
		payload := strings.Join(data, "\n")
		data = nil
		if done {
			return errors.New("event after stream termination")
		}
		if payload == "[DONE]" {
			done = true
			return nil
		}
		var v struct {
			Error   json.RawMessage `json:"error"`
			Choices []struct {
				Index *int   `json:"index"`
				Text  string `json:"text"`
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
				Finish *string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				Tokens *int64 `json:"completion_tokens"`
			} `json:"usage"`
		}
		if err := decodeJSON([]byte(payload), &v); err != nil {
			return err
		}
		if len(v.Error) > 0 && string(v.Error) != "null" {
			return errors.New("stream error event")
		}
		if len(v.Choices) > 1 {
			return errors.New("unexpected stream choices")
		}
		if v.Usage != nil {
			out.OutputTokens = v.Usage.Tokens
			if out.OutputTokens != nil && *out.OutputTokens < 0 {
				return errors.New("negative stream usage")
			}
		}
		if len(v.Choices) == 0 {
			if v.Usage == nil {
				return errors.New("empty stream event")
			}
			return nil
		}
		c := v.Choices[0]
		if c.Index == nil || *c.Index != 0 {
			return errors.New("unexpected stream index")
		}
		text := c.Text
		if protocol == Chat {
			text = c.Delta.Content
		}
		if finished && text != "" {
			return errors.New("content after finish")
		}
		if strings.TrimSpace(text) != "" && !content {
			content = true
			if observe != nil {
				observe()
			}
		}
		out.Text += text
		if c.Finish != nil && *c.Finish != "" {
			finished = true
		}
		return nil
	}
	for scanner.Scan() {
		line := scanner.Text()
		total += len(line) + 1
		if total > MaxResponseBytes {
			return out, errors.New("stream exceeds byte limit")
		}
		if line == "" {
			if err := process(); err != nil {
				return out, err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			if strings.TrimSpace(strings.TrimPrefix(line, "event:")) == "error" {
				return out, errors.New("stream error event")
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if scanner.Err() != nil {
		return out, errors.New("stream read failed")
	}
	if len(data) > 0 || !done || !finished || !content {
		return out, errors.New("interrupted or empty stream")
	}
	if out.OutputTokens == nil {
		out.NotObserved = append(out.NotObserved, "output tokens: engine usage missing")
	}
	return out, nil
}

// firstContent is kept as a duration pointer to distinguish zero from missing.
func firstContent(start time.Time) *time.Duration { d := time.Since(start); return &d }
