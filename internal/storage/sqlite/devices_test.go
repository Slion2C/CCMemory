package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	devices "agentrepo/internal/devices"
)

func TestPairingTokenRedeemsOnceUnderContention(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	const tokenHash = "pairing-hash"
	if err := s.InsertPairingToken(ctx, "pair-1", tokenHash, "书房", []string{"*"}, time.Now().Add(15*time.Minute)); err != nil {
		t.Fatal(err)
	}

	const n = 12
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	errs := make([]error, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			err := s.RedeemPairingToken(ctx, tokenHash, devices.Device{
				ID:        fmt.Sprintf("dev-%08d", i),
				Name:      "书房",
				RuntimeID: fmt.Sprintf("rt-%08d", i),
				OS:        "windows",
				Arch:      "amd64",
			}, fmt.Sprintf("device-hash-%d", i))
			errs[i] = err
			if err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("wins = %d", wins)
	}
	for _, err := range errs {
		if err != nil && !errors.Is(err, devices.ErrPairingRejected) {
			t.Fatal(err)
		}
	}

	if err := s.RedeemPairingToken(ctx, tokenHash, devices.Device{ID: "dev-again000", RuntimeID: "rt-again000"}, "another-hash"); !errors.Is(err, devices.ErrPairingRejected) {
		t.Fatalf("second redeem = %v", err)
	}
	if err := s.RedeemPairingToken(ctx, "missing", devices.Device{ID: "dev-missing0", RuntimeID: "rt-missing0"}, "hash"); !errors.Is(err, devices.ErrPairingRejected) {
		t.Fatalf("unknown code = %v", err)
	}
}

func TestExpiredPairingCodeIsRejected(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	if err := s.InsertPairingToken(ctx, "pair-old", "old-hash", "过期", []string{"alpha"}, time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	err := s.RedeemPairingToken(ctx, "old-hash", devices.Device{ID: "dev-expired", RuntimeID: "rt-expired"}, "new-hash")
	if !errors.Is(err, devices.ErrPairingRejected) {
		t.Fatalf("expired redeem = %v", err)
	}
	var used sql.NullString
	if err := s.write.QueryRowContext(ctx, `SELECT used_at FROM pairing_tokens WHERE id = 'pair-old'`).Scan(&used); err != nil {
		t.Fatal(err)
	}
	if used.Valid {
		t.Fatal("expired code was consumed")
	}
}

func TestRevokeClearsTokenAndIgnoresHeartbeat(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	const (
		deviceID  = "dev-revoke01"
		tokenHash = "live-token-hash"
	)
	if err := s.InsertPairingToken(ctx, "pair-live", "live-code", "笔记本", []string{"CCMemory"}, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	err := s.RedeemPairingToken(ctx, "live-code", devices.Device{
		ID: deviceID, Name: "笔记本", RuntimeID: "rt-first", OS: "windows", Arch: "amd64",
		Capabilities: devices.DeviceCapabilities{Agents: []devices.AgentCapability{{Name: "codex", Version: "1.0.0", Available: true}}},
	}, tokenHash)
	if err != nil {
		t.Fatal(err)
	}
	device, ok, err := s.DeviceByToken(ctx, tokenHash)
	if err != nil || !ok || device.RuntimeID != "rt-first" || device.Status != "active" {
		t.Fatalf("device = %+v ok=%v err=%v", device, ok, err)
	}
	if len(device.Capabilities.Agents) != 1 || device.Capabilities.Agents[0].Version != "1.0.0" {
		t.Fatalf("capabilities = %+v", device.Capabilities)
	}

	updated, err := s.TouchDevice(ctx, deviceID, "rt-beat", "", "", "", "")
	if err != nil || !updated {
		t.Fatalf("touch = %v %v", updated, err)
	}
	if err := s.RevokeDevice(ctx, deviceID); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.DeviceByToken(ctx, tokenHash); err != nil || ok {
		t.Fatalf("revoked token still authenticates: ok=%v err=%v", ok, err)
	}
	updated, err = s.TouchDevice(ctx, deviceID, "rt-after", "linux", "arm64", "host", `{"agents":[]}`)
	if err != nil {
		t.Fatal(err)
	}
	if updated {
		t.Fatal("heartbeat updated a revoked device")
	}
	if err := s.RevokeDevice(ctx, deviceID); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeDevice(ctx, "missing-device"); !errors.Is(err, devices.ErrDeviceNotFound) {
		t.Fatalf("missing revoke = %v", err)
	}

	var status string
	var hash sql.NullString
	var runtime string
	if err := s.write.QueryRowContext(ctx, `
		SELECT status, token_hash, runtime_id FROM devices WHERE id = ?
	`, deviceID).Scan(&status, &hash, &runtime); err != nil {
		t.Fatal(err)
	}
	if status != "revoked" || hash.Valid || runtime != "rt-beat" {
		t.Fatalf("status=%s hash=%v runtime=%s", status, hash, runtime)
	}
	listed, err := s.ListRunnerDevices(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].Status != "revoked" || listed[0].RevokedAt == nil {
		t.Fatalf("list = %+v", listed)
	}
}

func TestRedeemDoesNotReplaceLocalDevice(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	if err := s.InsertPairingToken(ctx, "pair-local", "code-hash", "本机", []string{"*"}, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	err := s.RedeemPairingToken(ctx, "code-hash", devices.Device{ID: s.DeviceID(), RuntimeID: "rt-local"}, "token-hash")
	if !errors.Is(err, devices.ErrLocalDevice) {
		t.Fatalf("redeem local = %v", err)
	}
	var role, status string
	if err := s.write.QueryRowContext(ctx, `SELECT role, status FROM devices WHERE id = ?`, s.DeviceID()).Scan(&role, &status); err != nil {
		t.Fatal(err)
	}
	if role != "local" || status != "active" {
		t.Fatalf("local device changed: role=%s status=%s", role, status)
	}
}
