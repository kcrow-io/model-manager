package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/kcrow-io/model-manager/internal/artifact"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "model-tool:", err)
		os.Exit(1)
	}
}

func readRequest(path string, out any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	dec := json.NewDecoder(io.LimitReader(f, 2<<20))
	dec.DisallowUnknownFields()
	if err = dec.Decode(out); err != nil {
		return err
	}
	if err = dec.Decode(new(any)); err != io.EOF {
		return errors.New("request must contain exactly one JSON object")
	}
	return nil
}

func run(ctx context.Context, args []string) error {
	if filepath.Base(os.Args[0]) == "launcher" {
		return launcher(ctx, args)
	}
	if len(args) == 0 {
		return errors.New("expected a subcommand; use model-tool --help")
	}
	switch args[0] {
	case "help", "--help", "-h":
		fmt.Fprintln(os.Stdout, `Usage: model-tool <command> [flags]

Artifact commands (Go-native HuggingFace / ModelScope clients):
  resolve         Resolve a source revision to an immutable commit
  download        Download a complete pinned repository into staging
  scan            Statically inspect files and produce a manifest
  publish         Verify and atomically publish the staged artifact

Test commands:
  mtest           Run model checks and write reports
  execute         Run a controller-authorized test
  prepare-output  Create an isolated test report directory
  install-helper  Install this binary as the engine launcher
  launcher        Wait for authorization, then exec the engine

Use model-tool <command> --help for command flags.`)
		return nil
	case "launcher":
		return launcher(ctx, args[1:])
	case "install-helper":
		return installHelper(args[1:])
	case "prepare-output":
		return prepareOutput(args[1:])
	case "execute":
		return execute(ctx, args[1:])
	case "mtest":
		return runMTest(ctx, args[1:])
	case "resolve", "download", "scan", "publish":
	default:
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	request := flags.String("request", "", "Input JSON")
	output := flags.String("output", "", "Output directory or scan JSON file")
	resultCM := flags.String("result-configmap", "", "Pre-created result ConfigMap")
	namespace := flags.String("namespace", "", "Namespace")
	errorsOnly := flags.Bool("report-errors-only", false, "Publish only failures from preparation init steps")
	credentials := flags.String("credentials-file", "", "Source credential file")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if *request == "" || len(flags.Args()) != 0 {
		return errors.New("--request is required; positional arguments are not supported")
	}
	var result any
	var err error
	switch args[0] {
	case "resolve":
		var req artifact.ResolveRequest
		err = readRequest(*request, &req)
		if err == nil {
			result, err = artifact.Resolve(ctx, req, *credentials)
		}
	case "download":
		var req artifact.DownloadRequest
		err = readRequest(*request, &req)
		if err == nil {
			if *output != "" {
				req.WorkDir = *output
			}
			if *credentials != "" {
				req.CredentialsFile = *credentials
			}
			result, err = artifact.Download(ctx, req)
		}
	case "scan":
		var req artifact.ScanRequest
		err = readRequest(*request, &req)
		if err == nil {
			result, err = artifact.Scan(ctx, req)
		}
	case "publish":
		var req artifact.PublishRequest
		err = readRequest(*request, &req)
		if err == nil {
			if *output != "" {
				req.WorkDir = *output
			}
			result, err = artifact.Publish(ctx, req)
		}
	default:
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
	if *resultCM != "" && (!*errorsOnly || err != nil) {
		// The API summary is bounded. Detailed manifests stay on the artifact volume.
		if reportErr := submitResult(ctx, *namespace, *resultCM, result, err); reportErr != nil {
			return fmt.Errorf("result publication failed: %w", reportErr)
		}
	} else if err == nil {
		if args[0] == "scan" && *output != "" {
			err = writeJSON(*output, result)
		} else {
			err = json.NewEncoder(os.Stdout).Encode(result)
		}
	}
	return err
}
