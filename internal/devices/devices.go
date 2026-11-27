package devices

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	auth "agentrepo/internal/auth"
)

const (
	prefixPairing = "arp_"
	prefixDevice  = "ard_"
	pairingTTL    = 15 * time.Minute
	maxCapability = 8192
	// closeBudget bounds revoke so one peer that ignores the close handshake
	// cannot stall the rest. Callbacks run together and the wait is capped.
	closeBudget = time.Second
)

var idPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{8,128}$`)

var (
	// ErrDeviceToken means the runner bearer is missing, unknown, or revoked.
	ErrDeviceToken = errors.New("设备令牌无效")
	// ErrPairingRejected is an unknown, expired, or already used pairing code.
	// ErrDeviceNotFound means the id is not a paired runner.
	// ErrLocalDevice means a runner tried to claim the catalog device row.
)

// RunnerRegistry tracks the live control sockets so a revoke can close them
// without waiting for the next heartbeat.
type RunnerRegistry struct {
	mu    sync.Mutex
	next  uint64
	conns map[string]map[uint64]func()
}

// NewRunnerRegistry returns an empty connection table.
func NewRunnerRegistry() *RunnerRegistry {
	return &RunnerRegistry{conns: map[string]map[uint64]func(){}}
}

// Register adds a live socket. The returned function detaches it. closeFn runs
// outside the registry lock.
func (r *RunnerRegistry) Register(id string, closeFn func()) func() {
	r.mu.Lock()
	if r.conns[id] == nil {
		r.conns[id] = map[uint64]func(){}
	}
	r.next++
	token := r.next
	r.conns[id][token] = closeFn
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		if set := r.conns[id]; set != nil {
			delete(set, token)
			if len(set) == 0 {
				delete(r.conns, id)
			}
		}
		r.mu.Unlock()
	}
}

// drain detaches every close callback for id. The caller runs them outside
// the registry lock.
func (r *RunnerRegistry) drain(id string) []func() {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.takeLocked(id)
}

// drainAll detaches every control socket. Shutdown uses it before SQLite closes.
func (r *RunnerRegistry) drainAll() []func() {
	r.mu.Lock()
	defer r.mu.Unlock()
	var fns []func()
	for id := range r.conns {
		fns = append(fns, r.takeLocked(id)...)
	}
	return fns
}

func (r *RunnerRegistry) takeLocked(id string) []func() {
	set := r.conns[id]
	delete(r.conns, id)
	fns := make([]func(), 0, len(set))
	for _, fn := range set {
		if fn != nil {
			fns = append(fns, fn)
		}
	}
	return fns
}

// Kick closes every live socket for id. Callbacks run concurrently and Kick
// returns within closeBudget even if one of them blocks.
func (r *RunnerRegistry) Kick(id string) {
	finishClosers(r.drain(id))
}

func finishClosers(fns []func()) {
	if len(fns) == 0 {
		return
	}
	var wg sync.WaitGroup
	wg.Add(len(fns))
	for _, fn := range fns {
		go func(fn func()) {
			defer wg.Done()
			fn()
		}(fn)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(closeBudget)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

// Online reports whether a control socket is currently registered.
func (r *RunnerRegistry) Online(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.conns[id]) > 0
}

// Devices pairs runners and remembers which sockets are connected.
type Devices struct {
	store Store
	live  *RunnerRegistry
	// mu keeps token re-check, socket registration and revoke on one lock.
	// A revoke that lands after Authenticate and before Register used to miss
	// the socket; both sides now take mu first.
	mu         sync.Mutex
	stopped    bool
	refresh    map[chan struct{}]bool
	scans      map[chan struct{}]string
	generation map[string]uint64
}

// NewDevices binds the device tables to a connection registry. A nil registry
// is replaced with an empty one.
func NewDevices(store Store, live *RunnerRegistry) *Devices {
	if live == nil {
		live = NewRunnerRegistry()
	}
	return &Devices{store: store, live: live, generation: map[string]uint64{}}
}

// CreatePairing issues a one-time code that expires in 15 minutes.
// Repository grants must be explicit: nil and empty lists are rejected. Callers
// requesting unrestricted device access must pass []string{"*"} deliberately.
func (d *Devices) CreatePairing(ctx context.Context, name string, repos []string) (PairingToken, error) {
	normalized, err := auth.NormalizeRepos(repos)
	if err != nil {
		return PairingToken{}, err
	}
	name = cleanDeviceName(name)
	raw, hash, err := auth.NewPrefixedToken(prefixPairing)
	if err != nil {
		return PairingToken{}, err
	}
	id, err := auth.NewID()
	if err != nil {
		return PairingToken{}, err
	}
	expires := time.Now().Add(pairingTTL)
	if err := d.store.InsertPairingToken(ctx, id, hash, name, normalized, expires); err != nil {
		return PairingToken{}, err
	}
	return PairingToken{
		Token:        raw,
		DeviceName:   name,
		AllowedRepos: normalized,
		ExpiresAt:    expires,
	}, nil
}

// Pair redeems a pairing code for a long-lived device token. The raw token is
// returned once; the database stores only its hash.
//
// The one-time code is consumed by the store's own write transaction, which is
// atomic, so the slow SQLite I/O runs outside Devices.mu. Only the short
// in-memory bookkeeping (generation bump and draining sockets that used the old
// token) holds the global lock; a pairing flood can no longer stall heartbeats,
// presence or Executions.Recover.
func (d *Devices) Pair(ctx context.Context, req PairInput) (string, error) {
	if !strings.HasPrefix(req.Token, prefixPairing) || len(req.Token) > 512 {
		return "", ErrPairingRejected
	}
	if !idPattern.MatchString(req.DeviceID) || !idPattern.MatchString(req.RuntimeID) {
		return "", errors.New("设备标识无效")
	}
	req.Capabilities.Agents = capAgents(req.Capabilities.Agents)
	body, err := json.Marshal(req.Capabilities)
	if err != nil {
		return "", err
	}
	if len(body) > maxCapability {
		return "", errors.New("能力摘要过长")
	}
	raw, hash, err := auth.NewPrefixedToken(prefixDevice)
	if err != nil {
		return "", err
	}
	device := Device{
		ID:           req.DeviceID,
		Name:         trimDeviceName(req.Name),
		RuntimeID:    req.RuntimeID,
		OS:           trimField(req.OS, 64),
		Arch:         trimField(req.Arch, 32),
		Hostname:     trimField(req.Hostname, 128),
		Capabilities: req.Capabilities,
	}
	d.mu.Lock()
	stopped := d.stopped
	d.mu.Unlock()
	if stopped {
		return "", ErrDeviceToken
	}
	// Pairing can replace a device's scope. The store consumes the code and
	// upserts the device in one transaction; a concurrent second redeem of the
	// same code still fails there.
	if err := d.store.RedeemPairingToken(ctx, auth.HashToken(req.Token), device, hash); err != nil {
		return "", err
	}
	// Short critical section: the new token invalidates sockets authenticated
	// with the old one, and snapshot ingest must see the new generation.
	d.mu.Lock()
	d.generation[device.ID]++
	fns := d.live.drain(device.ID)
	d.mu.Unlock()
	finishClosers(fns)
	return raw, nil
}

// Authenticate checks a device token and returns the active device.
func (d *Devices) Authenticate(ctx context.Context, token string) (Device, error) {
	if !strings.HasPrefix(token, prefixDevice) || len(token) > 512 {
		return Device{}, ErrDeviceToken
	}
	device, ok, err := d.store.DeviceByToken(ctx, auth.HashToken(token))
	if err != nil {
		return Device{}, err
	}
	if !ok || device.Status != "active" {
		return Device{}, ErrDeviceToken
	}
	device.Online = true
	return device, nil
}

// List returns runners with their live online flag. A revoked device is never
// reported online, even if a socket has not yet detached.
func (d *Devices) List(ctx context.Context) ([]Device, error) {
	devices, err := d.store.ListRunnerDevices(ctx)
	if err != nil {
		return nil, err
	}
	if devices == nil {
		devices = []Device{}
	}
	for i := range devices {
		devices[i].Online = devices[i].Status == "active" && d.live.Online(devices[i].ID)
	}
	return devices, nil
}

// Revoke marks the device revoked and closes its control sockets before returning.
// The database update and the registry removal share mu with Attach, so a
// socket cannot be published after the token has been rejected.
func (d *Devices) Revoke(ctx context.Context, id string) error {
	d.mu.Lock()
	err := d.store.RevokeDevice(ctx, id)
	var fns []func()
	if err == nil {
		fns = d.live.drain(id)
	}
	d.mu.Unlock()
	if err != nil {
		return err
	}
	finishClosers(fns)
	return nil
}

// Touch applies a hello, heartbeat or capabilities frame. It returns false
// when the device is no longer active.
func (d *Devices) Touch(ctx context.Context, id string, frame Presence) (bool, error) {
	caps := ""
	if frame.Type == "hello" || frame.Type == "capabilities" {
		frame.Capabilities.Agents = capAgents(frame.Capabilities.Agents)
		body, err := json.Marshal(frame.Capabilities)
		if err != nil {
			return false, err
		}
		if len(body) > maxCapability {
			return false, errors.New("能力摘要过长")
		}
		caps = string(body)
	}
	return d.store.TouchDevice(ctx, id,
		trimField(frame.RuntimeID, 128),
		trimField(frame.OS, 64),
		trimField(frame.Arch, 32),
		trimField(frame.Hostname, 128),
		caps,
	)
}

// Attach publishes a live socket after checking the token again. Call it only
// once the connection exists, and pass a closeFn that closes that connection.
// Revoke takes the same lock, so a revoke that finished before Attach returns
// cannot leave the socket registered.
func (d *Devices) Attach(ctx context.Context, token string, closeFn func()) (func(), error) {
	_, unregister, err := d.AttachWithGeneration(ctx, token, closeFn)
	return unregister, err
}

// AttachWithGeneration returns the connection generation captured under the
// same lock used by pairing and snapshot ingestion. An old socket can finish
// decoding a frame after re-pairing, but its generation will then be rejected.
func (d *Devices) AttachWithGeneration(ctx context.Context, token string, closeFn func()) (uint64, func(), error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped {
		return 0, nil, ErrDeviceToken
	}
	device, err := d.Authenticate(ctx, token)
	if err != nil {
		return 0, nil, err
	}
	if d.generation[device.ID] == 0 {
		d.generation[device.ID] = 1
	}
	return d.generation[device.ID], d.live.Register(device.ID, closeFn), nil
}

// CloseAll drops every control socket and refuses later registrations.
// Shutdown calls it before the handlers are waited on and before SQLite closes.
func (d *Devices) CloseAll() {
	d.mu.Lock()
	d.stopped = true
	fns := d.live.drainAll()
	d.mu.Unlock()
	finishClosers(fns)
}

// Register attaches a live socket without checking the token. Tests and Attach
// use it; the HTTP handler must use Attach so revoke cannot miss the socket.
func (d *Devices) Register(id string, closeFn func()) func() {
	return d.live.Register(id, closeFn)
}

// Online reports the registry flag for tests and the device list.
func (d *Devices) Online(id string) bool { return d.live.Online(id) }

func cleanDeviceName(name string) string {
	name = trimDeviceName(name)
	if name == "" {
		return "设备"
	}
	return name
}

// trimDeviceName keeps an empty name empty. Pairing redemption then prefers
// the name stored on the pairing code before applying the default.
func trimDeviceName(name string) string {
	name = strings.TrimSpace(name)
	if utf8.RuneCountInString(name) > 100 {
		return string([]rune(name)[:100])
	}
	return name
}

func trimField(value string, max int) string {
	value = strings.TrimSpace(value)
	if utf8.RuneCountInString(value) <= max {
		return value
	}
	return string([]rune(value)[:max])
}

func capAgents(agents []AgentCapability) []AgentCapability {
	if agents == nil {
		return []AgentCapability{}
	}
	if len(agents) > 8 {
		agents = agents[:8]
	}
	out := make([]AgentCapability, len(agents))
	for i, agent := range agents {
		agent.Name = trimField(agent.Name, 32)
		agent.Path = trimField(agent.Path, 512)
		agent.Version = trimField(agent.Version, 120)
		out[i] = agent
	}
	return out
}
