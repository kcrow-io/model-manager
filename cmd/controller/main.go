package main

import (
	"context"
	"errors"
	"flag"
	"os"
	"strings"

	api "github.com/kcrow-io/model-manager/api/v1alpha1"
	controllers "github.com/kcrow-io/model-manager/internal/controller"
	engine "github.com/kcrow-io/model-manager/internal/runtime"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

func main() {
	var metrics, health, toolImage string
	var leader bool
	flag.StringVar(&metrics, "metrics-bind-address", ":8080", "Metrics listener")
	flag.StringVar(&health, "health-probe-bind-address", ":8081", "Health listener")
	flag.StringVar(&toolImage, "tool-image", "", "Immutable model-tool image reference (name@sha256:digest)")
	flag.BoolVar(&leader, "leader-elect", false, "Enable leader election")
	logging := zap.Options{}
	logging.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&logging)))
	scheme := runtime.NewScheme()
	must := func(err error) {
		if err != nil {
			ctrl.Log.Error(err, "controller setup failed")
			os.Exit(1)
		}
	}
	if !strings.Contains(toolImage, "@sha256:") {
		must(errors.New("--tool-image must specify an immutable name@sha256:digest"))
	}
	_, imageErr := engine.ResolveImage(context.Background(), toolImage)
	must(imageErr)
	must(clientgoscheme.AddToScheme(scheme))
	must(api.AddToScheme(scheme))
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{Scheme: scheme, Metrics: metricsserver.Options{BindAddress: metrics}, HealthProbeBindAddress: health, LeaderElection: leader, LeaderElectionID: "model-manager.models.modelmanager.io"})
	must(err)
	must((&controllers.ModelArtifactReconciler{Client: mgr.GetClient(), Scheme: scheme, ToolImage: toolImage}).SetupWithManager(mgr))
	must((&controllers.ModelDeployReconciler{Client: mgr.GetClient(), Scheme: scheme}).SetupWithManager(mgr))
	must((&controllers.ModelTestReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Scheme: scheme, ToolImage: toolImage}).SetupWithManager(mgr))
	must(mgr.AddHealthzCheck("healthz", healthz.Ping))
	must(mgr.AddReadyzCheck("readyz", healthz.Ping))
	must(mgr.Start(ctrl.SetupSignalHandler()))
}
