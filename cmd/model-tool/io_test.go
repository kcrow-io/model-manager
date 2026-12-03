package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPrepareOutputRejectsSymlink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "tests")); err != nil {
		t.Fatal(err)
	}
	if err := prepareOutput([]string{"--root", root, "--uid", "test-uid"}); err == nil {
		t.Fatal("accepted symlink")
	}
}
func TestPrepareOutputAndAtomicJSON(t *testing.T) {
	root := t.TempDir()
	for range 2 {
		if err := prepareOutput([]string{"--root", root, "--uid", "test-uid"}); err != nil {
			t.Fatal(err)
		}
	}
	target := filepath.Join(root, "tests", "test-uid", "report.json")
	if err := writeJSON(target, map[string]string{"ok": "yes"}); err != nil {
		t.Fatal(err)
	}
	var result map[string]string
	if err := readRequest(target, &result); err != nil {
		t.Fatal(err)
	}
	if result["ok"] != "yes" {
		t.Fatal(result)
	}
	if err := prepareOutput([]string{"--root", root, "--uid", "../escape"}); err == nil {
		t.Fatal("accepted traversal")
	}
}
func TestLauncherCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	if err := launcher(ctx, []string{"--authorization", filepath.Join(t.TempDir(), "missing"), "--", "nonexistent"}); err == nil {
		t.Fatal("expected cancelled gate")
	}
}
