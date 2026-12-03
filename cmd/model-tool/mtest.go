package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	api "github.com/kcrow-io/model-manager/api/v1alpha1"
	"github.com/kcrow-io/model-manager/internal/controller"
	"github.com/kcrow-io/model-manager/internal/mtest"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

func runMTest(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("mtest", flag.ContinueOnError)
	input := flags.String("request", "", "Input JSON")
	dir := flags.String("report-dir", "", "Report directory")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *input == "" || len(flags.Args()) != 0 {
		return errors.New("--request is required; positional arguments are not supported")
	}
	var req mtest.Request
	if err := readRequest(*input, &req); err != nil {
		return err
	}
	if *dir != "" {
		req.ReportDir = *dir
	}
	report, err := mtest.Run(ctx, req)
	if encodeErr := json.NewEncoder(os.Stdout).Encode(report); encodeErr != nil {
		return errors.Join(err, encodeErr)
	}
	return err
}

func executionDigest(ex api.ExecutionSnapshot) string {
	data, _ := json.Marshal(ex)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func validateAuthorization(req controller.TestExecutionRequest, auth api.ExecutionAuthorization) error {
	if auth.AttemptID != req.AttemptID || auth.RuntimeRevision != req.Execution.RuntimeRevision || auth.SnapshotDigest != executionDigest(req.Execution) || auth.AuthorizedAt.IsZero() {
		return errors.New("execution authorization identity mismatch")
	}
	return nil
}

func waitAuthorization(ctx context.Context, client kubernetes.Interface, req controller.TestExecutionRequest) (api.ExecutionAuthorization, error) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		cm, err := client.CoreV1().ConfigMaps(req.Namespace).Get(ctx, req.AuthorizationName, metav1.GetOptions{})
		if err == nil {
			var auth api.ExecutionAuthorization
			if cm.Immutable == nil || !*cm.Immutable {
				return auth, errors.New("authorization ConfigMap is not immutable")
			}
			if err = json.Unmarshal([]byte(cm.Data["authorization.json"]), &auth); err != nil {
				return auth, errors.New("invalid authorization JSON")
			}
			return auth, validateAuthorization(req, auth)
		}
		if !apierrors.IsNotFound(err) {
			return api.ExecutionAuthorization{}, err
		}
		select {
		case <-ctx.Done():
			return api.ExecutionAuthorization{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

func execute(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("execute", flag.ContinueOnError)
	input := flags.String("request", "", "Controller execution request")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *input == "" || len(flags.Args()) != 0 {
		return errors.New("--request is required; positional arguments are not supported")
	}
	var req controller.TestExecutionRequest
	if err := readRequest(*input, &req); err != nil {
		return err
	}
	if req.SchemaVersion != "modeltest/v1" || req.ResourceUID == "" || req.AttemptID == "" || req.Namespace == "" || req.ResultName == "" || req.AuthorizationName == "" || req.Deadline.IsZero() || req.Execution.RuntimeRevision == "" || req.ToolImageDigest == "" || req.ToolImageDigest != req.Execution.ToolImageDigest {
		return errors.New("invalid controller execution identity or deadline")
	}
	deadlineCtx, deadlineCancel := context.WithDeadline(ctx, req.Deadline.Time)
	defer deadlineCancel()
	runCtx, cancel := context.WithCancelCause(deadlineCtx)
	defer cancel(nil)
	report, runErr := executeAuthorized(runCtx, cancel, req)
	if cause := context.Cause(runCtx); cause != nil {
		runErr = errors.Join(runErr, cause)
	}
	if !report.Saved {
		report.Identity = mtest.Identity{SchemaVersion: mtest.SchemaVersion, ResourceUID: req.ResourceUID, ExecutionID: req.AttemptID, ToolVersion: req.ToolImageDigest}
		if report.Started.IsZero() {
			report.Started = time.Now().UTC()
		}
		report.Finished = time.Now().UTC()
		if runErr != nil {
			report.Error = boundedMessage(runErr.Error())
		}
		report.Saved = true
		if err := mtest.WriteReport("/output", report, 0); err != nil {
			report.Saved = false
			runErr = errors.Join(runErr, err)
		}
	}
	logCtx, logCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	logArtifact := archiveEngineLog(logCtx, req)
	logCancel()
	result := executionResult(req, report, runErr)
	result.Artifacts = append(result.Artifacts, logArtifact)
	// Publication has its own small cleanup budget, never a fresh execution deadline.
	publishCtx, publishCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer publishCancel()
	if err := submitResult(publishCtx, req.Namespace, req.ResultName, result, nil); err != nil {
		return errors.Join(runErr, fmt.Errorf("result publication failed: %w", err))
	}
	return runErr
}

func executeAuthorized(ctx context.Context, cancel context.CancelCauseFunc, req controller.TestExecutionRequest) (mtest.Report, error) {
	client, err := kubeClient()
	if err != nil {
		return mtest.Report{}, err
	}
	auth, err := waitAuthorization(ctx, client, req)
	if err != nil {
		return mtest.Report{}, err
	}
	bridged, err := bridgeExecutionRequest(req)
	if err != nil {
		return mtest.Report{}, err
	}
	if bridged.Online {
		guard := func(checkCtx context.Context) error {
			ref := req.Execution.TargetPodRef
			if ref == nil || ref.Name == "" || ref.UID == "" || req.TargetPodIP == "" || (ref.Namespace != "" && ref.Namespace != req.Namespace) {
				return errors.New("TargetChanged: missing fixed Pod identity")
			}
			pod, getErr := client.CoreV1().Pods(req.Namespace).Get(checkCtx, ref.Name, metav1.GetOptions{})
			if getErr != nil {
				return errors.New("TargetChanged: target Pod identity unavailable")
			}
			if pod.UID != ref.UID || pod.Status.PodIP != req.TargetPodIP || !pod.DeletionTimestamp.IsZero() || !podReady(pod) {
				return errors.New("TargetChanged: target Pod UID, IP or readiness changed")
			}
			return nil
		}
		bridged.TargetGuard = func(checkCtx context.Context) error {
			checkCtx, checkCancel := context.WithTimeout(checkCtx, 5*time.Second)
			defer checkCancel()
			err := guard(checkCtx)
			if err != nil {
				cancel(err)
			}
			return err
		}
		if err = bridged.TargetGuard(ctx); err != nil {
			return mtest.Report{}, err
		}
		monitorCtx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		defer func() { stop(); <-done }()
		go func() {
			defer close(done)
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-monitorCtx.Done():
					return
				case <-ticker.C:
					checkCtx, checkCancel := context.WithTimeout(monitorCtx, 5*time.Second)
					err := guard(checkCtx)
					checkCancel()
					if err != nil {
						if monitorCtx.Err() == nil {
							cancel(err)
						}
						return
					}
				}
			}
		}()
	}
	if err = mtest.Validate(bridged); err != nil {
		return mtest.Report{}, err
	}
	// The launcher sees only a fully committed authorization file.
	if err = writeJSON("/control/authorized", auth); err != nil {
		return mtest.Report{}, err
	}
	if !bridged.Online {
		if err = waitEngine(ctx, req.BaseURL, bridged.StartupTimeout); err != nil {
			return mtest.Report{}, err
		}
		cm, getErr := client.CoreV1().ConfigMaps(req.Namespace).Get(ctx, req.AuthorizationName, metav1.GetOptions{})
		if getErr != nil {
			return mtest.Report{}, getErr
		}
		var self corev1.ObjectReference
		if json.Unmarshal([]byte(cm.Data["selfPod.json"]), &self) == nil && self.Name != "" && self.UID != "" && self.Namespace == req.Namespace {
			pod, getErr := client.CoreV1().Pods(req.Namespace).Get(ctx, self.Name, metav1.GetOptions{})
			if getErr != nil {
				return mtest.Report{}, getErr
			}
			if pod.UID != self.UID || !pod.DeletionTimestamp.IsZero() {
				return mtest.Report{}, errors.New("isolated executor Pod identity changed")
			}
			for _, status := range pod.Status.InitContainerStatuses {
				if status.Name == "engine" && status.State.Running != nil && status.RestartCount == 0 {
					bridged.StartupObserved = true
				}
			}
		}
	}
	return mtest.Run(ctx, bridged)
}

func waitEngine(ctx context.Context, baseURL string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := &http.Client{Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/health", nil)
		if err != nil {
			return errors.New("invalid engine health URL")
		}
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("engine startup readiness: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func bridgeExecutionRequest(req controller.TestExecutionRequest) (mtest.Request, error) {
	r := mtest.Request{Identity: mtest.Identity{SchemaVersion: mtest.SchemaVersion, ResourceUID: req.ResourceUID, ExecutionID: req.AttemptID, ToolVersion: req.ToolImageDigest}, Engine: string(req.Execution.Runtime.Engine), EngineVersion: "v0.32.0", BaseURL: req.BaseURL, Model: req.ServedModelName, ReportDir: "/output", Online: req.Spec.Mode != "Isolated"}
	// v0.32.0 is the fixed executor protocol contract, not a version inferred from a digest.
	if r.Online && req.BaseURL != "http://"+net.JoinHostPort(req.TargetPodIP, "8000") {
		return r, errors.New("online URL does not address the fixed Pod IP")
	}
	if !r.Online && req.BaseURL != "http://127.0.0.1:8000" {
		return r, errors.New("isolated URL must address the local engine")
	}
	var err error
	parseTimeout := func(value api.PositiveDuration, fallback time.Duration) (time.Duration, error) {
		if value == "" {
			return fallback, nil
		}
		d, err := time.ParseDuration(string(value))
		if err != nil || d <= 0 {
			return 0, errors.New("invalid execution timeout")
		}
		return d, nil
	}
	if r.RequestTimeout, err = parseTimeout(req.Spec.Timeout.Request, 2*time.Minute); err != nil {
		return r, err
	}
	if r.StartupTimeout, err = parseTimeout(req.Spec.Timeout.Startup, 20*time.Minute); err != nil {
		return r, err
	}
	for _, check := range req.Spec.Checks {
		r.Checks = append(r.Checks, mtest.Check(check))
	}
	if len(r.Checks) == 0 {
		r.Checks = []mtest.Check{mtest.MinimalRequest}
	}
	if req.Spec.Dataset != nil {
		r.DatasetRoot = "/dataset"
		r.DatasetPath = string(req.Spec.Dataset.Path)
	}
	if p := req.Spec.Performance; p != nil {
		r.Performance = mtest.PerformanceConfig{Concurrency: int(p.Concurrency), Streaming: p.Streaming}
		if r.Performance.Concurrency == 0 {
			r.Performance.Concurrency = 1
		}
		if p.RequestCount != nil {
			if *p.RequestCount < 1 || *p.RequestCount > 100000 {
				return r, errors.New("request count out of executor bounds")
			}
			r.Performance.RequestCount = int(*p.RequestCount)
		}
		if p.Duration != nil {
			if r.Performance.Duration, err = time.ParseDuration(string(*p.Duration)); err != nil {
				return r, err
			}
		}
	}
	for _, capability := range req.Execution.Tasks {
		task := mtest.TaskSpec{Name: string(capability.Task), Protocol: mtest.Protocol(capability.API)}
		for _, m := range capability.InputModalities {
			task.InputModalities = append(task.InputModalities, string(m))
		}
		for _, m := range capability.OutputModalities {
			task.OutputModalities = append(task.OutputModalities, string(m))
		}
		for _, f := range req.Spec.Fixtures {
			if f.Task != capability.Task {
				continue
			}
			if task.Fixture != nil {
				return r, errors.New("multiple fixtures for one task are unsupported")
			}
			if f.ImagePath != nil {
				return r, errors.New("image fixture input unsupported by fixed executor")
			}
			fixture := mtest.BuiltinFixture(task.Protocol)
			if f.TextInput != "" {
				fixture.Text = f.TextInput
			}
			if f.Documents != nil {
				fixture.Documents = f.Documents
			}
			if f.AudioPath != nil {
				fixture.Audio, err = mtest.ReadDatasetFile("/dataset", string(*f.AudioPath), 16<<20)
				if err != nil {
					return r, errors.New("audio fixture path unavailable, unsafe or exceeds limit")
				}
			}
			if a := f.Assertions; a != nil {
				set := func(value *int32, out *int) {
					if value != nil {
						*out = int(*value)
					}
				}
				set(a.ExpectedDimensions, &fixture.Assertions.ExpectedDimensions)
				set(a.ExpectedItems, &fixture.Assertions.ExpectedItems)
				set(a.ImageWidth, &fixture.Assertions.ImageWidth)
				set(a.ImageHeight, &fixture.Assertions.ImageHeight)
				set(a.SampleRate, &fixture.Assertions.SampleRate)
			}
			task.Fixture = &fixture
		}
		r.Tasks = append(r.Tasks, task)
	}
	return r, nil
}

func decimal(value float64) *api.MetricValue {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return nil
	}
	v := api.MetricValue(strconv.FormatFloat(value, 'g', -1, 64))
	return &v
}
func optionalDecimal(value *float64) *api.MetricValue {
	if value == nil {
		return nil
	}
	return decimal(*value)
}
func millis(value time.Duration) *api.MetricValue {
	return decimal(float64(value) / float64(time.Millisecond))
}
func missing(messages []string) []api.Diagnostic {
	var out []api.Diagnostic
	for _, message := range messages {
		if len(out) == 64 {
			break
		}
		out = append(out, api.Diagnostic{Code: "NotObserved", Message: boundedMessage(message)})
	}
	return out
}
func boundedMessage(message string) string {
	if len(message) > 2048 {
		return message[:2048]
	}
	return message
}

func mapCheckResult(item mtest.CheckResult) api.TestCheckResult {
	result := api.TestCheckResult{Task: api.TaskType(item.Task), Check: api.TestCheck(item.Check), Outcome: api.CheckOutcome(item.Outcome), Dependency: item.Dependency, Message: boundedMessage(item.Reason)}
	if item.Reason != "" {
		result.Reason = "ExecutorObservation"
	}
	if item.Observation != nil {
		result.Unobserved = missing(item.Observation.NotObserved)
	}
	if q := item.Quality; q != nil {
		result.Quality = &api.QualityMetrics{EvaluatedSamples: int64(q.Samples), NormalizationVersion: q.Normalization, ExactMatch: optionalDecimal(q.ExactMatch), TokenF1: optionalDecimal(q.TokenF1), CER: optionalDecimal(q.CER), WER: optionalDecimal(q.WER)}
	}
	if p := item.Performance; p != nil {
		window := decimal(p.Window.Seconds())
		perf := &api.PerformanceMetrics{CompletedRequests: int64(p.Completed), FailedRequests: int64(p.Failed), TimedOutRequests: int64(p.TimedOut), WindowSeconds: *window, NonExclusive: p.NonExclusive, SuccessRate: decimal(p.SuccessRate), RequestsPerSecond: decimal(p.RequestsPerSecond), OutputTokensPerSecond: optionalDecimal(p.OutputTokensPerSecond), RealTimeFactor: optionalDecimal(p.RealTimeFactor)}
		if p.Completed > 0 {
			perf.LatencyMilliseconds = &api.LatencyMetrics{P50: millis(p.P50), P90: millis(p.P90), P99: millis(p.P99)}
		}
		if p.FirstContentP50 != nil {
			perf.FirstContentMilliseconds = &api.LatencyMetrics{P50: millis(*p.FirstContentP50)}
		}
		switch item.Task {
		case "Embedding":
			perf.VectorsPerSecond = optionalDecimal(p.UnitsPerSecond)
		case "ImageGeneration":
			perf.ImagesPerSecond = optionalDecimal(p.UnitsPerSecond)
		}
		// Audio unit throughput is not a total input/output duration: never relabel it.
		if p.UnitsPerSecond != nil && (item.Task == "ASR" || item.Task == "TTS") {
			result.Unobserved = append(result.Unobserved, api.Diagnostic{Code: "AudioDurationNotObserved", Message: "Only audio seconds/s throughput was measured; total input/output audio duration is unavailable in the summary schema"})
		}
		result.Performance = perf
		result.Unobserved = append(result.Unobserved, missing(p.NotObserved)...)
		if len(result.Unobserved) > 64 {
			result.Unobserved = result.Unobserved[:64]
		}
	}
	return result
}

func archiveEngineLog(ctx context.Context, req controller.TestExecutionRequest) api.ResultArtifact {
	artifact := api.ResultArtifact{Path: api.RelativePath(filepath.Join("tests", req.ResourceUID, "engine.log")), Kind: "Log", Reason: "LogArchivalUnavailable"}
	if req.Spec.Mode != "Isolated" {
		artifact.Reason = "OnlineLogsNotObserved"
		return artifact
	}
	client, err := kubeClient()
	if err != nil {
		return artifact
	}
	cm, err := client.CoreV1().ConfigMaps(req.Namespace).Get(ctx, req.AuthorizationName, metav1.GetOptions{})
	if err != nil {
		return artifact
	}
	var self corev1.ObjectReference
	if json.Unmarshal([]byte(cm.Data["selfPod.json"]), &self) != nil || self.Name == "" || self.UID == "" || self.Namespace != req.Namespace {
		return artifact
	}
	pod, err := client.CoreV1().Pods(req.Namespace).Get(ctx, self.Name, metav1.GetOptions{})
	if err != nil || pod.UID != self.UID {
		artifact.Reason = "LogPodIdentityUnavailable"
		return artifact
	}
	limit := int64(64 << 10)
	stream, err := client.CoreV1().Pods(req.Namespace).GetLogs(self.Name, &corev1.PodLogOptions{Container: "engine", LimitBytes: &limit}).Stream(ctx)
	if err != nil {
		return artifact
	}
	defer stream.Close()
	data, err := io.ReadAll(io.LimitReader(stream, limit+1))
	if err != nil {
		return artifact
	}
	if int64(len(data)) >= limit {
		artifact.Truncated = true
		artifact.Reason = "LogLimitReached"
		if int64(len(data)) > limit {
			data = data[:limit]
		}
	}
	root, err := os.OpenRoot("/output")
	if err != nil {
		return artifact
	}
	defer root.Close()
	file, err := root.OpenFile(".engine.log.tmp", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return artifact
	}
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		return artifact
	}
	if err = root.Rename(".engine.log.tmp", "engine.log"); err != nil {
		return artifact
	}
	sum := sha256.Sum256(data)
	artifact.Digest = hex.EncodeToString(sum[:])
	artifact.SizeBytes = int64(len(data))
	// Logs are a bounded point-in-time observation; the sidecar can still emit after capture.
	artifact.Complete = false
	if !artifact.Truncated {
		artifact.Reason = "LiveLogSnapshot"
	}
	return artifact
}

func readSavedReport() ([]byte, error) {
	root, err := os.OpenRoot("/output")
	if err != nil {
		return nil, err
	}
	defer root.Close()
	info, err := root.Lstat("report.json")
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 8<<20 {
		return nil, errors.New("unsafe or oversized saved report")
	}
	file, err := root.Open("report.json")
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, (8<<20)+1))
	if len(data) > 8<<20 {
		return nil, errors.New("saved report exceeds size limit")
	}
	return data, err
}

