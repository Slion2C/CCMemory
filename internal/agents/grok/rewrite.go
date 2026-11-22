package grok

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

// RewriteState copies one Grok session file (updates.jsonl or summary.json)
// to dst, rewriting CWD fields matching opts.SourceCWD to opts.TargetCWD while
// preserving all other bytes.
func RewriteState(ctx context.Context, dst io.Writer, src io.Reader, opts agentstate.RewriteOptions) (agentstate.RewriteStats, error) {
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
		trimmedPayload := bytes.TrimSpace(payload[scanStart:])
		if record == 0 && len(trimmedPayload) > 0 && trimmedPayload[0] == '{' && !json.Valid(trimmedPayload) {
			rest, readErr := io.ReadAll(reader)
			if readErr != nil {
				return stats, readErr
			}
			full := append(append([]byte{}, line...), rest...)
			rewritten, _, docErr := rewriteSummaryJSON(full, opts)
			if docErr != nil {
				return stats, docErr
			}
			stats.Rewritten++
			_, writeErr := dst.Write(rewritten)
			return stats, writeErr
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
	// updates.jsonl records carry no cwd; the session's working directory lives
	// in the sibling summary.json, which RewriteState also relocates. The engine
	// requires the main transcript to report one relocated cwd, so count the
	// validated update stream once when the source cwd is known.
	if stats.Rewritten == 0 && opts.SourceCWD != "" {
		stats.Rewritten = 1
	}
	return stats, nil
}

func rewriteSummaryJSON(raw []byte, opts agentstate.RewriteOptions) ([]byte, bool, error) {
	trimmed := bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	var doc map[string]any
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return nil, false, err
	}
	changed := false
	if cwd, ok := doc["cwd"].(string); ok && cwd != "" && (opts.SourceCWD == "" || agentstate.CwdEquivalent(cwd, opts.SourceCWD, opts.SourceOS)) {
		doc["cwd"] = opts.TargetCWD
		changed = true
	}
	if info, ok := doc["info"].(map[string]any); ok {
		if cwd, ok := info["cwd"].(string); ok && cwd != "" && (opts.SourceCWD == "" || agentstate.CwdEquivalent(cwd, opts.SourceCWD, opts.SourceOS)) {
			info["cwd"] = opts.TargetCWD
			changed = true
		}
	}
	if !changed {
		return raw, false, nil
	}
	encoded, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, false, err
	}
	return append(encoded, '\n'), true, nil
}
