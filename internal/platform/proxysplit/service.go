package proxysplit

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"agentrepo/internal/platform/atomicfile"
	"github.com/gofrs/flock"
)

// System is the Windows-specific half of this feature. Tests provide a fake so
// the configuration logic runs on any host.
type System interface {
	// ProxyState reads the current user's effective WinINet proxy.
	ProxyState() (SystemProxyState, error)
	// SetBypass replaces ProxyOverride with the given entries.
	SetBypass(entries []string) error
	// RunningProcesses lists executable names without their path.
	RunningProcesses() ([]string, error)
	// ClientInfo returns paths, version and installation for one client.
	ClientInfo(Client) ClientInfo
}

// ClientInfo is what the machine knows about an installed client.
type ClientInfo struct {
	Installed  bool
	ConfigPath string
	ExePath    string
	Version    string
	// ProcessNames are the executable names that mean "running".
	ProcessNames []string
}

// Service performs detection, apply and rollback under one local lock.
type Service struct {
	system System
	// opsRoot holds operation records and the pre-edit backups.
	opsRoot string
	mu      sync.Mutex
	lock    *flock.Flock
}

// New binds the service to a system view and an operation-root directory.
func New(system System, opsRoot string) *Service {
	return &Service{system: system, opsRoot: opsRoot}
}

// wantedEntries is the single addition this release makes.
var wantedEntries = []string{DomainSuffix}

// clientName is the display name used in the Local UI.
func clientName(client Client) string {
	switch client {
	case ClientFlClash:
		return "FlClash"
	case ClientClashVerge:
		return "Clash Verge Rev"
	default:
		return string(client)
	}
}

// Describe returns every installed client and the effective Windows proxy.
func (s *Service) Describe() (Snapshot, error) {
	proxy, err := s.system.ProxyState()
	if err != nil {
		return Snapshot{}, err
	}
	running, err := s.system.RunningProcesses()
	if err != nil {
		return Snapshot{}, err
	}

	type candidate struct {
		client Client
		info   ClientInfo
	}
	installed := make([]candidate, 0, 2)
	activelyRunning := 0
	for _, client := range []Client{ClientFlClash, ClientClashVerge} {
		info := s.system.ClientInfo(client)
		if !info.Installed || info.ConfigPath == "" {
			continue
		}
		if processMatches(info.ProcessNames, running) {
			activelyRunning++
		}
		installed = append(installed, candidate{client: client, info: info})
	}
	// Two clients that both look active are the classic "two virtual adapters"
	// case; refuse to pick one instead of making the choice silently.
	if activelyRunning > 1 {
		proxy.Conflict = "检测到多个代理客户端同时在运行，无法确定系统代理归属"
	}

	snapshot := Snapshot{SystemProxy: proxy}
	for _, entry := range installed {
		detection := Detection{
			Client:     entry.client,
			Name:       clientName(entry.client),
			Version:    entry.info.Version,
			ConfigPath: entry.info.ConfigPath,
			Running:    processMatches(entry.info.ProcessNames, running),
			Status:     StatusReady,
		}
		raw, readErr := os.ReadFile(entry.info.ConfigPath)
		if readErr != nil {
			detection.Status = StatusUnsupported
			detection.Reason = "配置无法读取：" + readErr.Error()
			snapshot.Clients = append(snapshot.Clients, detection)
			continue
		}
		detection.Revision = Fingerprint(raw)
		s.prefill(entry.client, raw, &detection)
		s.classify(entry.client, entry.info, proxy, detection.Running, &detection)
		detection.RollbackOperationID = s.latestOperation(entry.client)
		snapshot.Clients = append(snapshot.Clients, detection)
	}
	return snapshot, nil
}

// processMatches reports whether any listed executable is running.
func processMatches(names, running []string) bool {
	for _, name := range names {
		for _, current := range running {
			if strings.EqualFold(strings.TrimSuffix(current, ".exe"), strings.TrimSuffix(name, ".exe")) {
				return true
			}
		}
	}
	return false
}

