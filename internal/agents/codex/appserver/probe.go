package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	codex "agentrepo/internal/agents/codex"
)

// Capabilities is the result of a preflight probe. Methods are the app-server
// methods whose presence was checked against the running binary.
type Capabilities struct {
	Version  string
	Platform string
	Methods  []string
}

var requiredMethods = []string{"thread/start", "turn/start", "thread/resume", "thread/turns/list"}

// Probe verifies the installed CLI version and the app-server protocol needed
// by target-session creation. It creates only an ephemeral thread and never
// sends a model turn.
func (c *Client) Probe(ctx context.Context, cwd string) (Capabilities, error) {
	absCWD, err := probeCWD(cwd)
	if err != nil {
		return Capabilities{}, &CapabilityError{Phase: "cwd", Err: err}
	}
	version, err := c.cliVersion(ctx)
	if err != nil {
		return Capabilities{}, &CapabilityError{Phase: "version", Err: err}
	}
	p, err := c.startProcess(ctx)
	if err != nil {
		return Capabilities{}, &CapabilityError{Phase: "start", Err: err}
	}
	defer func() { _ = p.Close() }()

	init, err := p.initialize(ctx, c.cfg.ClientVersion)
	if err != nil {
		return Capabilities{}, &CapabilityError{Phase: "initialize", Err: unsupportedFromRPC(err)}
	}

	startResult, err := p.threadStart(ctx, threadStartParams{
		CWD:            absCWD,
		Ephemeral:      true,
		ApprovalPolicy: "never",
		Sandbox:        "read-only",
	})
	if err != nil {
		return Capabilities{}, &CapabilityError{Phase: "thread/start", Err: unsupportedFromRPC(err)}
	}
	if startResult.Thread.ID == "" {
		return Capabilities{}, &CapabilityError{Phase: "thread/start", Err: &ProtocolError{Reason: "thread/start 未返回线程 ID"}}
	}
	if !approvalNever(startResult.ApprovalPolicy) || startResult.Sandbox.Type != "readOnly" {
		return Capabilities{}, &CapabilityError{Phase: "thread/start", Err: &SafetyError{Detail: "探测线程未应用只读沙箱或禁止审批"}}
	}

	// A supported server rejects listing turns for an ephemeral thread or
	// rejects the bogus turn target; an older server reports the method itself
	// as an unknown variant. Any RPC error other than "method unavailable"
	// proves the method exists.
	_, turnsListErr := p.call(ctx, "thread/turns/list", map[string]any{
		"threadId":  startResult.Thread.ID,
		"itemsView": "full",
		"limit":     1,
	})
	if fatal := probeMethodFatal(turnsListErr); fatal != nil {
		return Capabilities{}, &CapabilityError{Phase: "thread/turns/list", Err: fatal}
	}

	_, turnStartErr := p.call(ctx, "turn/start", map[string]any{
		"threadId":       "00000000-0000-0000-0000-000000000000",
		"input":          []map[string]string{{"type": "text", "text": "agentrepo preflight"}},
		"approvalPolicy": "never",
		"sandboxPolicy":  map[string]any{"type": "readOnly", "networkAccess": false},
	})
	if turnStartErr == nil {
		return Capabilities{}, &CapabilityError{
			Phase: "turn/start",
			Err:   &ProtocolError{Reason: "向不存在的线程发起 turn/start 意外成功"},
		}
	}
	if fatal := probeMethodFatal(turnStartErr); fatal != nil {
		return Capabilities{}, &CapabilityError{Phase: "turn/start", Err: fatal}
	}

	_, resumeErr := p.call(ctx, "thread/resume", map[string]any{
		"threadId":       "00000000-0000-0000-0000-000000000000",
		"cwd":            absCWD,
		"approvalPolicy": "never",
		"sandbox":        "read-only",
	})
	if resumeErr == nil {
		return Capabilities{}, &CapabilityError{
			Phase: "thread/resume",
			Err:   &ProtocolError{Reason: "恢复不存在的线程意外成功"},
		}
	}
	if fatal := probeMethodFatal(resumeErr); fatal != nil {
		return Capabilities{}, &CapabilityError{Phase: "thread/resume", Err: fatal}
	}

	platform := init.PlatformOS
	if platform == "" {
		platform = init.PlatformFamily
	}
	if platform == "" {
		platform = "unknown"
	}
	return Capabilities{
		Version:  version,
		Platform: platform,
		Methods:  append([]string(nil), requiredMethods...),
	}, nil
}

