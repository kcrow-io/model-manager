package mtest

import (
	"embed"
	"io/fs"
)

// BuiltinDatasetRoot selects the versioned smoke datasets embedded in model-tool.
const BuiltinDatasetRoot = "builtin"

//go:embed datasets/*.jsonl
var builtinDatasets embed.FS

func readBuiltinDataset(path string) ([]byte, error) {
	if path == "hello.wav" {
		return append([]byte(nil), helloAudio...), nil
	}
	if path != "text-generation.jsonl" && path != "asr.jsonl" {
		return nil, fs.ErrNotExist
	}
	return builtinDatasets.ReadFile("datasets/" + path)
}