// prefill reads the client's own view of its mode and existing entries.
func (s *Service) prefill(client Client, raw []byte, detection *Detection) {
	switch client {
	case ClientFlClash:
		document, err := ParseFlClash(raw)
		if err != nil {
			return
		}
		detection.Mode = document.Mode()
		existing, ok := document.BypassDomains()
		if !ok {
			return
		}
		detection.Present, detection.Pending = splitWanted(existing)
	case ClientClashVerge:
		document := ParseVerge(raw)
		detection.Mode = ModeSystemProxy
		detection.Present, detection.Pending = splitWanted(document.EffectiveBypass())
	}
}

// classify decides whether the client can be configured automatically.
func (s *Service) classify(client Client, info ClientInfo, proxy SystemProxyState, running bool, detection *Detection) {
	if layout := layoutProblem(client, info.ConfigPath); layout != "" {
		detection.Status = StatusUnsupported
		detection.Reason = layout
		detection.ManualSteps = layoutSteps(client)
		return
	}
	if proxy.AutoConfig != "" {
		detection.Status = StatusManual
		detection.Reason = "当前使用 PAC 自动配置脚本，绕过列表不生效"
		detection.ManualSteps = []string{
			"在该客户端关闭 PAC/自动配置，改用系统代理模式",
			"确认 Windows「设置 → 网络 → 代理」不再填写自动配置脚本地址",
			"重新检测后再一键配置",
		}
		return
	}
	if detection.Mode == ModeTUN {
		detection.Status = StatusManual
		detection.Reason = "该客户端已启用 TUN（虚拟网卡），流量不经过系统代理绕过列表"
		detection.ManualSteps = []string{
			"在客户端关闭 TUN，只保留系统代理模式",
			"如必须使用 TUN，请在客户端手动排除 100.64.0.0/10 与 fd7a:115c:a1e0::/48 路由",
			"并在 DNS fake-IP 排除列表加入 +.ts.net",
		}
		return
	}
	if client == ClientClashVerge && !VergeAutoWriteAllowed(info.Version) {
		detection.Status = StatusManual
		if info.Version == "" {
			detection.Reason = "无法读取版本，本版本不对该客户端自动写入配置"
		} else {
			detection.Reason = "该版本（" + info.Version + "）尚未完成实机验证，本版本不自动写入配置"
		}
		detection.ManualSteps = []string{
			"在客户端「设置 → 系统代理 → 绕过」中手动加入 *.ts.net",
			"确认代理模式为系统代理而非 TUN",
			"如改用已验证版本，重新检测后可一键配置",
		}
		return
	}
	if !running {
		detection.Status = StatusManual
		detection.Reason = "客户端未运行；写入后需要启动客户端才会生效"
		detection.ManualSteps = []string{
			"先启动客户端并确认系统代理已开启",
			"重新检测后再一键配置",
		}
		return
	}
	if conflict := proxy.Conflict; conflict != "" {
		detection.Status = StatusManual
		detection.Reason = conflict
		detection.ManualSteps = []string{
			"只保留一个代理客户端接管系统代理",
			"关闭另一个客户端的系统代理开关后重新检测",
		}
		return
	}
	if detection.Mode == ModeUnknown {
		detection.Status = StatusManual
		detection.Reason = "无法判断该客户端当前的代理模式"
		detection.ManualSteps = []string{"在客户端确认使用系统代理模式后重新检测"}
	}
}

// layoutProblem returns a concrete problem for a client's file.
func layoutProblem(client Client, path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "配置无法读取：" + err.Error()
	}
	switch client {
	case ClientFlClash:
		return VerifyFlClashLayout(raw)
	case ClientClashVerge:
		return VerifyVergeLayout(raw)
	}
	return ""
}

// layoutSteps are the in-client actions for a layout mismatch.
func layoutSteps(client Client) []string {
	switch client {
	case ClientFlClash:
		return []string{
			"确认客户端为 FlClash 0.9.x（本次验证版本）",
			"在客户端「设置 → 网络 → 绕过域名」手动加入 *.ts.net",
			"若为其他版本或自定义配置布局，不要使用自动配置",
		}
	case ClientClashVerge:
		return []string{
			"在客户端「设置 → 系统代理 → 绕过」手动加入 *.ts.net",
			"确认配置目录未被迁移或手改",
		}
	}
	return nil
}

