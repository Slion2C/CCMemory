package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agents/codex"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/sessions/lineage"
)

// RecoverySessionScopeTextOnly is the first and only recovery scope this build
// verifies. A recovery profile must name it exactly; the profile separately pins
// the Agent name, the Agent version and the source adapter version, so the scope
// never means "any package for this Agent".
//
// The scope is deliberately narrow: one main transcript, no companion, no
// history-base closure, no subagent state, and only plain text content. Rich
// packages remain blocked until a later scope is designed and tested.
const RecoverySessionScopeTextOnly = "native-v1-text-only-main"

// recoveryAuditBufferBytes is the bounded read buffer for the streaming
// transcript audit. A single record is bounded separately by
// agentstate.MaxLineBytes.
const recoveryAuditBufferBytes = 64 << 10

// recoveryUTF8BOM is stripped from the first record before the JSON audit, the
// same way the Agent adapters tolerate a byte-order mark.
var recoveryUTF8BOM = []byte{0xEF, 0xBB, 0xBF}

// recoveryStructuredTypes are the typed content or dependency shapes that the
// text-only scope never accepts. They appear in tool calls, tool results,
// attachments, reasoning blocks, remote sources and local file references. The
// list is intentionally broader than the current two adapters: an unknown shape
// that still names one of these types must fail closed.
var recoveryStructuredTypes = map[string]bool{
	"tool_use":                true,
	"tool_result":             true,
	"server_tool_use":         true,
	"web_search_tool_result":  true,
	"image":                   true,
	"audio":                   true,
	"document":                true,
	"attachment":              true,
	"file":                    true,
	"resource":                true,
	"input_image":             true,
	"input_audio":             true,
	"input_file":              true,
	"local_image":             true,
	"local_audio":             true,
	"computer_screenshot":     true,
	"custom_tool_call":        true,
	"custom_tool_call_output": true,
	"function_call":           true,
	"function_call_output":    true,
	"local_shell_call":        true,
	"mcp_tool_call":           true,
	"web_search_call":         true,
	"computer_call":           true,
	"computer_call_output":    true,
	"file_search_call":        true,
	"code_interpreter_call":   true,
	"image_generation_call":   true,
	// Reasoning is structured native content, not plain text. The text-only
	// scope therefore refuses it too.
	"reasoning":         true,
	"thinking":          true,
	"redacted_thinking": true,
	// A typed source object is a dependency reference even when its URL is
	// remote. Nothing in this verifier fetches a URL.
	"url":    true,
	"base64": true,
}

// recoveryDependencyKeys are member names that only a typed dependency uses. A
// path inside ordinary text is never inspected, and a plain "path" member is
// not a dependency by itself, so prose and metadata that merely mention a file
// keep working.
var recoveryDependencyKeys = []string{
	"attachments",
	"attachment",
	"image_url",
	"file_id",
	"fileId",
	"tool_use_id",
	"tool_call_id",
}

// recoveryPlainContentTypes are the only content block types the text-only
// scope accepts inside a "content" value.
var recoveryPlainContentTypes = map[string]bool{
	"text":        true,
	"input_text":  true,
	"output_text": true,
}

// recoveryPackageVerifier returns the production VerifyPackage callback for the
// given data directory. The callback only sees the structural, demoted view the
// lineage package builds; the stored checkpoint and its real label are never
// changed here. Every fact it reports is derived from the server-side package:
// the manifest in CAS and the stored checkpoint, never from a client request.
func recoveryPackageVerifier(dataDir string) func(context.Context, lineage.State, lineage.Copy, lineage.Checkpoint) (lineage.RecoveryPackage, error) {
	return func(ctx context.Context, state lineage.State, copy lineage.Copy, cp lineage.Checkpoint) (lineage.RecoveryPackage, error) {
		return verifyTextOnlyRecoveryPackage(ctx, dataDir, state, copy, cp)
	}
}

