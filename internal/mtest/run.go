package mtest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"sort"
	"sync"
	"time"
	"unicode/utf8"
)

func execute(ctx context.Context, r Request, s Support, f Fixture, stream bool) (Observation, time.Duration, error) {
	start := time.Now()
	if r.TargetGuard != nil {
		if err := r.TargetGuard(ctx); err != nil {
			return Observation{}, 0, errors.New("target changed or identity unavailable")
		}
	}
	timeout := r.RequestTimeout
	if timeout == 0 {
		timeout = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	url, err := endpoint(r.BaseURL, s.Path)
	if err != nil {
		return Observation{}, 0, err
	}
	base, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	if err != nil {
		return Observation{}, 0, errors.New("invalid request")
	}
	req, err := makeRequest(base, s, r.Model, f, stream)
	if err != nil {
		return Observation{}, 0, errors.New("request encoding failed")
	}
	client := r.Client
	if client == nil {
		client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	} else {
		copy := *client
		copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client = &copy
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return Observation{}, time.Since(start), ctx.Err()
		}
		return Observation{}, time.Since(start), errors.New("HTTP transport failed")
	}
	defer resp.Body.Close()
	var out Observation
	if stream && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		mediaType, _, mediaErr := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if mediaErr != nil || mediaType != "text/event-stream" {
			return out, time.Since(start), errors.New("stream content type mismatch")
		}
		var first *time.Duration
		out, err = ParseStream(s.Protocol, resp.Body, f.Assertions, func() { first = firstContent(start) })
		out.FirstContentLatency = first
	} else {
		b, e := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
		if e != nil {
			err = errors.New("response read failed")
		} else {
			out, err = ParseResponse(s.Protocol, resp.StatusCode, resp.Header.Get("Content-Type"), b, f.Assertions)
		}
	}
	if ctx.Err() != nil {
		return out, time.Since(start), ctx.Err()
	}
	if err == nil && r.TargetGuard != nil {
		if e := r.TargetGuard(ctx); e != nil {
			err = errors.New("target changed or identity unavailable")
		}
	}
	return out, time.Since(start), err
}
func hasCheck(checks []Check, c Check) bool {
	for _, x := range checks {
		if x == c {
			return true
		}
	}
	return false
}

