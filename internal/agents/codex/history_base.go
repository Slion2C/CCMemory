package codex

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
)

// HistoryBase returns the canonical JSON of a Codex rollout's history_base, or
// "" when the rollout has none. A change forces a new live baseline.
func HistoryBase(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	record, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return "", err
	}
	for i, b := range record {
		if b == '\n' {
			record = record[:i]
			break
		}
	}
	var meta struct {
		Payload struct {
			HistoryBase json.RawMessage `json:"history_base"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(record, &meta); err != nil {
		return "", fmt.Errorf("Codex 首行无法解析：%w", err)
	}
	if len(meta.Payload.HistoryBase) == 0 {
		return "", nil
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, meta.Payload.HistoryBase); err != nil {
		return "", err
	}
	return buf.String(), nil
}
