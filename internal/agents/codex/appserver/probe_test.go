package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func newTestClient(t *testing.T, stateDir, version, mode string) *Client {
	t.Helper()
	client, err := New(Config{
		Home:         t.TempDir(),
		TurnTimeout:  2 * time.Second,
		CloseTimeout: 2 * time.Second,
		OutputLimit:  1 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	client.launch = testLauncher(t, stateDir, version, mode)
	return client
}

func TestProbeReportsSupportedCapabilities(t *testing.T) {
	stateDir := t.TempDir()
	workDir := t.TempDir()
	client := newTestClient(t, stateDir, "0.166.0", "")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	caps, err := client.Probe(ctx, workDir)
	if err != nil {
		t.Fatalf("Probe 失败：%v", err)
	}
	if caps.Version != "0.166.0" {
		t.Fatalf("版本 = %q", caps.Version)
	}
	if len(caps.Methods) == 0 {
		t.Fatal("缺少能力方法列表")
	}
	methods := caps.Methods
	assertContains(t, methods, "thread/start")
	assertContains(t, methods, "turn/start")
	assertContains(t, methods, "thread/resume")
	assertContains(t, methods, "thread/turns/list")

	state := readFakeState(t, stateDir)
	got := requestMethods(state)
	assertContains(t, got, "initialize")
	assertContains(t, got, "thread/start")
	assertContains(t, got, "thread/turns/list")
	assertContains(t, got, "turn/start")
	assertContains(t, got, "thread/resume")

	var start map[string]any
	for _, req := range state.Requests {
		if req.Method == "thread/start" {
			if err := json.Unmarshal(req.Params, &start); err != nil {
				t.Fatal(err)
			}
		}
	}
	if start["ephemeral"] != true {
		t.Fatalf("探测应创建临时线程：%v", start["ephemeral"])
	}
	if start["approvalPolicy"] != "never" || start["sandbox"] != "read-only" {
		t.Fatalf("探测未使用禁止审批/只读沙箱：%v", start)
	}
	if start["cwd"] != workDir {
		t.Fatalf("探测 cwd = %v，期望 %s", start["cwd"], workDir)
	}
}

func TestProbeRejectsUnsupportedVersion(t *testing.T) {
	stateDir := t.TempDir()
	client := newTestClient(t, stateDir, "0.100.0", "")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := client.Probe(ctx, t.TempDir())
	if err == nil {
		t.Fatal("旧版本应被拒绝")
	}
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("错误 = %v，期望 ErrUnsupported", err)
	}
	var unsupported *UnsupportedError
	if !errors.As(err, &unsupported) {
		t.Fatalf("错误类型 = %T", err)
	}
	if unsupported.Version != "0.100.0" {
		t.Fatalf("版本 = %q", unsupported.Version)
	}
}

func TestProbeReportsTimeoutDuringProtocolProbe(t *testing.T) {
	stateDir := t.TempDir()
	client := newTestClient(t, stateDir, "0.166.0", "ignore-turns-list")

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := client.Probe(ctx, t.TempDir())
	if err == nil {
		t.Fatal("探测超时必须失败")
	}
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("错误 = %v，期望 ErrTimeout", err)
	}
	var capabilityErr *CapabilityError
	if !errors.As(err, &capabilityErr) || capabilityErr.Phase != "thread/turns/list" {
		t.Fatalf("CapabilityError = %+v", capabilityErr)
	}
}

func TestProbeRejectsUnsafeThreadConfiguration(t *testing.T) {
	stateDir := t.TempDir()
	client := newTestClient(t, stateDir, "0.166.0", "unsafe-thread")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, err := client.Probe(ctx, t.TempDir())
	if err == nil {
		t.Fatal("app-server 未应用只读沙箱时必须失败")
	}
	if !errors.Is(err, ErrUnsafeConfig) {
		t.Fatalf("错误 = %v，期望 ErrUnsafeConfig", err)
	}
	var capabilityErr *CapabilityError
	if !errors.As(err, &capabilityErr) || capabilityErr.Phase != "thread/start" {
		t.Fatalf("CapabilityError = %+v", capabilityErr)
	}
}

func TestProbeRejectsUnsupportedProtocolMethod(t *testing.T) {
	stateDir := t.TempDir()
	client := newTestClient(t, stateDir, "0.166.0", "old-protocol")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := client.Probe(ctx, t.TempDir())
	if err == nil {
		t.Fatal("缺少 turn/start 的协议应被拒绝")
	}
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("错误 = %v，期望 ErrUnsupported", err)
	}
	var unsupported *UnsupportedError
	if !errors.As(err, &unsupported) {
		t.Fatalf("错误类型 = %T", err)
	}
	if unsupported.Method != "turn/start" {
		t.Fatalf("方法 = %q", unsupported.Method)
	}
}
