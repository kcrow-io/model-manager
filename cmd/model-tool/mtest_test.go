package main

import (
	"math"
	"testing"
	"time"

	api "github.com/kcrow-io/model-manager/api/v1alpha1"
	"github.com/kcrow-io/model-manager/internal/controller"
	"github.com/kcrow-io/model-manager/internal/mtest"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestExecutionBridgeIdentityAndMetrics(t *testing.T) {
	req := controller.TestExecutionRequest{AttemptID: "attempt", BaseURL: "http://127.0.0.1:8000", Spec: api.ModelTestSpec{Mode: "Isolated"}, Execution: api.ExecutionSnapshot{RuntimeRevision: "revision", Tasks: []api.ServingCapability{{Task: "TextGeneration", API: "OpenAIChat", InputModalities: []api.Modality{"Text"}, OutputModalities: []api.Modality{"Text"}}}}}
	auth := api.ExecutionAuthorization{AttemptID: req.AttemptID, RuntimeRevision: req.Execution.RuntimeRevision, SnapshotDigest: executionDigest(req.Execution), AuthorizedAt: metav1.Now()}
	if err := validateAuthorization(req, auth); err != nil {
		t.Fatal(err)
	}
	auth.AttemptID = "stale"
	if validateAuthorization(req, auth) == nil {
		t.Fatal("accepted stale authorization")
	}
	bridged, err := bridgeExecutionRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if bridged.StartupObserved || bridged.ReportDir != "/output" || bridged.EngineVersion != "v0.32.0" || bridged.Tasks[0].Protocol != mtest.Chat {
		t.Fatalf("incorrect request bridge: %+v", bridged)
	}
	req.Spec.Mode = "Online"
	if _, err = bridgeExecutionRequest(req); err == nil {
		t.Fatal("accepted online Service/local URL")
	}
	score := 0.125
	first := 1500 * time.Microsecond
	mapped := mapCheckResult(mtest.CheckResult{Task: "TextGeneration", Check: mtest.Performance, Outcome: mtest.Passed, Quality: &mtest.QualityMetrics{Samples: 2, ExactMatch: &score}, Performance: &mtest.PerformanceMetrics{Completed: 1, Window: time.Second, P50: 2500 * time.Microsecond, FirstContentP50: &first, NotObserved: []string{"output tokens unavailable"}}})
	if string(*mapped.Quality.ExactMatch) != "0.125" || string(*mapped.Performance.LatencyMilliseconds.P50) != "2.5" || string(*mapped.Performance.FirstContentMilliseconds.P50) != "1.5" {
		t.Fatalf("decimal/unit mapping lost precision: %+v", mapped)
	}
	if mapped.Performance.OutputTokensPerSecond != nil || len(mapped.Unobserved) != 1 || mapped.Performance.LatencyMilliseconds.P95 != nil {
		t.Fatal("fabricated missing observation")
	}
	if decimal(math.NaN()) != nil || decimal(math.Inf(1)) != nil {
		t.Fatal("non-finite metric published")
	}
	result := executionResult(req, mtest.Report{Complete: true}, nil)
	if result.Complete || result.Phase != "Failed" || result.Artifacts[0].Complete {
		t.Fatal("unsaved report presented as complete")
	}
}
