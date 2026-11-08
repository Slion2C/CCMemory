package main

// Offline baseline task administration. This command is parsed before the
// generic server parser, so it never resolves the user's home, native homes,
// AGENTREPO_* credentials, origins or any server default. The data directory is
// mandatory and must already exist when the command runs; the offline app API
// takes the only lock and reports a missing or occupied directory without
// changing it.

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	app "agentrepo/internal/app"
	"agentrepo/internal/sessions/lineage"
)

// baselineTasksExpectedLedgerAbsent is the explicit "lineage had no ledger"
// marker. The CLI accepts no value other than a SHA-256 digest or this marker.
const baselineTasksExpectedLedgerAbsent = "absent"

// parseBaselineArgs parses `agentrepo baseline-tasks`. The default is a
// read-only safe listing. Discard requires every value the operator observed,
// so no lineage ID alone can silently remove a task.
func parseBaselineArgs(args []string, output io.Writer) (app.Config, error) {
	fs := flag.NewFlagSet("agentrepo baseline-tasks", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "用法：agentrepo baseline-tasks --data-dir ABS [--discard --lineage ID --expected-checkpoint ID --expected-ledger DIGEST|absent --expected-task-sha256 SHA]")
		fmt.Fprintln(fs.Output(), "默认列出基线任务的安全视图；--discard 需要全部期望值，且不回滚 Hub 检查点、不推进本地游标、不删除 CAS 对象。")
	}

	var (
		dataDir            string
		discard            bool
		lineageID          string
		checkpointID       string
		expectedLedger     string
		expectedTaskSHA256 string
	)
	fs.StringVar(&dataDir, "data-dir", "", "已存在的数据目录绝对路径（必填；不读取原生目录，也不会创建它）")
	fs.BoolVar(&discard, "discard", false, "隔离并移除一个保留或拒绝的基线任务；必须同时提供全部期望值")
	fs.StringVar(&lineageID, "lineage", "", "任务所属的租约标识（不透明 ID）")
	fs.StringVar(&checkpointID, "expected-checkpoint", "", "任务记录的检查点标识（不透明 ID）")
	fs.StringVar(&expectedLedger, "expected-ledger", "", "任务冻结的本地游标指纹 SHA-256，或 absent")
	fs.StringVar(&expectedTaskSHA256, "expected-task-sha256", "", "任务文件的 SHA-256 摘要")
	if err := fs.Parse(args); err != nil {
		return app.Config{}, err
	}
	if fs.NArg() != 0 {
		return app.Config{}, fmt.Errorf("无法识别的参数：%s", strings.Join(fs.Args(), " "))
	}

	dir := strings.TrimSpace(dataDir)
	if dir == "" {
		return app.Config{}, errors.New("baseline-tasks 需要显式的 --data-dir（绝对路径）")
	}
	if !filepath.IsAbs(dir) {
		return app.Config{}, fmt.Errorf("--data-dir 必须是绝对路径：%s", dir)
	}

	if !discard {
		// A lineage ID or any other expectation is a discard request that is
		// missing its explicit switch. Refusing here keeps a mistyped listing
		// from deleting a task.
		if lineageID != "" || checkpointID != "" || expectedLedger != "" || expectedTaskSHA256 != "" {
			return app.Config{}, errors.New("列出基线任务不接受 --lineage、--expected-checkpoint、--expected-ledger 或 --expected-task-sha256；丢弃必须显式加 --discard")
		}
		return app.Config{
			Kind:          app.BaselineTasks,
			DataDir:       dir,
			BaselineAdmin: &app.BaselineAdminRequest{Action: app.BaselineAdminList},
		}, nil
	}

	lineageID = strings.TrimSpace(lineageID)
	checkpointID = strings.TrimSpace(checkpointID)
	expectedLedger = strings.TrimSpace(expectedLedger)
	expectedTaskSHA256 = strings.TrimSpace(expectedTaskSHA256)
	switch {
	case lineageID == "":
		return app.Config{}, errors.New("--discard 需要 --lineage")
	case checkpointID == "":
		return app.Config{}, errors.New("--discard 需要 --expected-checkpoint")
	case expectedLedger == "":
		return app.Config{}, errors.New("--discard 需要 --expected-ledger（SHA-256 或 absent）")
	case expectedLedger != baselineTasksExpectedLedgerAbsent && !lineage.ValidHash(expectedLedger):
		return app.Config{}, fmt.Errorf("--expected-ledger 必须是 SHA-256 摘要或 absent：%s", expectedLedger)
	case !lineage.ValidHash(expectedTaskSHA256):
		return app.Config{}, fmt.Errorf("--expected-task-sha256 必须是 SHA-256 摘要：%s", expectedTaskSHA256)
	}
	return app.Config{
		Kind:    app.BaselineTasks,
		DataDir: dir,
		BaselineAdmin: &app.BaselineAdminRequest{
			Action:                    app.BaselineAdminDiscard,
			LineageID:                 lineageID,
			ExpectedCheckpointID:      checkpointID,
			ExpectedLedgerFingerprint: expectedLedger,
			ExpectedTaskSHA256:        expectedTaskSHA256,
		},
	}, nil
}
