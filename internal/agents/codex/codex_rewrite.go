package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"

	agentstate "agentrepo/internal/agentstate"
	sessions "agentrepo/internal/sessions"
)

// Unrecognised records fail closed: a future record might name a required
// external history object. Opaque payloads of known records remain byte exact.
var codexStateRecordTypes = map[string]bool{
	"session_meta": true, "turn_context": true, "response_item": true,
	"event_msg": true, "compacted": true, "token_usage_record": true,
	"world_state": true, "inter_agent_communication_metadata": true,
	"retained_context": true, "security_risk_score": true, "realtime_item": true,
	"replacement_history": true, "replacement_history_metadata": true,
	"guardian_history": true, "guardian_metadata": true, "mcp_resource_origins": true,
	"resume_metadata": true, "trigger_turn": true, "user_instructions": true,
	"assistant_context": true,
}

// jsonObjectSpans locates member values without serializing the object. Reject
// duplicate keys so our validation and the native decoder cannot disagree.
func jsonObjectSpans(data []byte) (map[string]agentstate.Span, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, fmt.Errorf("记录不是 JSON 对象")
	}
	fields := map[string]agentstate.Span{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := tok.(string)
		if !ok {
			return nil, fmt.Errorf("JSON 成员名不是字符串")
		}
		if _, exists := fields[key]; exists {
			return nil, fmt.Errorf("JSON 成员 %q 重复", key)
		}
		start := int(dec.InputOffset())
		for start < len(data) && (agentstate.IsSpace(data[start]) || data[start] == ':') {
			start++
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, err
		}
		fields[key] = agentstate.Span{Start: start, End: int(dec.InputOffset())}
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("JSON 对象后有额外数据")
	}
	return fields, nil
}

func processCodexRollout(ctx context.Context, dst io.Writer, src io.Reader, opts agentstate.RewriteOptions) (CodexMeta, agentstate.RewriteStats, error) {
	return processCodexRolloutObserved(ctx, dst, src, opts, nil)
}

