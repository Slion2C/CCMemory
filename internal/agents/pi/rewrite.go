package pi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	agentstate "agentrepo/internal/agentstate"
)

// RewriteTranscript copies one Pi session file to dst, replacing the top-level
// "cwd" string in the header with opts.TargetCWD. Every other byte is copied
// verbatim; Pi stores no cwd on later entries.
func RewriteTranscript(ctx context.Context, dst io.Writer, src io.Reader, opts agentstate.RewriteOptions) (agentstate.RewriteStats, error) {
	if opts.TargetCWD == "" {
		return agentstate.RewriteStats{}, fmt.Errorf("%w：目标工作目录为空", agentstate.ErrSessionMismatch)
	}
	reader := bufio.NewReaderSize(src, 64<<10)
	var stats agentstate.RewriteStats
	first := true
	for record := 0; ; record++ {
		line, err := agentstate.ReadLine(reader)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return stats, err
		}
		if record%256 == 0 {
			if err := ctx.Err(); err != nil {
				return stats, err
			}
		}
		scanStart := 0
		if first && bytes.HasPrefix(line, []byte{0xEF, 0xBB, 0xBF}) {
			scanStart = 3
		}
		first = false
		stats.Lines++

		payload, _ := agentstate.SplitTerminator(line)
		if record == 0 {
			var header Header
			if err := json.Unmarshal(payload[scanStart:], &header); err != nil {
				return stats, fmt.Errorf("第 1 行：Pi 会话头部不是合法 JSON：%w", err)
			}
			if header.Type != "session" {
				return stats, fmt.Errorf("%w：Pi 会话首行不是 session 记录", agentstate.ErrSessionMismatch)
			}
			if opts.SessionID != "" && header.ID != opts.SessionID {
				return stats, fmt.Errorf("%w：Pi 会话头部 ID %q 与预期 %q 不一致", agentstate.ErrSessionMismatch, header.ID, opts.SessionID)
			}
		}
		out, lineStats, err := agentstate.RewriteLine(line, scanStart, opts)
		if err != nil {
			return stats, fmt.Errorf("第 %d 行：%w", record+1, err)
		}
		stats.Malformed += lineStats.Malformed
		stats.MissingCWD += lineStats.Missing
		stats.Rewritten += lineStats.Rewritten
		if _, err := dst.Write(out); err != nil {
			return stats, err
		}
	}
	if !stats.HasCWD() {
		return stats, fmt.Errorf("%w：Pi 会话头部没有可重写的 cwd", agentstate.ErrSessionMismatch)
	}
	return stats, nil
}
