package runner

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/content"
	"agentrepo/internal/sessions/lineage"
)

// TestCheckpointFailureDetailSurvivesPhaseWrapping is the regression test for
// the phase prefix that made every precise preflight diagnostic collapse into
// the generic fallback: captureCheckpoint wraps its cause with "采集阶段：" and
// upload wraps with "上传历史阶段：", so matching the rendered string never
// matched the leaf sentence.
func TestCheckpointFailureDetailSurvivesPhaseWrapping(t *testing.T) {
	t.Setenv("HOME", `C:\Users\private-user`)

	cases := []struct {
		name   string
		err    error
		want   string
		absent []string
	}{
		{
			name: "git lfs preflight is not wrapped",
			err:  fmt.Errorf("检查点暂不支持 Git LFS: data/weights.bin"),
			want: "检查点暂不支持 Git LFS: data/weights.bin",
		},
		{
			name: "git lfs preflight survives the capture phase",
			err:  fmt.Errorf("采集阶段：%w", fmt.Errorf("检查点暂不支持 Git LFS: data/weights.bin")),
			want: "检查点暂不支持 Git LFS: data/weights.bin",
		},
		{
			name: "preflight survives two phases",
			err:  fmt.Errorf("上传历史阶段：%w", fmt.Errorf("采集阶段：%w", errors.New("等待受管空闲边界"))),
			want: "等待受管空闲边界",
		},
		{
			name: "missing checkpoint remote",
			err:  fmt.Errorf("采集阶段：%w", errors.New("未配置检查点 Git 远程")),
			want: "未配置检查点 Git 远程",
		},
		{
			name: "native encoding refusal",
			err:  fmt.Errorf("采集阶段：%w", fmt.Errorf("原生文件编码无法安全脱敏：session.jsonl")),
			want: "原生文件编码无法安全脱敏：session.jsonl",
		},
		{
			name:   "unsupported writer version",
			err:    fmt.Errorf("采集阶段：%w", fmt.Errorf("%w：%s", agentstate.ErrCLIVersionUnsupported, "Codex 0.167.0-alpha.4.1")),
			want:   "原生记录由不受支持的 Agent CLI 版本写入：Codex 0.167.0-alpha.4.1",
			absent: []string{"采集阶段：", "C:\\"},
		},
		{
			name: "attachment policy refusal keeps its hint",
			err:  fmt.Errorf("采集阶段：%w", fmt.Errorf("%w：附件不在允许的根目录内", agentstate.ErrAttachmentPolicy)),
			want: "附件策略拒绝该引用：附件不在允许的根目录内。如需保存本机图片或音频，请为 Hub 与 Runner 启用 --native-attachments-enabled，并在 Runner 配置 --attachment-root。",
		},
		{
			name: "hub without the v2 capability",
			err:  fmt.Errorf("上传历史阶段：%w", fmt.Errorf("%w：Hub 未声明 %s", lineage.ErrUnsupported, "native-attachments/v2")),
			want: "Hub 未启用原生附件 v2 能力，无法上传含本地附件的检查点。如需保存本机图片或音频，请为 Hub 与 Runner 启用 --native-attachments-enabled，并在 Runner 配置 --attachment-root。",
		},
		{
			name: "hub quota crosses the blob boundary as text",
			err:  fmt.Errorf("上传历史阶段：上传源文件失败（HTTP 429）：上传配额已满（device_bytes：已占用 10，本次 20，上限 15）"),
			want: checkpointFailureQuota,
		},
		{
			name: "protocol conflict",
			err:  fmt.Errorf("%w：检查点校验前置条件已变化", lineage.ErrConflict),
			want: checkpointFailureConflict,
		},
		{
			name: "fenced lease",
			err:  fmt.Errorf("上传历史阶段：%w", lineage.ErrFenced),
			want: checkpointFailureFenced,
		},
		{
			name: "revoked device token",
			err:  ErrUnauthorized,
			want: checkpointFailureAuth,
		},
		{
			name: "record still being written",
			err:  fmt.Errorf("采集阶段：%w", agentstate.ErrSourceChanged),
			want: checkpointFailureBusy,
		},
		{
			name:   "unknown git failure never leaks a credential",
			err:    errors.New(`git push: fatal: unable to access 'https://ghp_SECRETTOKEN@github.com/org/repo.git/': 403`),
			want:   checkpointFailureUnknown,
			absent: []string{"ghp_", "github.com", "C:\\"},
		},
		{
			name:   "unknown failure never leaks a private path",
			err:    errors.New(`采集阶段：open C:\Users\private-user\.codex\sessions\x.jsonl: access denied`),
			want:   checkpointFailureUnknown,
			absent: []string{"private-user", "C:\\", ".codex"},
		},
		{
			name: "over-long detail is replaced",
			err:  fmt.Errorf("检查点暂不支持 %s", strings.Repeat("x", 4096)),
			want: "文件未通过检查点预检。",
		},
		{
			name: "adapter external attachment clause gets the hint",
			err:  fmt.Errorf("采集阶段：%w", errors.New("Codex 原生依赖缺失、不完整或尚未支持：第 1328 行引用外部本地附件")),
			want: "Codex 原生依赖缺失、不完整或尚未支持：第 1328 行引用外部本地附件。如需保存本机图片或音频，请为 Hub 与 Runner 启用 --native-attachments-enabled，并在 Runner 配置 --attachment-root。",
		},
		{
			name: "adapter native dependency refusal without an attachment",
			err:  fmt.Errorf("采集阶段：%w", errors.New("Claude 原生依赖缺失、不完整或尚未支持")),
			want: checkpointFailureNative,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := checkpointFailureDetail(tc.err)
			if got != tc.want {
				t.Fatalf("detail = %q, want %q", got, tc.want)
			}
			for _, absent := range tc.absent {
				if strings.Contains(got, absent) {
					t.Fatalf("detail leaks %q: %q", absent, got)
				}
			}
			if strings.Contains(got, "\n") {
				t.Fatalf("detail is not single-line: %q", got)
			}
		})
	}
}

