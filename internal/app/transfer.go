package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"agentrepo/internal/platform/fileidentity"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/storage/gitmeta"
	"agentrepo/internal/storage/sessionfs"
	"agentrepo/internal/transport/hubclient"
)

func transferPreparation(cfg Config, source runner.WorkspaceSource, snapshot func(context.Context, string, sessions.RunView) (string, error)) func(context.Context, string, sessions.ExecutionView) (sessions.TransferReport, error) {
	return func(ctx context.Context, token string, e sessions.ExecutionView) (sessions.TransferReport, error) {
		var report sessions.TransferReport
		t := e.Transfer
		if runtime.GOOS != "windows" {
			return report, fmt.Errorf("受管接力目前仅支持 Windows")
		}
		if t.Phase == "source" {
			items, _, err := source.Snapshot(ctx, t.Source.DeviceID)
			if err != nil {
				return report, err
			}
			for _, item := range items {
				if item.Key == t.Source.NativeKey {
					report.Workspace = gitmeta.ProbeDirectory(ctx, t.Source.DeviceID, item.CWD)
					if err = sessions.CheckTransferWorkspace(report.Workspace); err != nil {
						return report, err
					}
					report.ManifestSHA, err = snapshot(ctx, token, t.Source)
					return report, err
				}
			}
			return report, fmt.Errorf("源原生会话不存在")
		}
		report.Workspace = gitmeta.ProbeDirectory(ctx, t.Target.DeviceID, t.TargetCWD)
		if err := sessions.CheckTransferWorkspace(report.Workspace); err != nil {
			return report, err
		}
		if report.Workspace.RepoKey != t.SourceWorkspace.RepoKey || report.Workspace.HeadSHA != t.SourceWorkspace.HeadSHA {
			return report, fmt.Errorf("目标与源端必须属于同一仓库、同一 Git commit")
		}
		digest := t.PreviewSHA
		if t.Phase == "importing" {
			h := e.Handoffs[t.ID]
			if h.Evidence == nil {
				return report, fmt.Errorf("源停止证明未就绪")
			}
			digest = h.Evidence.ManifestSHA256
		}
		scratch, err := os.MkdirTemp("", "agentrepo-transfer-")
		if err != nil {
			return report, err
		}
		defer os.RemoveAll(scratch)
		client := &hubclient.BlobClient{HubURL: cfg.HubURL, Token: token, DownloadPrefix: "/api/hub/executions/" + e.Key + "/package/"}
		manifestPath := filepath.Join(scratch, "manifest.json")
		if err = client.Download(ctx, digest, manifestPath); err != nil {
			return report, err
		}
		raw, err := os.ReadFile(manifestPath)
		if err != nil {
			return report, err
		}
		engine := cfg.recoveryEngine()
		manifest, err := engine.ReadManifest(raw)
		if err != nil {
			return report, err
		}
		if manifest.SessionKey != t.Target.NativeKey {
			return report, fmt.Errorf("快照会话身份不匹配")
		}
		catalog := cfg.agentCatalog()
		bin, home := catalog.Executable(manifest.Agent), catalog.Home(manifest.Agent)
		if t.Target.RuntimeGeneration > 0 {
			sum := sha256.Sum256([]byte(t.Target.ID))
			home = catalog.NativeHome(manifest.Agent, filepath.Join(cfg.DataDir, "runner", "homes", hex.EncodeToString(sum[:]), manifest.Agent))
			if err := os.MkdirAll(home, 0700); err != nil {
				return report, err
			}
		}
		target, err := engine.ProbeTargetFor(ctx, manifest.Agent, bin, home)
		if err != nil {
			return report, err
		}
		target.CWD = t.TargetCWD
		staged, err := engine.Stage(ctx, manifest, scratch, client.Download)
		if err != nil {
			return report, err
		}
		plan, err := engine.PlanRestore(manifest, staged, target)
		if err != nil {
			return report, err
		}
		if t.Phase == "importing" {
			// Recheck the actual checkout immediately before applying. No Git writes.
			report.Workspace = gitmeta.ProbeDirectory(ctx, t.Target.DeviceID, t.TargetCWD)
			if err = sessions.CheckTransferWorkspace(report.Workspace); err != nil {
				return report, err
			}
			if report.Workspace.HeadSHA != t.SourceWorkspace.HeadSHA || report.Workspace.RepoKey != t.SourceWorkspace.RepoKey {
				return report, fmt.Errorf("目标工作区在预检后发生变化")
			}
			err = engine.ApplyRestore(ctx, plan)
			if err == nil && t.Target.RuntimeGeneration > 0 {
				cat := sessionfs.New([]sessions.Root{{Agent: manifest.Agent, Home: home}}, catalog.Transcripts()...)
				cat.DerivedDir = sessionfs.DerivedBase(cfg.DataDir)
				items, _ := cat.Refresh()
				for _, item := range items {
					if item.Key == t.Target.NativeKey {
						if known, ok := source.(interface{ Remember(sessions.Session) }); ok {
							known.Remember(item)
						}
						canonical, e := filepath.EvalSymlinks(item.Home)
						if e != nil {
							return report, e
						}
						canonical, e = filepath.Abs(canonical)
						if e != nil {
							return report, e
						}
						instance, e := fileidentity.ID(item.File)
						if e != nil {
							return report, e
						}
						report.CopyID = runner.PhysicalCopyID(t.Target.DeviceID, canonical, instance, item.Key)
						break
					}
				}
				if report.CopyID == "" {
					return report, fmt.Errorf("恢复后的目标 copy 无法识别")
				}
			}
		}
		return report, err
	}
}