// Validate performs pure preflight checks before callers authorize an isolated
// engine. It does not contact the engine or read datasets.
func Validate(r Request) error {
	if len(r.ResourceUID) > 256 || len(r.ExecutionID) > 256 || len(r.ToolVersion) > 256 || len(r.Model) > 1024 || len(r.BaseURL) > 4096 {
		return errors.New("identity, model or URL exceeds limit")
	}
	if r.SchemaVersion != SchemaVersion || r.ResourceUID == "" || r.ExecutionID == "" || r.ToolVersion == "" {
		return errors.New("schema and execution identity required")
	}
	if len(r.Tasks) == 0 || len(r.Tasks) > 64 || len(r.Checks) == 0 {
		return errors.New("bounded tasks and checks required")
	}
	if r.RequestTimeout < 0 || r.StartupTimeout < 0 {
		return errors.New("negative timeout")
	}
	seen := map[string]bool{}
	for _, t := range r.Tasks {
		key := t.Name + "/" + string(t.Protocol)
		if seen[key] {
			return errors.New("duplicate task/protocol")
		}
		seen[key] = true
		s, err := support(r.Engine, r.EngineVersion, t)
		if err != nil {
			return err
		}
		if hasCheck(r.Checks, Performance) && r.Performance.Streaming && !s.Streaming {
			return errors.New("streaming unsupported for task")
		}
		if hasCheck(r.Checks, Quality) && t.Protocol != Chat && t.Protocol != Completion && t.Protocol != ASR {
			return errors.New("quality supports only text and ASR")
		}
		if t.Fixture != nil {
			f := t.Fixture
			total := len(f.Text) + len(f.Audio)
			for _, doc := range f.Documents {
				total += len(doc)
				if !utf8.ValidString(doc) {
					return errors.New("invalid fixture UTF-8")
				}
			}
			if total > maxAudioBytes || !utf8.ValidString(f.Text) {
				return errors.New("fixture exceeds limit or invalid UTF-8")
			}
			if len(f.Text) > 1<<20 || len(f.Audio) > maxAudioBytes || len(f.Documents) > 1000 {
				return errors.New("fixture exceeds limit")
			}
			a := f.Assertions
			if a.ExpectedItems < 0 || a.ExpectedDimensions < 0 || a.ImageWidth < 0 || a.ImageHeight < 0 || a.SampleRate < 0 || a.MinAudioDuration < 0 || a.MaxAudioDuration < 0 {
				return errors.New("negative fixture assertion")
			}
			if t.Protocol == Rerank && (len(f.Documents) == 0 || a.ExpectedItems != len(f.Documents)) {
				return errors.New("rerank fixture count must equal document count")
			}
			if t.Protocol == Embedding && a.ExpectedItems > 1 {
				return errors.New("embedding fixture has exactly one input")
			}
			if t.Protocol == ASR && len(f.Audio) == 0 {
				return errors.New("ASR audio fixture required")
			}
		}
	}
	cseen := map[Check]bool{}
	for _, c := range r.Checks {
		if c != Startup && c != MinimalRequest && c != Quality && c != Performance {
			return errors.New("unsupported check")
		}
		if cseen[c] {
			return errors.New("duplicate check")
		}
		cseen[c] = true
	}
	if hasCheck(r.Checks, Performance) {
		p := r.Performance
		if p.Concurrency < 1 || p.Concurrency > 128 || p.RequestCount < 0 || p.RequestCount > 100000 || p.Duration < 0 || p.Duration > 24*time.Hour || (p.RequestCount == 0) == (p.Duration == 0) {
			return errors.New("performance requires bounded concurrency and exactly one count or duration")
		}
	}
	if hasCheck(r.Checks, Quality) && (r.DatasetRoot == "" || r.DatasetPath == "") {
		return errors.New("quality dataset required")
	}
	_, err := endpoint(r.BaseURL, "/health")
	return err
}