func processCodexRolloutObserved(ctx context.Context, dst io.Writer, src io.Reader, opts agentstate.RewriteOptions, observe func(int64, int64, *uint64, string) error) (CodexMeta, agentstate.RewriteStats, error) {
	reader := bufio.NewReaderSize(src, 64<<10)
	var meta CodexMeta
	var stats agentstate.RewriteStats
	haveMeta := false
	var sourceEnd, targetEnd int64
	var nextOrdinal uint64
	paginated := false
	var rewriteData codexRewriteData
	if len(opts.AgentData) > 0 && json.Unmarshal(opts.AgentData, &rewriteData) != nil {
		return meta, stats, agentstate.ManifestError("Codex 重写参数无效")
	}
	for {
		if err := ctx.Err(); err != nil {
			return meta, stats, err
		}
		line, err := agentstate.ReadLine(reader)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return meta, stats, err
		}
		stats.Lines++
		sourceEnd += int64(len(line))
		payload, _ := agentstate.SplitTerminator(line)
		start := 0
		if stats.Lines == 1 && bytes.HasPrefix(payload, []byte{0xef, 0xbb, 0xbf}) {
			start = 3
		}
		if len(bytes.TrimSpace(payload[start:])) == 0 {
			if _, err := dst.Write(line); err != nil {
				return meta, stats, err
			}
			targetEnd += int64(len(line))
			continue
		}
		data := payload[start:]
		fields, err := jsonObjectSpans(data)
		if err != nil {
			return meta, stats, fmt.Errorf("%w：Codex 第 %d 行无效", agentstate.ErrIncompleteTranscript, stats.Lines)
		}
		var record CodexEnvelope
		if err := json.Unmarshal(data, &record); err != nil {
			return meta, stats, fmt.Errorf("%w：Codex 第 %d 行无效", agentstate.ErrIncompleteTranscript, stats.Lines)
		}
		ps, ok := fields["payload"]
		if !ok || !codexStateRecordTypes[record.Type] {
			return meta, stats, fmt.Errorf("%w：第 %d 行记录类型 %q", ErrCodexDependency, stats.Lines, record.Type)
		}
		if !haveMeta && record.Type != "session_meta" {
			return meta, stats, fmt.Errorf("%w：Codex 首条记录不是 session_meta", agentstate.ErrIncompleteTranscript)
		}
		// Structured local attachment references are audited on every allowed
		// record type. The default (v1) policy blocks all of them; a v2 restore
		// allows only the exact references the manifest declared.
		recordIndex := stats.Lines - 1
		var declared []agentstate.AttachmentRewrite
		auditAttachments := opts.AttachmentMode != agentstate.AttachmentEngineManaged
		if opts.TargetCWD != "" {
			// A restore always audits: EngineManaged is only valid for export
			// scans, where the engine performs discovery separately.
			auditAttachments = true
		}
		if auditAttachments {
			declared = opts.AttachmentsForRecord(recordIndex)
			if blocked := codexUndeclaredAttachment(data, declared); blocked {
				return meta, stats, fmt.Errorf("%w：第 %d 行引用外部本地附件", ErrCodexDependency, stats.Lines)
			}
		}
		out := line
		recordCWD := ""
		switch record.Type {
		case "session_meta", "turn_context":
			if _, err := jsonObjectSpans(record.Payload); err != nil {
				return meta, stats, fmt.Errorf("%w：第 %d 行 payload 无效", agentstate.ErrIncompleteTranscript, stats.Lines)
			}
			info, err := (State{}).RecordInfo(data)
			if err != nil || info.CWD == "" {
				return meta, stats, fmt.Errorf("%w：Codex 第 %d 行缺少有效 cwd", agentstate.ErrSessionMismatch, stats.Lines)
			}
			recordCWD = info.CWD
			if record.Type == "session_meta" {
				if haveMeta {
					return meta, stats, fmt.Errorf("%w：Codex 含有多个 session_meta", agentstate.ErrSessionMismatch)
				}
				if err := json.Unmarshal(record.Payload, &meta); err != nil {
					return meta, stats, agentstate.ErrIncompleteTranscript
				}
				if !validCodexIdentity(meta.ID, opts.SessionID) {
					return meta, stats, fmt.Errorf("%w：Codex session_meta.id 不匹配", agentstate.ErrSessionMismatch)
				}
				v, ok := (State{}).ParseVersion(meta.Version)
				if !ok || (!agentstate.VersionInRange(State{}, v) && !(State{}).AcceptWriterVersion(meta.Version)) {
					return meta, stats, fmt.Errorf("%w：Codex %s", agentstate.ErrCLIVersionUnsupported, meta.Version)
				}
				if opts.CLIVersion != "" && meta.Version != opts.CLIVersion && v.String() != opts.CLIVersion {
					return meta, stats, fmt.Errorf("%w：Codex 写入版本与清单不一致", agentstate.ErrSessionMismatch)
				}
				if meta.HistoryMode != "" && meta.HistoryMode != "legacy" && meta.HistoryMode != "paginated" {
					return meta, stats, fmt.Errorf("%w：未知 history_mode", ErrCodexDependency)
				}
				base, err := ParseCodexBase(meta.HistoryBase)
				if err != nil {
					return meta, stats, err
				}
				paginated = meta.HistoryMode == "paginated"
				if base != nil {
					if !paginated {
						return meta, stats, fmt.Errorf("%w：legacy 记录不能引用分页基底", ErrCodexDependency)
					}
					nextOrdinal = base.EndOrdinal
				}
				if opts.TargetCWD != "" {
					if !sameCodexPosition(base, rewriteData.ExpectedBase) {
						return meta, stats, fmt.Errorf("%w：历史基底与恢复计划不一致", agentstate.ErrSessionMismatch)
					}
					if base != nil && (rewriteData.TargetBase == nil || rewriteData.TargetBase.ThreadID != base.ThreadID || rewriteData.TargetBase.EndOrdinal != base.EndOrdinal) {
						return meta, stats, fmt.Errorf("%w：缺少基底重写偏移", ErrCodexDependency)
					}
				}
				if meta.AgentPath != "" || meta.ParentThreadID != "" || meta.AttachedThread || bytes.Contains(meta.Source, []byte("subagent")) {
					return meta, stats, fmt.Errorf("%w：子代理或附着会话需要父会话状态", ErrCodexDependency)
				}
				haveMeta = true
				if opts.SourceCWD == "" {
					opts.SourceCWD = meta.CWD
				}
			}
			if record.Type == "session_meta" && !agentstate.CwdEquivalent(info.CWD, opts.SourceCWD, opts.SourceOS) {
				return meta, stats, fmt.Errorf("%w：Codex 第 %d 行 cwd 与源目录不一致", agentstate.ErrSessionMismatch, stats.Lines)
			}
			if opts.TargetCWD != "" {
				allowed := agentstate.CwdEquivalent(info.CWD, opts.SourceCWD, opts.SourceOS)
				for _, cwd := range rewriteData.CWDs {
					if agentstate.CwdEquivalent(info.CWD, cwd, opts.SourceOS) {
						allowed = true
						break
					}
				}
				if !allowed {
					return meta, stats, fmt.Errorf("%w：Codex 记录中的 cwd 未在清单中声明", agentstate.ErrSessionMismatch)
				}
				localOpts := opts
				localOpts.SourceCWD = info.CWD
				rewritten, changes, err := agentstate.RewriteLine(record.Payload, 0, localOpts)
				if err != nil {
					return meta, stats, err
				}
				if record.Type == "session_meta" && rewriteData.TargetBase != nil {
					rewritten, err = rewriteCodexBaseOffset(rewritten, rewriteData.TargetBase.EndByteOffset)
					if err != nil {
						return meta, stats, err
					}
				}
				stats.Rewritten += changes.Rewritten
				out = make([]byte, 0, len(line)+len(rewritten))
				out = append(out, line[:start+ps.Start]...)
				out = append(out, rewritten...)
				out = append(out, line[start+ps.End:]...)
			}
		}
		// Apply the declared reference values after the cwd rewrite, so the JSON
		// pointers are resolved against the exact bytes that will be written.
		if opts.TargetCWD != "" && len(declared) > 0 {
			payload, terminator := agentstate.SplitTerminator(out)
			patched, err := agentstate.PatchJSONPointerStrings(payload[start:], declared)
			if err != nil {
				return meta, stats, fmt.Errorf("%w：第 %d 行附件引用无法重写", ErrCodexDependency, stats.Lines)
			}
			rebuilt := make([]byte, 0, start+len(patched)+len(terminator))
			rebuilt = append(rebuilt, out[:start]...)
			rebuilt = append(rebuilt, patched...)
			rebuilt = append(rebuilt, terminator...)
			out = rebuilt
		}
		var endOrdinal *uint64
		if paginated {
			if record.Ordinal == nil || *record.Ordinal != nextOrdinal || nextOrdinal == math.MaxUint64 {
				return meta, stats, fmt.Errorf("%w：第 %d 行 ordinal 缺失、不连续或溢出", agentstate.ErrIncompleteTranscript, stats.Lines)
			}
			nextOrdinal++
			exclusive := nextOrdinal
			endOrdinal = &exclusive
		}
		if _, err := dst.Write(out); err != nil {
			return meta, stats, err
		}
		targetEnd += int64(len(out))
		if observe != nil {
			if err := observe(sourceEnd, targetEnd, endOrdinal, recordCWD); err != nil {
				return meta, stats, err
			}
		}
	}
	if !haveMeta {
		return meta, stats, fmt.Errorf("%w：Codex 缺少 session_meta", agentstate.ErrIncompleteTranscript)
	}
	return meta, stats, nil
}