// splitWanted divides the wanted entries into already-present and pending.
func splitWanted(existing []string) (present, pending []string) {
	for _, wanted := range wantedEntries {
		found := false
		for _, value := range existing {
			if strings.EqualFold(strings.TrimSpace(value), wanted) {
				found = true
				break
			}
		}
		if found {
			present = append(present, wanted)
		} else {
			pending = append(pending, wanted)
		}
	}
	return present, pending
}

// operationRecord is the on-disk state needed to undo one apply.
type operationRecord struct {
	OperationID       string
	Client            Client
	ConfigPath        string
	BackupName        string
	BeforeFingerprint string
	AfterFingerprint  string
	BeforeBypass      []string
	BypassPresent     bool
	AfterBypass       []string
	CreatedAt         string
}

// Apply adds the wanted entries to one client and records how to undo it.
func (s *Service) Apply(client Client, revision string) (Outcome, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.lockFile(); err != nil {
		return Outcome{}, err
	}
	defer s.unlockFile()

	snapshot, err := s.Describe()
	if err != nil {
		return Outcome{}, err
	}
	detection, ok := findDetection(snapshot, client)
	if !ok {
		return Outcome{State: OutcomeManual, Message: "未检测到该客户端"}, nil
	}
	if detection.Status != StatusReady {
		return Outcome{State: OutcomeManual, Message: detection.Reason, Hints: detection.ManualSteps}, nil
	}
	if revision != "" && revision != detection.Revision {
		return Outcome{}, ErrStaleRevision
	}
	if len(detection.Pending) == 0 {
		return s.finishAlready(detection)
	}

	raw, err := os.ReadFile(detection.ConfigPath)
	if err != nil {
		return Outcome{}, err
	}
	beforeFingerprint := Fingerprint(raw)
	if beforeFingerprint != detection.Revision {
		return Outcome{}, ErrStaleRevision
	}

	updated, added, transformErr := transform(client, raw, wantedEntries)
	if transformErr != nil {
		return Outcome{State: OutcomeFailed, Message: transformErr.Error()}, nil
	}
	if len(added) == 0 {
		return s.finishAlready(detection)
	}

	operationID, err := newOperationID()
	if err != nil {
		return Outcome{}, err
	}
	record := operationRecord{
		OperationID:       operationID,
		Client:            client,
		ConfigPath:        detection.ConfigPath,
		BackupName:        "config.before",
		BeforeFingerprint: beforeFingerprint,
		AfterFingerprint:  Fingerprint(updated),
		BeforeBypass:      snapshot.SystemProxy.Bypass,
		BypassPresent:     snapshot.SystemProxy.BypassPresent,
		CreatedAt:         time.Now().UTC().Format(time.RFC3339),
	}
	operationDir := s.operationDir(operationID)
	if err := os.MkdirAll(operationDir, 0o700); err != nil {
		return Outcome{}, err
	}
	if err := os.WriteFile(filepath.Join(operationDir, record.BackupName), raw, 0o600); err != nil {
		return Outcome{}, err
	}

	if err := atomicfile.Write(detection.ConfigPath, updated); err != nil {
		// Restore the original bytes so a failed write leaves no partial state.
		_ = atomicfile.Write(detection.ConfigPath, raw)
		_ = os.RemoveAll(operationDir)
		return Outcome{State: OutcomeFailed, Message: "写入配置失败：" + err.Error()}, nil
	}
	readBack, err := os.ReadFile(detection.ConfigPath)
	if err != nil || Fingerprint(readBack) != record.AfterFingerprint {
		_ = atomicfile.Write(detection.ConfigPath, raw)
		_ = os.RemoveAll(operationDir)
		return Outcome{State: OutcomeFailed, Message: "写入后校验失败，已恢复原配置"}, nil
	}

	proxy, err := s.system.ProxyState()
	if err != nil {
		return Outcome{}, err
	}
	if detectionClaimsProxy(client, readBack, proxy) {
		merged, _ := MergeUnique(proxy.Bypass, wantedEntries)
		joined := JoinBypass(merged)
		if joined != JoinBypass(proxy.Bypass) {
			if err := s.system.SetBypass(merged); err != nil {
				return Outcome{State: OutcomeFailed, OperationID: operationID, Message: "配置已写入，但更新系统代理绕过失败：" + err.Error()}, nil
			}
			record.AfterBypass = merged
		}
	}

	encoded, err := json.Marshal(record)
	if err != nil {
		return Outcome{}, err
	}
	if err := os.WriteFile(filepath.Join(operationDir, "operation.json"), encoded, 0o600); err != nil {
		return Outcome{}, err
	}
	return s.verifyOutcome(client, record, added)
}