// Run executes task checks sequentially; performance concurrency is internal to
// one task. Numerical quality/performance values never gate success. Error
// messages intentionally omit URLs, response bodies, credentials and datasets.
func Run(ctx context.Context, r Request) (Report, error) {
	report := Report{Identity: r.Identity, FixtureVersion: "builtin-v1", Started: time.Now().UTC(), Results: []CheckResult{}}
	finish := func(runErr error) (Report, error) {
		report.Finished = time.Now().UTC()
		report.Complete = runErr == nil
		if runErr != nil {
			report.Error = runErr.Error()
		}
		if r.ReportDir != "" {
			report.Saved = true
			if err := WriteReport(r.ReportDir, report, r.MaxReportBytes); err != nil {
				report.Saved = false
				report.Complete = false
				report.Error = "report publication failed"
				return report, errors.Join(runErr, err)
			}
		}
		return report, runErr
	}
	if err := Validate(r); err != nil {
		return finish(err)
	}
	var samples []Sample
	if hasCheck(r.Checks, Quality) {
		var manifest DatasetManifest
		var err error
		samples, manifest, err = LoadDataset(r.DatasetRoot, r.DatasetPath)
		if err != nil {
			return finish(errors.New("dataset validation failed"))
		}
		report.Dataset = &manifest
	}
	if hasCheck(r.Checks, Startup) {
		result := CheckResult{Check: Startup, Outcome: NotObserved, Reason: "complete startup evidence unavailable"}
		if r.StartupObserved {
			result.Outcome = Passed
			result.Reason = "startup evidence supplied by execution snapshot"
		}
		report.Results = append(report.Results, result)
	}
	var failures []error
	for _, task := range r.Tasks {
		if err := ctx.Err(); err != nil {
			return finish(err)
		}
		s, _ := support(r.Engine, r.EngineVersion, task)
		f := BuiltinFixture(task.Protocol)
		if task.Fixture != nil {
			f = *task.Fixture
		}
		needed := hasCheck(r.Checks, MinimalRequest) || hasCheck(r.Checks, Quality) || hasCheck(r.Checks, Performance)
		if !needed {
			continue
		}
		obs, _, err := execute(ctx, r, s, f, false)
		result := CheckResult{Task: task.Name, Check: MinimalRequest, Outcome: Passed, Observation: &obs, Dependency: !hasCheck(r.Checks, MinimalRequest)}
		if err != nil {
			result.Outcome = Failed
			result.Reason = err.Error()
			failures = append(failures, fmt.Errorf("%s minimal request failed", task.Name))
		}
		report.Results = append(report.Results, result)
		for _, check := range []Check{Quality, Performance} {
			if !hasCheck(r.Checks, check) {
				continue
			}
			item := CheckResult{Task: task.Name, Check: check, Outcome: Passed}
			if err != nil {
				item.Outcome = Skipped
				item.Reason = "minimal request dependency failed"
				report.Results = append(report.Results, item)
				continue
			}
			if check == Quality {
				q, e := quality(ctx, r, s, f, samples)
				item.Quality = &q
				if e != nil {
					item.Outcome = Failed
					item.Reason = e.Error()
					failures = append(failures, e)
				}
			} else {
				p := performance(ctx, r, s, f)
				item.Performance = &p
				if p.Failed > 0 || p.Completed == 0 || p.LimitReached {
					item.Outcome = Failed
					item.Reason = "performance requests failed or none completed"
					failures = append(failures, errors.New(item.Reason))
				}
			}
			report.Results = append(report.Results, item)
		}
	}
	if ctx.Err() != nil {
		return finish(ctx.Err())
	}
	if report.Dataset != nil {
		_, current, e := LoadDataset(r.DatasetRoot, r.DatasetPath)
		if e != nil || current.SHA256 != report.Dataset.SHA256 {
			failures = append(failures, errors.New("dataset changed during execution"))
		}
	}
	return finish(errors.Join(failures...))
}
func quality(ctx context.Context, r Request, s Support, f Fixture, samples []Sample) (QualityMetrics, error) {
	q := QualityMetrics{Normalization: NormalizationVersion}
	emSum, f1Sum := 0.0, 0.0
	for _, sample := range samples {
		if sample.Task != "" && sample.Task != s.Task {
			continue
		}
		if (s.Protocol == ASR) != (sample.AudioPath != "") {
			return q, errors.New("dataset sample modality mismatch")
		}
		ff := f
		if s.Protocol == ASR {
			b, err := ReadDatasetFile(r.DatasetRoot, sample.AudioPath, maxAudioBytes)
			if err != nil {
				return q, errors.New("dataset audio read failed")
			}
			ff.Audio = b
		} else {
			ff.Text = sample.Input
		}
		obs, _, err := execute(ctx, r, s, ff, false)
		if err != nil {
			return q, errors.New("quality request failed")
		}
		if utf8.RuneCountInString(obs.Text) > 4096 {
			return q, errors.New("quality output exceeds evaluation length limit")
		}
		q.Samples++
		if s.Protocol != ASR {
			em, f1 := TextScores(obs.Text, sample.refs())
			emSum += em
			f1Sum += f1
		} else {
			// ASR selects the reference with minimum total edit count, with stable
			// first-reference tie breaking; CER and WER share the same reference.
			best := int(^uint(0) >> 1)
			var ce, rc, we, rw int
			for _, ref := range sample.refs() {
				a, b, c, d := ASRErrors(obs.Text, ref)
				if a+c < best {
					best = a + c
					ce, rc, we, rw = a, b, c, d
				}
			}
			q.CharacterEdits += ce
			q.ReferenceCharacters += rc
			q.WordEdits += we
			q.ReferenceWords += rw
			if rc == 0 {
				q.EmptyReferences++
			}
		}
	}
	if q.Samples == 0 {
		return q, errors.New("no dataset samples for task")
	}
	if s.Protocol == ASR {
		if q.ReferenceCharacters > 0 {
			x := float64(q.CharacterEdits) / float64(q.ReferenceCharacters)
			q.CER = &x
		}
		if q.ReferenceWords > 0 {
			x := float64(q.WordEdits) / float64(q.ReferenceWords)
			q.WER = &x
		}
	} else {
		em, f1 := emSum/float64(q.Samples), f1Sum/float64(q.Samples)
		q.ExactMatch = &em
		q.TokenF1 = &f1
	}
	return q, nil
}
func percentile(values []time.Duration, p float64) time.Duration {
	if len(values) == 0 {
		return 0
	}
	sort.Slice(values, func(i, j int) bool { return values[i] < values[j] })
	index := max(0, int(float64(len(values))*p+0.999999)-1)
	return values[index]
}
func performance(ctx context.Context, r Request, s Support, f Fixture) PerformanceMetrics {
	p := PerformanceMetrics{NonExclusive: r.Online, Policy: "no warmup; window starts before workers and ends after all requests; failures/timeouts included in completed and latency; throughput=completed/window; tokens and units count successes only"}
	start := time.Now()
	deadline := time.Time{}
	if r.Performance.Duration > 0 {
		deadline = start.Add(r.Performance.Duration)
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	next := 0
	latencies := []time.Duration{}
	first := []time.Duration{}
	tokens := int64(0)
	tokensKnown := true
	units := 0.0
	successful := 0
	for worker := 0; worker < r.Performance.Concurrency; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				if ctx.Err() != nil || next >= 100000 || (!deadline.IsZero() && !time.Now().Before(deadline)) || (r.Performance.RequestCount > 0 && next >= r.Performance.RequestCount) {
					mu.Unlock()
					return
				}
				next++
				mu.Unlock()
				obs, latency, err := execute(ctx, r, s, f, r.Performance.Streaming)
				mu.Lock()
				p.Completed++
				latencies = append(latencies, latency)
				if err != nil {
					p.Failed++
					if errors.Is(err, context.DeadlineExceeded) {
						p.TimedOut++
					}
				} else {
					successful++
					if obs.FirstContentLatency != nil {
						first = append(first, *obs.FirstContentLatency)
					}
					if obs.OutputTokens == nil {
						tokensKnown = false
					} else {
						tokens += *obs.OutputTokens
					}
					switch s.Protocol {
					case Embedding:
						units += float64(obs.Items)
						p.Unit = "vectors/s"
					case Image:
						units += float64(obs.Items)
						p.Unit = "images/s"
					case Speech:
						units += obs.AudioSeconds
						p.Unit = "output audio seconds/s"
					case ASR:
						audio, e := validWAV(f.Audio, Assertions{})
						if e == nil {
							units += audio.AudioSeconds
							p.Unit = "input audio seconds/s"
						}
					}
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if r.Performance.Duration > 0 && next >= 100000 && time.Now().Before(deadline) {
		p.LimitReached = true
		p.NotObserved = append(p.NotObserved, "duration truncated by 100000-request safety limit")
	}
	p.Window = time.Since(start)
	if p.Completed > 0 {
		p.SuccessRate = float64(p.Completed-p.Failed) / float64(p.Completed)
	}
	seconds := p.Window.Seconds()
	if seconds > 0 {
		p.RequestsPerSecond = float64(p.Completed) / seconds
	}
	p.P50 = percentile(latencies, .50)
	p.P90 = percentile(latencies, .90)
	p.P99 = percentile(latencies, .99)
	if len(first) > 0 {
		x := percentile(first, .50)
		p.FirstContentP50 = &x
	} else {
		p.NotObserved = append(p.NotObserved, "first content latency unavailable")
	}
	if (s.Protocol == Chat || s.Protocol == Completion) && tokensKnown && successful > 0 {
		x := float64(tokens) / seconds
		p.OutputTokensPerSecond = &x
	} else {
		p.NotObserved = append(p.NotObserved, "output token throughput unavailable: no reliable engine usage")
	}
	if units > 0 {
		x := units / seconds
		p.UnitsPerSecond = &x
		if s.Protocol == ASR || s.Protocol == Speech {
			rtf := seconds / units
			p.RealTimeFactor = &rtf
		}
	}
	return p
}