// verifyTextOnlyRecoveryPackage checks a package against the narrow text-only
// scope and returns the facts a challenge binds. Verification order is:
//
//  1. Read the manifest from CAS with the shared 16 MiB metadata cap.
//  2. Require manifest v1 and exactly one main transcript file.
//  3. Run the production checkpoint verifier over the native closure. It checks
//     every object digest and the transcript cut/head.
//  4. Verify the code binding with the real bundle/snapshot/tree verifier.
//  5. Stream the main transcript through the typed-content audit.
//  6. Stream the same bytes through the Agent's native rewrite into io.Discard
//     with SourceCWD == TargetCWD, so the Agent's own identity, version, data
//     and attachment gates run without relocating anything.
func verifyTextOnlyRecoveryPackage(ctx context.Context, dataDir string, state lineage.State, copy lineage.Copy, cp lineage.Checkpoint) (lineage.RecoveryPackage, error) {
	var pkg lineage.RecoveryPackage
	if err := ctx.Err(); err != nil {
		return pkg, err
	}

	rawManifest, err := casReadBounded(ctx, dataDir, cp.Manifest, maxCheckpointMetadataBytes)
	if err != nil {
		return pkg, err
	}
	engine := agentcatalog.Default().StateEngine()
	manifest, err := engine.ReadManifest(rawManifest)
	if err != nil {
		// An unknown format, an unknown Agent or a malformed manifest is outside
		// this scope, not a transient I/O failure.
		return pkg, recoveryScopeError("native state manifest is not supported")
	}
	adapter, err := textOnlyAdapter(engine, manifest)
	if err != nil {
		return pkg, err
	}
	if state.Agent != "" && state.Agent != manifest.Agent {
		return pkg, lineage.ErrConflict
	}
	// The manifest names one object, so the checkpoint must name exactly that
	// object. The production verifier repeats this check over the closure.
	if len(cp.Objects) != 1 || cp.Objects[0] != manifest.Files[0].SHA256 {
		return pkg, lineage.ErrConflict
	}

	// The production verifier refuses a "verified" label, checks every closure
	// object against its digest, and checks that NativeCut/CoversThrough describe
	// the exact main transcript bytes. It receives cp as stored (post-demotion
	// view) and is never allowed to mutate it.
	if err := protocolCheckpointVerifier(dataDir)(ctx, copy, cp); err != nil {
		return pkg, err
	}
	// The native verifier does not verify code evidence for a partial checkpoint.
	// Recovery always needs it, so run the full bundle/snapshot/tree verifier.
	if err := verifyCodeBindingContext(ctx, dataDir, cp); err != nil {
		return pkg, err
	}

	main := manifest.Files[0]
	if err := streamRecoveryCAS(ctx, dataDir, main.SHA256, func(r io.Reader) error {
		return auditTextOnlyTranscript(ctx, r, manifest.Agent)
	}); err != nil {
		return pkg, err
	}

	// Claude needs no adapter data. Codex stores its dependency package in
	// manifest.AgentData, but the rewrite gate expects the package's expected
	// base and declared cwds, so translate the main node instead of passing the
	// package envelope through.
	expectedData, err := recoveryExpectedRewriteData(manifest)
	if err != nil {
		return pkg, err
	}

	stats, err := streamRecoveryRewrite(ctx, dataDir, main.SHA256, adapter, agentstate.RewriteOptions{
		SessionID:  manifest.NativeSessionID,
		CLIVersion: manifest.CLIVersion,
		SourceCWD:  manifest.SourceCWD,
		SourceOS:   manifest.SourceOS,
		TargetCWD:  manifest.SourceCWD,
		AgentData:  expectedData,
	})
	if err != nil {
		return pkg, err
	}
	// ApplyRestore requires a main transcript with a relocatable cwd. Keeping the
	// same requirement here means verification and restore agree about what a
	// usable main transcript is.
	if !stats.HasCWD() {
		return pkg, recoveryScopeError("main transcript has no relocatable working directory")
	}

	return lineage.RecoveryPackage{
		OriginalSessionID:    manifest.NativeSessionID,
		Agent:                manifest.Agent,
		SourceAdapterVersion: cp.NativeCut.AdapterVersion,
		SessionScope:         RecoverySessionScopeTextOnly,
	}, nil
}