// finishAlready reports that nothing needed to change.
func (s *Service) finishAlready(detection *Detection) (Outcome, error) {
	proxy, err := s.system.ProxyState()
	if err != nil {
		return Outcome{}, err
	}
	if !proxy.Enabled || !containsEntry(proxy.Bypass, DomainSuffix) {
		hints := []string{"客户端已包含 *.ts.net，但 Windows 代理绕过未生效；请开启系统代理后重新检测"}
		return Outcome{State: OutcomeSavedUnverified, Message: "客户端配置已包含所需条目", Hints: hints}, nil
	}
	return Outcome{State: OutcomeAlready, Message: "已包含 *.ts.net，无需修改"}, nil
}

// verifyOutcome decides whether the browser path is confirmed.
func (s *Service) verifyOutcome(client Client, record operationRecord, added []string) (Outcome, error) {
	proxy, err := s.system.ProxyState()
	if err != nil {
		return Outcome{}, err
	}
	confirmed := proxy.Enabled && containsEntry(proxy.Bypass, DomainSuffix)
	outcome := Outcome{
		State:       OutcomeApplied,
		OperationID: record.OperationID,
		Message:     "已追加 " + strings.Join(added, "、"),
	}
	if !confirmed {
		// Saved and confirmed are two different facts; say so instead of
		// claiming success the browser has not shown yet.
		outcome.State = OutcomeSavedUnverified
		outcome.Hints = []string{
			"客户端配置已保存，但 Windows 代理绕过未确认",
			"请在客户端开启系统代理后重新检测",
		}
	} else {
		outcome.Hints = []string{"可在客户端切换节点或更新订阅后复测 MagicDNS 入口"}
	}
	return outcome, nil
}

// Rollback restores the pre-apply file and bypass list for one operation.
func (s *Service) Rollback(client Client, operationID string) (Outcome, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.lockFile(); err != nil {
		return Outcome{}, err
	}
	defer s.unlockFile()

	record, err := s.loadRecord(operationID)
	if err != nil {
		return Outcome{State: OutcomeFailed, Message: err.Error()}, nil
	}
	if record.Client != client {
		return Outcome{State: OutcomeConflict, Message: "该操作不属于所选客户端"}, nil
	}
	current, err := os.ReadFile(record.ConfigPath)
	if err != nil {
		return Outcome{State: OutcomeFailed, Message: "配置无法读取：" + err.Error()}, nil
	}
	if Fingerprint(current) != record.AfterFingerprint {
		return Outcome{
			State:   OutcomeConflict,
			Message: "配置在上次应用后又被修改，未撤销",
			Hints:   []string{"备份仍保留在 " + s.operationDir(operationID)},
		}, nil
	}
	backup, err := os.ReadFile(filepath.Join(s.operationDir(operationID), record.BackupName))
	if err != nil {
		return Outcome{State: OutcomeFailed, Message: "备份丢失，未撤销"}, nil
	}
	if err := atomicfile.Write(record.ConfigPath, backup); err != nil {
		return Outcome{State: OutcomeFailed, Message: "恢复配置失败：" + err.Error()}, nil
	}
	if record.BypassPresent || len(record.BeforeBypass) > 0 {
		if err := s.system.SetBypass(record.BeforeBypass); err != nil {
			return Outcome{State: OutcomeFailed, Message: "配置已恢复，但代理绕过恢复失败：" + err.Error()}, nil
		}
	}
	return Outcome{
		State:       OutcomeRestored,
		OperationID: operationID,
		Message:     "已恢复应用前的配置与代理绕过",
	}, nil
}

