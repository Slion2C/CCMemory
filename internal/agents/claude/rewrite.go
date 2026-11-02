package claude

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	agentstate "agentrepo/internal/agentstate"
)

// rewriteTranscript copies src to dst while replacing the string value of
// every top-level "cwd" member with opts.TargetCWD.
//
// The record bytes outside those value spans are copied verbatim. That is a
// hard requirement: real Claude transcripts use dozens of key orders and
// whitespace styles, and a decode/re-encode round trip would rewrite every
// line. Only the top-level member is touched; nested cwd-like fields are
// historical context and stay untouched.
func RewriteTranscript(ctx context.Context, src io.Reader, dst io.Writer, opts agentstate.RewriteOptions) (agentstate.RewriteStats, error) {
	if opts.TargetCWD == "" {
		return agentstate.RewriteStats{}, fmt.Errorf("%w：目标工作目录为空", agentstate.ErrSessionMismatch)
	}
	reader := bufio.NewReaderSize(src, 64<<10)
	var stats agentstate.RewriteStats
	first := true
	for {
		line, err := agentstate.ReadLine(reader)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return stats, err
		}
		if stats.Lines%256 == 0 {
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

		out, lineStats, err := agentstate.RewriteLine(line, scanStart, opts)
		if err != nil {
			return stats, fmt.Errorf("第 %d 行：%w", stats.Lines, err)
		}
		stats.Malformed += lineStats.Malformed
		stats.MissingCWD += lineStats.Missing
		stats.Rewritten += lineStats.Rewritten
		if _, err := dst.Write(out); err != nil {
			return stats, err
		}
	}
	return stats, nil
}
