package main

import (
	"os"
	"strings"
	"testing"
)

func mainSource(t *testing.T) string {
	t.Helper()
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	return string(source)
}

// The history limit is wired only in main, and nothing else shows when it is
// missing.
func TestMainPassesTheHistoryLimit(t *testing.T) {
	if !strings.Contains(mainSource(t), "cfg.Storage.File.MaxHistoryBytes,") {
		t.Error("storage.file.max_history_bytes does not reach the storage")
	}
}