func isUnsupported(err error) bool {
	var unsupported *UnsupportedError
	return errors.As(err, &unsupported)
}

// probeMethodFatal distinguishes an ordinary RPC rejection (bad thread state,
// invalid parameters) from a fatal probe failure. An ordinary rejection proves
// the method exists; unsupported methods, timeouts, process exits and malformed
// streams are fatal.
func probeMethodFatal(err error) error {
	if err == nil {
		return nil
	}
	var rpc *RPCError
	if !errors.As(err, &rpc) {
		return err
	}
	classified := unsupportedFromRPC(err)
	if isUnsupported(classified) {
		return classified
	}
	return nil
}

func probeCWD(cwd string) (string, error) {
	if strings.TrimSpace(cwd) == "" {
		return "", &ProtocolError{Reason: "目标工作目录为空"}
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return "", &ProtocolError{Reason: "无法解析目标工作目录", Detail: err.Error()}
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", &ProtocolError{Reason: "目标工作目录不可访问", Detail: err.Error()}
	}
	if !info.IsDir() {
		return "", &ProtocolError{Reason: "目标工作目录不是目录", Detail: abs}
	}
	return abs, nil
}

func (c *Client) cliVersion(ctx context.Context) (string, error) {
	cmd, err := c.launch(ctx, "--version")
	if err != nil {
		return "", &StartError{Detail: "准备 codex --version 命令失败", Cause: err}
	}
	output := newTailBuffer(64 << 10)
	stderr := newTailBuffer(stderrTailLimit)
	cmd.Stdout = output
	cmd.Stderr = stderr
	runErr := cmd.Run()
	if runErr != nil {
		if ctx.Err() != nil {
			return "", &TimeoutError{Phase: "codex --version", Detail: ctx.Err().Error()}
		}
		return "", &StartError{Detail: "运行 codex --version 失败：" + stderr.String(), Cause: runErr}
	}
	text := output.String()
	state := codex.State{}
	version, ok := state.ParseVersion(text)
	if !ok {
		return "", &UnsupportedError{
			Reason: "version",
			Detail: fmt.Sprintf("无法解析 codex --version 输出：%q", text),
		}
	}
	minimum, maximum := state.VersionRange()
	if version.Compare(minimum) < 0 || version.Compare(maximum) > 0 {
		return "", &UnsupportedError{
			Reason:  "version",
			Version: version.String(),
			Detail:  fmt.Sprintf("支持范围 %s – %s", minimum, maximum),
		}
	}
	return version.String(), nil
}

type threadStartParams struct {
	CWD            string
	Ephemeral      bool
	ApprovalPolicy string
	Sandbox        string
}

type jsonThreadStartParams struct {
	CWD            string `json:"cwd"`
	Ephemeral      bool   `json:"ephemeral,omitempty"`
	ApprovalPolicy string `json:"approvalPolicy"`
	Sandbox        string `json:"sandbox"`
}

type threadStartResult struct {
	Thread struct {
		ID         string `json:"id"`
		CWD        string `json:"cwd"`
		Path       string `json:"path"`
		Ephemeral  bool   `json:"ephemeral"`
		CLIVersion string `json:"cliVersion"`
	} `json:"thread"`
	CWD            string          `json:"cwd"`
	ApprovalPolicy json.RawMessage `json:"approvalPolicy"`
	Sandbox        struct {
		Type          string `json:"type"`
		NetworkAccess bool   `json:"networkAccess"`
	} `json:"sandbox"`
}

func (p *process) threadStart(ctx context.Context, params threadStartParams) (threadStartResult, error) {
	raw, err := p.call(ctx, "thread/start", jsonThreadStartParams{
		CWD:            params.CWD,
		Ephemeral:      params.Ephemeral,
		ApprovalPolicy: params.ApprovalPolicy,
		Sandbox:        params.Sandbox,
	})
	if err != nil {
		return threadStartResult{}, err
	}
	var result threadStartResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return threadStartResult{}, &ProtocolError{Reason: "无法解析 thread/start 响应", Detail: err.Error()}
	}
	return result, nil
}