// transform edits one client's document and reports what was added.
func transform(client Client, raw []byte, wanted []string) ([]byte, []string, error) {
	switch client {
	case ClientFlClash:
		document, err := ParseFlClash(raw)
		if err != nil {
			return nil, nil, err
		}
		added, err := document.MergeBypass(wanted)
		if err != nil {
			return nil, nil, err
		}
		if len(added) == 0 {
			return raw, nil, nil
		}
		encoded, err := document.Bytes()
		if err != nil {
			return nil, nil, err
		}
		return encoded, added, nil
	case ClientClashVerge:
		document := ParseVerge(raw)
		added, err := document.MergeBypass(wanted)
		if err != nil {
			return nil, nil, err
		}
		if len(added) == 0 {
			return raw, nil, nil
		}
		return document.Bytes(), added, nil
	}
	return nil, nil, ErrUnsupportedClient
}

// detectionClaimsProxy reports whether the client owns the Windows proxy.
func detectionClaimsProxy(client Client, raw []byte, proxy SystemProxyState) bool {
	if !proxy.Enabled {
		return false
	}
	if proxy.OwningClient != "" && proxy.OwningClient != string(client) {
		return false
	}
	return true
}

// is an internal helper that also serves the tests.
func containsEntry(entries []string, wanted string) bool {
	for _, entry := range entries {
		if strings.EqualFold(strings.TrimSpace(entry), wanted) {
			return true
		}
	}
	return false
}

func findDetection(snapshot Snapshot, client Client) (*Detection, bool) {
	for index := range snapshot.Clients {
		if snapshot.Clients[index].Client == client {
			return &snapshot.Clients[index], true
		}
	}
	return nil, false
}

func (s *Service) operationDir(operationID string) string {
	return filepath.Join(s.opsRoot, operationID)
}

func (s *Service) loadRecord(operationID string) (operationRecord, error) {
	if operationID == "" || strings.ContainsAny(operationID, `/\`) {
		return operationRecord{}, errors.New("操作编号无效")
	}
	raw, err := os.ReadFile(filepath.Join(s.operationDir(operationID), "operation.json"))
	if err != nil {
		return operationRecord{}, errors.New("找不到该操作记录")
	}
	var record operationRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return operationRecord{}, errors.New("操作记录损坏")
	}
	return record, nil
}

// latestOperation returns the newest undoable operation for one client.
func (s *Service) latestOperation(client Client) string {
	entries, err := os.ReadDir(s.opsRoot)
	if err != nil {
		return ""
	}
	type candidate struct {
		id      string
		created string
	}
	var found []candidate
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		record, err := s.loadRecord(entry.Name())
		if err != nil || record.Client != client {
			continue
		}
		found = append(found, candidate{id: record.OperationID, created: record.CreatedAt})
	}
	if len(found) == 0 {
		return ""
	}
	sort.Slice(found, func(left, right int) bool { return found[left].created < found[right].created })
	return found[len(found)-1].id
}

// lockFile serializes apply and rollback across AgentRepo processes on this
// machine, so two windows cannot edit the same file at once.
func (s *Service) lockFile() error {
	if s.opsRoot == "" {
		return nil
	}
	if err := os.MkdirAll(s.opsRoot, 0o700); err != nil {
		return err
	}
	if s.lock == nil {
		s.lock = flock.New(filepath.Join(s.opsRoot, "operation.lock"))
	}
	locked, err := s.lock.TryLock()
	if err != nil {
		return err
	}
	if !locked {
		return errors.New("另一个配置操作正在进行，请稍后再试")
	}
	return nil
}

func (s *Service) unlockFile() {
	if s.lock != nil {
		_ = s.lock.Unlock()
	}
}

// OperationRoot is exposed so the Local adapter can report where backups live.
func (s *Service) OperationRoot() string { return s.opsRoot }

// FormatHints joins hints for a compact log line.
func FormatHints(hints []string) string { return strings.Join(hints, " / ") }

// DescribeClient is a test seam returning a single detection.
func (s *Service) DescribeClient(client Client) (Detection, error) {
	snapshot, err := s.Describe()
	if err != nil {
		return Detection{}, err
	}
	detection, ok := findDetection(snapshot, client)
	if !ok {
		return Detection{}, fmt.Errorf("未检测到 %s", clientName(client))
	}
	return *detection, nil
}
