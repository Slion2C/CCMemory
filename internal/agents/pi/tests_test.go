package pi

import (
	"os"
	"path/filepath"
	"testing"
)

func ensureDir(path string) error { return os.MkdirAll(path, 0o755) }

func writeFile(path string, data []byte) error { return os.WriteFile(path, data, 0o644) }

func readLines(t *testing.T, path string) [][]byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var lines [][]byte
	start := 0
	for i, b := range data {
		if b == '\n' {
			lines = append(lines, append([]byte(nil), data[start:i]...))
			start = i + 1
		}
	}
	if start < len(data) {
		lines = append(lines, append([]byte(nil), data[start:]...))
	}
	return lines
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

func renameFile(from, to string) error { return os.Rename(from, to) }

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := ensureDir(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(path, []byte(content)); err != nil {
		t.Fatal(err)
	}
}