// textOnlyAdapter checks the manifest envelope and the narrow file scope. A
// package must contain exactly one file, and that file must be the adapter's
// main transcript. This rejects history-base chains, companions, subagent
// transcripts, tool results and any future extra file without needing to know
// their names.
//
// This build accepts manifest v1 only. A v2 attachment-closure manifest is
// outside the text-only scope even if a v2 engine exists, and it must never
// become recovery proof through this callback.
func textOnlyAdapter(engine *agentstate.Engine, manifest agentstate.Manifest) (agentstate.Adapter, error) {
	if manifest.Format != agentstate.ManifestFormat {
		return nil, recoveryScopeError("native state manifest format is not supported")
	}
	adapter, ok := engine.For(manifest.Agent)
	if !ok {
		return nil, recoveryScopeError("native state agent is not supported")
	}
	if len(manifest.Files) != 1 {
		return nil, recoveryScopeError("native package must contain exactly one file")
	}
	if manifest.Files[0].Kind != adapter.MainKind() {
		return nil, recoveryScopeError("native package file is not the main transcript")
	}
	return adapter, nil
}

// recoveryExpectedRewriteData returns the adapter-owned rewrite parameters
// derived from the server package. Claude validates that AgentData is empty.
// Codex stores a dependency package in AgentData; its single main node supplies
// the declared cwds and expected base that processCodexRollout checks. A
// multi-node chain or a non-nil base is outside the one-main-file scope.
func recoveryExpectedRewriteData(manifest agentstate.Manifest) (json.RawMessage, error) {
	if manifest.Agent != codex.CodexAgent {
		return manifest.AgentData, nil
	}
	if len(manifest.AgentData) == 0 {
		return nil, nil
	}
	pkg, err := codex.DecodeCodexPackage(manifest.AgentData)
	if err != nil {
		return nil, recoveryScopeError("codex package data is not supported")
	}
	if len(pkg.Nodes) != 1 || pkg.Main != pkg.Nodes[0].Path || pkg.Nodes[0].Base != nil {
		return nil, recoveryScopeError("codex dependency chain is outside the text-only scope")
	}
	data, err := json.Marshal(struct {
		CWDs []string `json:"recordedCwds,omitempty"`
	}{CWDs: pkg.Nodes[0].CWDs})
	if err != nil {
		return nil, err
	}
	return data, nil
}

// streamRecoveryCAS opens one private CAS object, streams it through fn, and
// verifies the complete file against its digest. Only a regular file is
// accepted; openCAS rejects symlinks and non-regular entries. A second open for
// the rewrite pass verifies the same bytes again, so every read is covered by a
// digest check on the exact bytes it consumed.
func streamRecoveryCAS(ctx context.Context, dataDir, digest string, fn func(io.Reader) error) error {
	obj, err := openCAS(dataDir, digest)
	if err != nil {
		return err
	}
	defer obj.close()
	return obj.stream(ctx, fn)
}

// recoveryRewriteFailure marks an error produced by the Agent's rewrite gate, so
// the caller can map it to the unsupported scope without hiding a CAS checksum
// or size failure.
type recoveryRewriteFailure struct{ err error }

func (e *recoveryRewriteFailure) Error() string { return e.err.Error() }
func (e *recoveryRewriteFailure) Unwrap() error { return e.err }

// streamRecoveryRewrite streams the main transcript through the Agent's native
// rewrite into io.Discard. SourceCWD and TargetCWD are equal, so no cwd value
// actually moves. The rewrite still runs the Agent's identity, version,
// AgentData and attachment gates. The whole object is checked against its
// digest as it is read.
func streamRecoveryRewrite(ctx context.Context, dataDir, digest string, adapter agentstate.Adapter, opts agentstate.RewriteOptions) (agentstate.RewriteStats, error) {
	var stats agentstate.RewriteStats
	err := streamRecoveryCAS(ctx, dataDir, digest, func(r io.Reader) error {
		got, rewriteErr := adapter.Rewrite(ctx, io.Discard, r, opts)
		stats = got
		if rewriteErr != nil {
			return &recoveryRewriteFailure{err: rewriteErr}
		}
		return nil
	})
	if err != nil {
		var blocked *recoveryRewriteFailure
		if errors.As(err, &blocked) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return stats, ctxErr
			}
			return stats, recoveryScopeError("native rewrite rejected the package")
		}
		return stats, err
	}
	return stats, nil
}

