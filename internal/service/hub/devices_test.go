package hub

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/model"
	"agentrepo/internal/repository/hubdb"
)

func TestRevokeKicksLiveConnection(t *testing.T) {
	store := openAuthStore(t)
	devices := NewDevices(store, nil)
	ctx := context.Background()
	pairing, err := devices.CreatePairing(ctx, "书房", []string{"CCMemory"})
	if err != nil || !strings.HasPrefix(pairing.Token, "arp_") || time.Until(pairing.ExpiresAt) > 16*time.Minute {
		t.Fatalf("pairing = %+v %v", pairing, err)
	}
	const (
		deviceID  = "dev-stable01"
		runtimeID = "rt-runtime01"
	)
	token, err := devices.Pair(ctx, model.PairRequest{
		Token: pairing.Token, DeviceID: deviceID, RuntimeID: runtimeID, Name: "书房",
		OS: "windows", Arch: "amd64", Hostname: "desk",
		Capabilities: model.DeviceCapabilities{Agents: []model.AgentCapability{{Name: "codex", Version: "9.9.9", Available: true}}},
	})
	if err != nil || !strings.HasPrefix(token, "ard_") {
		t.Fatalf("pair = %q %v", token, err)
	}
	if _, err := devices.Pair(ctx, model.PairRequest{Token: pairing.Token, DeviceID: "dev-second01", RuntimeID: "rt-second01"}); !errors.Is(err, hubdb.ErrPairingRejected) {
		t.Fatalf("second pair = %v", err)
	}
	authed, err := devices.Authenticate(ctx, token)
	if err != nil || authed.ID != deviceID || !authed.Online {
		t.Fatalf("authenticate = %+v %v", authed, err)
	}

	closed := make(chan struct{})
	unregister := devices.Register(deviceID, func() { close(closed) })
	listed, err := devices.List(ctx)
	if err != nil || len(listed) != 1 || !listed[0].Online || listed[0].RuntimeID != runtimeID {
		t.Fatalf("online list = %+v %v", listed, err)
	}
	if err := devices.Revoke(ctx, deviceID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("revoke did not close the live socket")
	}
	unregister()
	if _, err := devices.Authenticate(ctx, token); !errors.Is(err, ErrDeviceToken) {
		t.Fatalf("revoked authenticate = %v", err)
	}
	updated, err := devices.Touch(ctx, deviceID, model.RunnerFrame{Type: "heartbeat", RuntimeID: "rt-later"})
	if err != nil || updated {
		t.Fatalf("touch after revoke = %v %v", updated, err)
	}
	listed, err = devices.List(ctx)
	if err != nil || len(listed) != 1 || listed[0].Online || listed[0].Status != "revoked" {
		t.Fatalf("revoked list = %+v %v", listed, err)
	}
}

func TestPairRejectsBadIdentity(t *testing.T) {
	devices := NewDevices(openAuthStore(t), nil)
	ctx := context.Background()
	pairing, err := devices.CreatePairing(ctx, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = devices.Pair(ctx, model.PairRequest{Token: pairing.Token, DeviceID: "short", RuntimeID: "rt-runtime01"})
	if err == nil || !strings.Contains(err.Error(), "设备标识") {
		t.Fatalf("bad id = %v", err)
	}
	if _, err := devices.Pair(ctx, model.PairRequest{Token: pairing.Token, DeviceID: "dev-stable01", RuntimeID: "rt-runtime01"}); err != nil {
		t.Fatal(err)
	}
}
