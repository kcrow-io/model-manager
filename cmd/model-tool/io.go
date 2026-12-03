package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func writeJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(data) > 8<<20 {
		return errors.New("report exceeds 8 MiB")
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".result-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp, path)
}

func kubeClient() (kubernetes.Interface, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}
	return kubernetes.NewForConfig(cfg)
}
func submitResult(ctx context.Context, namespace, name string, result any, runErr error) error {
	client, err := kubeClient()
	if err != nil {
		return err
	}
	cm, err := client.CoreV1().ConfigMaps(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if cm.Immutable != nil && *cm.Immutable {
		return errors.New("result already frozen")
	}
	cm.Data = map[string]string{}
	if runErr != nil {
		// Source client errors are deliberately redacted; credentials must never be copied here.
		text := runErr.Error()
		if len(text) > 2048 {
			text = text[:2048]
		}
		cm.Data["error"] = text
	} else {
		data, err := json.Marshal(result)
		if err != nil {
			return err
		}
		if len(data) > 512<<10 {
			return errors.New("result summary exceeds 512 KiB")
		}
		cm.Data["result.json"] = string(data)
	}
	frozen := true
	cm.Immutable = &frozen
	_, err = client.CoreV1().ConfigMaps(namespace).Update(ctx, cm, metav1.UpdateOptions{})
	return err
}

func installHelper(args []string) error {
	flags := flag.NewFlagSet("install-helper", flag.ContinueOnError)
	destination := flags.String("destination", "/control/launcher", "Destination")
	if err := flags.Parse(args); err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	src, err := os.Open(self)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(*destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0555)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	closeErr := dst.Close()
	if err != nil {
		return err
	}
	return closeErr
}

var uidPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]{0,127}$`)

func prepareOutput(args []string) error {
	flags := flag.NewFlagSet("prepare-output", flag.ContinueOnError)
	root := flags.String("root", "/reports-root", "Volume root")
	uid := flags.String("uid", "", "Test UID")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if !uidPattern.MatchString(*uid) {
		return errors.New("invalid test UID")
	}
	// os.Root pins resolution to the volume and refuses links escaping it.
	r, err := os.OpenRoot(*root)
	if err != nil {
		return err
	}
	defer r.Close()
	for _, p := range []string{"tests", filepath.Join("tests", *uid)} {
		info, err := r.Lstat(p)
		if os.IsNotExist(err) {
			if err = r.Mkdir(p, 0770); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("unsafe report directory %q", p)
		}
	}
	return nil
}

func launcher(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("launcher", flag.ContinueOnError)
	authorization := flags.String("authorization", "/control/authorized", "Authorization file")
	if err := flags.Parse(args); err != nil {
		return err
	}
	command := flags.Args()
	if len(command) == 0 {
		return errors.New("missing engine command")
	}
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		info, err := os.Lstat(*authorization)
		if err == nil {
			if !info.Mode().IsRegular() {
				return errors.New("unsafe authorization file")
			}
			break
		}
		if !os.IsNotExist(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	// exec replaces PID 1 so Kubernetes signals go directly to the engine.
	executable, err := exec.LookPath(command[0])
	if err != nil {
		return err
	}
	return syscall.Exec(executable, command, os.Environ())
}

// Used by executor checks to reject stale or replaced targets.
func podReady(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}