func rewriteCodexBaseOffset(payload []byte, offset uint64) ([]byte, error) {
	fields, err := jsonObjectSpans(payload)
	if err != nil {
		return nil, err
	}
	base, ok := fields["history_base"]
	if !ok {
		return nil, agentstate.ManifestError("缺少 history_base")
	}
	baseFields, err := jsonObjectSpans(payload[base.Start:base.End])
	if err != nil {
		return nil, err
	}
	value, ok := baseFields["end_byte_offset"]
	if !ok {
		return nil, agentstate.ManifestError("缺少 end_byte_offset")
	}
	start, end := base.Start+value.Start, base.Start+value.End
	out := make([]byte, 0, len(payload)+20)
	out = append(out, payload[:start]...)
	out = strconv.AppendUint(out, offset, 10)
	out = append(out, payload[end:]...)
	return out, nil
}

func validCodexIdentity(id, expected string) bool {
	return sessions.ValidSessionID(id) && (expected == "" || expected == id)
}

// hasCodexLocalAttachment reports whether a record contains a typed local
// attachment reference at any depth. Only typed objects are inspected; ordinary
// text is never parsed for paths. Malformed JSON counts as a reference because
// its contents cannot be checked.
func hasCodexLocalAttachment(data []byte) bool {
	var value any
	if json.Unmarshal(data, &value) != nil {
		return true
	}
	var visit func(any) bool
	visit = func(v any) bool {
		switch v := v.(type) {
		case []any:
			for _, child := range v {
				if visit(child) {
					return true
				}
			}
		case map[string]any:
			switch v["type"] {
			case "local_image", "local_audio":
				return true
			case "input_image":
				if !allowedCodexImageURL(v["image_url"]) {
					return true
				}
			}
			for _, child := range v {
				if visit(child) {
					return true
				}
			}
		}
		return false
	}
	return visit(value)
}

// allowedCodexImageURL accepts inline data URLs and http(s) URLs. Those are
// copied verbatim and never fetched. A missing, non-string or other URL could
// name a local file, so it is treated as a reference.
func allowedCodexImageURL(value any) bool {
	url, ok := value.(string)
	return ok && (strings.HasPrefix(url, "data:") || strings.HasPrefix(url, "https://") || strings.HasPrefix(url, "http://"))
}