func executionResult(req controller.TestExecutionRequest, report mtest.Report, runErr error) controller.TestExecutionResult {
	result := controller.TestExecutionResult{SchemaVersion: req.SchemaVersion, ResourceUID: req.ResourceUID, AttemptID: req.AttemptID, ToolImageDigest: req.ToolImageDigest, RuntimeRevision: req.Execution.RuntimeRevision, SnapshotDigest: executionDigest(req.Execution), Phase: "Succeeded", Results: []api.TestCheckResult{}, Artifacts: []api.ResultArtifact{}}
	for _, item := range report.Results {
		result.Results = append(result.Results, mapCheckResult(item))
		if item.Outcome == mtest.Failed {
			result.Phase = "Failed"
		}
	}
	if runErr != nil {
		result.Phase = "Failed"
		result.Results = append(result.Results, api.TestCheckResult{Check: "MinimalRequest", Outcome: "Failed", Reason: "ExecutionFailed", Message: boundedMessage(runErr.Error())})
	}
	path := filepath.Join("tests", req.ResourceUID, "report.json")
	artifact := api.ResultArtifact{Path: api.RelativePath(path), Kind: "Report", Complete: false, Reason: "ReportMissingOrIncomplete"}
	if report.Saved {
		// Saved is executor evidence; verify the actual bytes before claiming publication.
		data, err := readSavedReport()
		if err == nil {
			sum := sha256.Sum256(data)
			result.Digest = hex.EncodeToString(sum[:])
			result.ReportPath = path
			artifact.Digest = result.Digest
			artifact.SizeBytes = int64(len(data))
			artifact.Complete = report.Complete
			if artifact.Complete {
				artifact.Reason = ""
			}
		}
	}
	result.Complete = report.Complete && report.Saved && artifact.Complete
	if !result.Complete {
		result.Phase = "Failed"
	}
	result.Artifacts = append(result.Artifacts, artifact)
	return result
}