// auditTextOnlyTranscript streams one JSONL transcript and rejects every record
// that carries structured content or a typed dependency reference. It keeps at
// most one bounded record in memory, checks the context between records, and
// never inspects a path-looking string: only typed objects and typed member
// names are considered. For Claude, a record type outside the adapter's known
// set is an unknown shape and fails closed; the Agent's own rewrite gate covers
// unknown Codex record types.
func auditTextOnlyTranscript(ctx context.Context, src io.Reader, agent string) error {
	reader := bufio.NewReaderSize(src, recoveryAuditBufferBytes)
	line := 0
	for {
		raw, err := agentstate.ReadLine(reader)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			if errors.Is(err, agentstate.ErrOversizedRecord) {
				return recoveryScopeError("native record exceeds the audit bound")
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		line++
		payload, _ := agentstate.SplitTerminator(raw)
		if line == 1 {
			payload = bytes.TrimPrefix(payload, recoveryUTF8BOM)
		}
		if len(bytes.TrimSpace(payload)) == 0 {
			continue
		}
		if err := auditTextOnlyRecord(payload, agent); err != nil {
			return err
		}
	}
}

// auditTextOnlyRecord validates one record. Malformed JSON, trailing data, a
// non-object record, a missing or non-string record type, an unknown Claude
// record type and every unknown content shape fail closed with ErrUnsupported.
func auditTextOnlyRecord(payload []byte, agent string) error {
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return recoveryScopeError("native record is not valid JSON")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return recoveryScopeError("native record has trailing content")
	}
	record, ok := value.(map[string]any)
	if !ok {
		return recoveryScopeError("native record is not an object")
	}
	typ, ok := record["type"].(string)
	if !ok {
		return recoveryScopeError("native record has no string type")
	}
	if agent == claude.Agent && !claude.ClaudeRecordTypes[typ] {
		return recoveryScopeError("native record type is not supported")
	}
	return auditTextOnlyValue(record)
}

// auditTextOnlyValue walks every nested value. A content member gets the strict
// block audit; every other member is checked for typed dependency shapes.
func auditTextOnlyValue(value any) error {
	switch v := value.(type) {
	case []any:
		for _, child := range v {
			if err := auditTextOnlyValue(child); err != nil {
				return err
			}
		}
	case map[string]any:
		if err := auditTextOnlyObject(v); err != nil {
			return err
		}
		for key, child := range v {
			if key == "content" {
				if err := auditTextOnlyContent(child); err != nil {
					return err
				}
				continue
			}
			if err := auditTextOnlyValue(child); err != nil {
				return err
			}
		}
	}
	return nil
}

// auditTextOnlyObject rejects a typed structured object, a typed source object
// (including every http/https source), and the member names only a dependency
// uses. A string "source" such as the Codex session_meta origin is metadata, not
// a reference, so it is allowed.
func auditTextOnlyObject(v map[string]any) error {
	if raw, ok := v["type"]; ok {
		typ, ok := raw.(string)
		if !ok {
			return recoveryScopeError("typed native value is not a string")
		}
		if recoveryStructuredTypes[typ] {
			return recoveryScopeError("native package contains structured tool, attachment or reasoning content")
		}
	}
	if raw, ok := v["source"]; ok {
		switch raw.(type) {
		case nil, string:
			// A missing source or a plain metadata string is not a reference.
		case map[string]any, []any:
			return recoveryScopeError("native package contains a typed attachment source")
		default:
			return recoveryScopeError("native package contains an unknown attachment source shape")
		}
	}
	for _, key := range recoveryDependencyKeys {
		if _, ok := v[key]; ok {
			return recoveryScopeError("native package contains a typed dependency member")
		}
	}
	return nil
}

// auditTextOnlyContent accepts a plain string or an array of plain text blocks.
// Every other value, and every unknown block type, is outside the text-only
// scope. A nil content value carries no reference and is accepted.
func auditTextOnlyContent(value any) error {
	switch v := value.(type) {
	case nil, string:
		return nil
	case []any:
		for _, child := range v {
			block, ok := child.(map[string]any)
			if !ok {
				return recoveryScopeError("native content block is not an object")
			}
			typ, ok := block["type"].(string)
			if !ok {
				return recoveryScopeError("native content block has no string type")
			}
			if !recoveryPlainContentTypes[typ] {
				return recoveryScopeError("native content block is outside the text-only scope")
			}
			if err := auditTextOnlyValue(block); err != nil {
				return err
			}
		}
		return nil
	default:
		return recoveryScopeError("native content shape is not supported")
	}
}

// recoveryScopeError reports a package outside the narrow scope. The reason is a
// fixed string and never carries a path, a URL, a field value or an adapter
// error message.
func recoveryScopeError(reason string) error {
	return fmt.Errorf("%w: %s", lineage.ErrUnsupported, reason)
}
