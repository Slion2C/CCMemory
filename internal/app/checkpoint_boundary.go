package app

import (
	"bytes"
	"encoding/json"
	"os"
	"time"

	"agentrepo/internal/sessions"
)

// Read only the tail. A partial or unrecognized final record cannot establish
// an idle boundary, even when the file has stopped changing.
func turnEnded(item sessions.Session) bool {
	f, err := os.Open(item.File)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || time.Since(info.ModTime()) < 2*time.Second || info.Size() == 0 {
		return false
	}
	size := min(info.Size(), int64(1<<20))
	tail := make([]byte, size)
	if _, err = f.ReadAt(tail, info.Size()-size); err != nil || tail[len(tail)-1] != '\n' {
		return false
	}
	line := bytes.TrimRight(tail, "\r\n")
	i := bytes.LastIndexByte(line, '\n')
	if i < 0 && size != info.Size() {
		return false
	}
	var record struct {
		Type    string `json:"type"`
		Payload struct {
			Type string `json:"type"`
		} `json:"payload"`
		Message struct {
			StopReason string `json:"stop_reason"`
		} `json:"message"`
	}
	if json.Unmarshal(line[i+1:], &record) != nil {
		return false
	}
	switch item.Agent {
	case "codex":
		return record.Type == "event_msg" && record.Payload.Type == "task_complete"
	case "claude":
		return record.Type == "assistant" && record.Message.StopReason == "end_turn"
	}
	return false
}