// TestCheckpointFailureDetailIsStable proves a nil cause never panics and that
// the fallback stays the historical sentence the Hub UI already handles.
func TestCheckpointFailureDetailIsStable(t *testing.T) {
	if got := checkpointFailureDetail(nil); got != checkpointFailureUnknown {
		t.Fatalf("nil detail = %q", got)
	}
	if got := checkpointFailureDetail(content.ErrBlobQuotaExceeded); got != checkpointFailureQuota {
		t.Fatalf("quota detail = %q", got)
	}
}

// TestAgentstateSentinelsStayClassified is the contract test for the typed
// rules. Renaming an agentstate sentinel message must fail here rather than
// silently degrading to the generic fallback, because the Agent-state package
// documents these messages as path-free and therefore safe to show.
func TestAgentstateSentinelsStayClassified(t *testing.T) {
	attachment := []error{
		agentstate.ErrAttachmentPolicy,
		agentstate.ErrAttachmentMissing,
		agentstate.ErrAttachmentChanged,
		agentstate.ErrAttachmentTooLarge,
		agentstate.ErrAttachmentUnsupported,
		agentstate.ErrAttachmentRefMismatch,
		agentstate.ErrUnsupportedManifestFormat,
		agentstate.ErrAttachmentReadOnly,
	}
	for _, cause := range attachment {
		t.Run(cause.Error(), func(t *testing.T) {
			wrapped := fmt.Errorf("采集阶段：%w：detail", cause)
			got := checkpointFailureDetail(wrapped)
			if got == checkpointFailureUnknown {
				t.Fatalf("%v fell back to the generic detail", cause)
			}
			if !strings.Contains(got, checkpointAttachmentHint) {
				t.Fatalf("%q is missing the attachment hint", got)
			}
			if strings.Contains(got, "采集阶段：") {
				t.Fatalf("%q kept the phase wrapper", got)
			}
		})
	}

	for _, cause := range []error{agentstate.ErrSourceChanged, agentstate.ErrIncompleteTranscript} {
		if got := checkpointFailureDetail(fmt.Errorf("采集阶段：%w", cause)); got != checkpointFailureBusy {
			t.Fatalf("%v detail = %q, want the busy sentence", cause, got)
		}
	}

	cli := fmt.Errorf("采集阶段：%w：%s", agentstate.ErrCLIVersionUnsupported, "Codex 0.167.0-alpha.4.1")
	if got := checkpointFailureDetail(cli); !strings.Contains(got, "0.167.0-alpha.4.1") {
		t.Fatalf("cli detail = %q, want the version", got)
	}
}
