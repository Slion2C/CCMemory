package devices_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	. "agentrepo/internal/devices"
	testsupport "agentrepo/internal/testsupport"
)

func TestCreatePairingRequiresExplicitRepositoryGrant(t *testing.T) {
	devices := NewDevices(testsupport.OpenAuthStore(t), nil)
	ctx := context.Background()
	for _, test := range []struct {
		name  string
		repos []string
	}{
		{name: "missing", repos: nil},
		{name: "empty", repos: []string{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			pairing, err := devices.CreatePairing(ctx, "desk", test.repos)
			if err == nil || pairing.Token != "" || len(pairing.AllowedRepos) != 0 {
				t.Fatalf("unspecified repositories: token-present=%v grants=%v err=%v", pairing.Token != "", pairing.AllowedRepos, err)
			}
		})
	}
	pairing, err := devices.CreatePairing(ctx, "desk", []string{"*"})
	if err != nil || pairing.Token == "" || len(pairing.AllowedRepos) != 1 || pairing.AllowedRepos[0] != "*" {
		t.Fatalf("explicit all-repository grant: token-present=%v grants=%v err=%v", pairing.Token != "", pairing.AllowedRepos, err)
	}
}

func TestRevokeKicksLiveConnection(t *testing.T) {
	store := testsupport.OpenAuthStore(t)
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
	token, err := devices.Pair(ctx, PairInput{
		Token: pairing.Token, DeviceID: deviceID, RuntimeID: runtimeID, Name: "书房",
		OS: "windows", Arch: "amd64", Hostname: "desk",
		Capabilities: DeviceCapabilities{Agents: []AgentCapability{{Name: "codex", Version: "9.9.9", Available: true}}},
	})
	if err != nil || !strings.HasPrefix(token, "ard_") {
		t.Fatalf("pair = %q %v", token, err)
	}
	if _, err := devices.Pair(ctx, PairInput{Token: pairing.Token, DeviceID: "dev-second01", RuntimeID: "rt-second01"}); !errors.Is(err, ErrPairingRejected) {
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
	updated, err := devices.Touch(ctx, deviceID, Presence{Type: "heartbeat", RuntimeID: "rt-later"})
	if err != nil || updated {
		t.Fatalf("touch after revoke = %v %v", updated, err)
	}
	listed, err = devices.List(ctx)
	if err != nil || len(listed) != 1 || listed[0].Online || listed[0].Status != "revoked" {
		t.Fatalf("revoked list = %+v %v", listed, err)
	}
}

func TestAttachAfterRevokeDoesNotRegister(t *testing.T) {
	devices := NewDevices(testsupport.OpenAuthStore(t), nil)
	ctx := context.Background()
	pairing, err := devices.CreatePairing(ctx, "desk", []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	const deviceID = "dev-race0001"
	token, err := devices.Pair(ctx, PairInput{
		Token: pairing.Token, DeviceID: deviceID, RuntimeID: "rt-race0001", Name: "desk",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := devices.Authenticate(ctx, token); err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{})
	unregister, err := devices.Attach(ctx, token, func() { close(closed) })
	if err != nil {
		t.Fatal(err)
	}
	if err := devices.Revoke(ctx, deviceID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("attached socket was not closed")
	}
	unregister()
	if _, err := devices.Authenticate(ctx, token); err == nil {
		t.Fatal("authenticate still succeeded after revoke")
	}

	// The window the handler used to have: authentication has already
	// succeeded, revoke has finished, and only then is the socket published.
	published := false
	if _, err := devices.Attach(ctx, token, func() { published = true }); !errors.Is(err, ErrDeviceToken) || published || devices.Online(deviceID) {
		t.Fatalf("attach after revoke = %v published=%v online=%v", err, published, devices.Online(deviceID))
	}
}

func TestRevokeAndAttachLeaveNoSocket(t *testing.T) {
	devices := NewDevices(testsupport.OpenAuthStore(t), nil)
	ctx := context.Background()
	pairing, err := devices.CreatePairing(ctx, "desk", []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	const deviceID = "dev-race0002"
	token, err := devices.Pair(ctx, PairInput{
		Token: pairing.Token, DeviceID: deviceID, RuntimeID: "rt-race0002",
	})
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for n := 0; n < 30; n++ {
				unregister, err := devices.Attach(ctx, token, func() {})
				if err != nil {
					continue
				}
				unregister()
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		if err := devices.Revoke(ctx, deviceID); err != nil {
			t.Errorf("revoke: %v", err)
		}
	}()
	close(start)
	wg.Wait()
	if devices.Online(deviceID) {
		t.Fatal("a control socket stayed registered after revoke")
	}
	if _, err := devices.Attach(ctx, token, func() {}); !errors.Is(err, ErrDeviceToken) {
		t.Fatalf("attach after concurrent revoke = %v", err)
	}
}

func TestCloseAllDropsSocketsAndRejectsAttach(t *testing.T) {
	devices := NewDevices(testsupport.OpenAuthStore(t), nil)
	ctx := context.Background()
	pairing, err := devices.CreatePairing(ctx, "desk", []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	const deviceID = "dev-closeall1"
	token, err := devices.Pair(ctx, PairInput{
		Token: pairing.Token, DeviceID: deviceID, RuntimeID: "rt-closeall1",
	})
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{})
	if _, err := devices.Attach(ctx, token, func() { close(closed) }); err != nil {
		t.Fatal(err)
	}
	devices.CloseAll()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("CloseAll did not drop the socket")
	}
	if devices.Online(deviceID) {
		t.Fatal("socket still registered after CloseAll")
	}
	if _, err := devices.Attach(ctx, token, func() {}); !errors.Is(err, ErrDeviceToken) {
		t.Fatalf("attach after CloseAll = %v", err)
	}
}

func TestKickDoesNotWaitOnABlockedCallback(t *testing.T) {
	reg := NewRunnerRegistry()
	release := make(chan struct{})
	defer close(release)
	var mu sync.Mutex
	var ran []int
	reg.Register("dev-kick0001", func() {
		mu.Lock()
		ran = append(ran, 1)
		mu.Unlock()
		<-release
	})
	reg.Register("dev-kick0001", func() {
		mu.Lock()
		ran = append(ran, 2)
		mu.Unlock()
	})
	started := time.Now()
	reg.Kick("dev-kick0001")
	if elapsed := time.Since(started); elapsed > 1500*time.Millisecond {
		t.Fatalf("kick blocked for %s", elapsed)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ran) != 2 {
		t.Fatalf("callbacks ran %v", ran)
	}
	if reg.Online("dev-kick0001") {
		t.Fatal("kicked device still online")
	}
}

func TestPairingNameWinsWhenRunnerOmitsName(t *testing.T) {
	devices := NewDevices(testsupport.OpenAuthStore(t), nil)
	ctx := context.Background()
	pairing, err := devices.CreatePairing(ctx, "书房电脑", []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	token, err := devices.Pair(ctx, PairInput{
		Token: pairing.Token, DeviceID: "dev-name0001", RuntimeID: "rt-name0001", Name: "  ",
	})
	if err != nil {
		t.Fatal(err)
	}
	device, err := devices.Authenticate(ctx, token)
	if err != nil || device.Name != "书房电脑" {
		t.Fatalf("pairing name = %+v %v", device, err)
	}

	explicit, err := devices.CreatePairing(ctx, "配对名", []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	token, err = devices.Pair(ctx, PairInput{
		Token: explicit.Token, DeviceID: "dev-name0002", RuntimeID: "rt-name0002", Name: "笔记本",
	})
	if err != nil {
		t.Fatal(err)
	}
	device, err = devices.Authenticate(ctx, token)
	if err != nil || device.Name != "笔记本" {
		t.Fatalf("runner name = %+v %v", device, err)
	}

	blank, err := devices.CreatePairing(ctx, "", []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	token, err = devices.Pair(ctx, PairInput{
		Token: blank.Token, DeviceID: "dev-name0003", RuntimeID: "rt-name0003",
	})
	if err != nil {
		t.Fatal(err)
	}
	device, err = devices.Authenticate(ctx, token)
	if err != nil || device.Name != "设备" {
		t.Fatalf("default name = %+v %v", device, err)
	}
}

func TestPairRejectsBadIdentity(t *testing.T) {
	devices := NewDevices(testsupport.OpenAuthStore(t), nil)
	ctx := context.Background()
	pairing, err := devices.CreatePairing(ctx, "", []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = devices.Pair(ctx, PairInput{Token: pairing.Token, DeviceID: "short", RuntimeID: "rt-runtime01"})
	if err == nil || !strings.Contains(err.Error(), "设备标识") {
		t.Fatalf("bad id = %v", err)
	}
	if _, err := devices.Pair(ctx, PairInput{Token: pairing.Token, DeviceID: "dev-stable01", RuntimeID: "rt-runtime01"}); err != nil {
		t.Fatal(err)
	}
}
