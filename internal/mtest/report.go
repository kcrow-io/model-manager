package mtest

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
)

// WriteReport publishes an all-or-nothing report in an already-created,
// per-test mount directory. No credentials, raw response bytes or logs are
// retained. Refusing oversized output preserves any earlier complete report.
func WriteReport(dir string, report Report, maxBytes int64) error {
	if maxBytes == 0 {
		maxBytes = 4 << 20
	}
	if maxBytes < 1024 || maxBytes > 16<<20 {
		return errors.New("invalid report byte limit")
	}
	b, err := json.Marshal(report)
	if err != nil {
		return errors.New("report encoding failed")
	}
	if int64(len(b))+1 > maxBytes {
		return errors.New("report exceeds byte limit")
	}
	b = append(b, '\n')
	root, err := os.OpenRoot(dir)
	if err != nil {
		return errors.New("report directory unavailable")
	}
	defer root.Close()
	if info, e := root.Lstat("report.json"); e == nil && !info.Mode().IsRegular() {
		return errors.New("unsafe report destination")
	} else if e != nil && !os.IsNotExist(e) {
		return errors.New("report destination unavailable")
	}
	var random [12]byte
	if _, err = rand.Read(random[:]); err != nil {
		return errors.New("report temporary name failed")
	}
	name := ".report-" + hex.EncodeToString(random[:]) + ".tmp"
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return errors.New("report temporary write failed")
	}
	defer root.Remove(name)
	if n, e := f.Write(b); e != nil || n != len(b) {
		f.Close()
		return errors.New("report write failed")
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return errors.New("report sync failed")
	}
	if err = f.Close(); err != nil {
		return errors.New("report close failed")
	}
	if err = root.Rename(name, "report.json"); err != nil {
		return errors.New("report atomic publication failed")
	}
	directory, err := root.Open(".")
	if err != nil {
		return errors.New("report directory sync unavailable")
	}
	defer directory.Close()
	if err = directory.Sync(); err != nil {
		return errors.New("report directory sync failed")
	}
	return nil
}

// WriteLog safely writes a bounded diagnostic stream and explicitly returns
// truncation. Callers must redact credentials before supplying input. Engine
// response bodies are deliberately never passed here by Run.
func WriteLog(dir string, input io.Reader, maxBytes int64) (truncated bool, err error) {
	if maxBytes < 0 || maxBytes > 1<<20 {
		return false, errors.New("invalid log byte limit")
	}
	b, err := io.ReadAll(io.LimitReader(input, maxBytes+1))
	if err != nil {
		return false, errors.New("log read failed")
	}
	truncated = int64(len(b)) > maxBytes
	if truncated {
		b = b[:maxBytes]
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return truncated, errors.New("log directory unavailable")
	}
	defer root.Close()
	var random [12]byte
	if _, err = rand.Read(random[:]); err != nil {
		return truncated, err
	}
	name := ".log-" + hex.EncodeToString(random[:]) + ".tmp"
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return truncated, err
	}
	defer root.Remove(name)
	if n, e := f.Write(b); e != nil || n != len(b) {
		f.Close()
		return truncated, errors.New("log write failed")
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return truncated, err
	}
	if err = f.Close(); err != nil {
		return truncated, err
	}
	if info, e := root.Lstat("executor.log"); e == nil && !info.Mode().IsRegular() {
		return truncated, errors.New("unsafe log destination")
	}
	return truncated, root.Rename(name, "executor.log")
}
