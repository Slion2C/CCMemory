package runner

import (
	"context"
	"errors"
	"log"
	"time"

	"agentrepo/internal/devices"
)

// ErrUnauthorized means the hub rejected the pairing code or the device token.
// The client stops reconnecting; a revoked device must not keep trying.
var ErrUnauthorized = errors.New("Hub 拒绝了设备凭据")

// Client pairs once and then keeps a control websocket open.
type Client struct {
	// BeforeClose cancels and joins application workers before stop proof or release.
	BeforeClose     func() error
	ShutdownError   error
	Protocol        *ProtocolRunner
	Executor        *Executor
	Source          WorkspaceSource
	RefreshInterval time.Duration
	Transport       Transport
	DataDir         string
	PairToken       string
	DeviceName      string
	AgentBins       []AgentBin
	RedactText      func(string) string
	Heartbeat       time.Duration
	// ScanReport refreshes the Hub's listening candidates after a directory
	// scan. The closure is supplied by the composition root because the
	// candidate builder lives in runnerengine, not in this core package.
	ScanReport func(ctx context.Context, token, deviceID, runtimeID string) error
}

// Run blocks until ctx is cancelled or the hub rejects the device credentials.
func (c *Client) Run(ctx context.Context, onReady func()) error {
	if c.Transport == nil {
		return errors.New("缺少 Hub 传输接口")
	}
	if c.Heartbeat <= 0 {
		c.Heartbeat = 15 * time.Second
	}
	if c.RefreshInterval <= 0 {
		c.RefreshInterval = 5 * time.Second
	}
	var once bool
	ready := func() {
		if once || onReady == nil {
			return
		}
		once = true
		onReady()
	}
	id, runtimeID, err := LoadOrCreate(c.DataDir)
	if err != nil {
		return err
	}
	if c.Protocol != nil {
		if err := c.Protocol.Bind(id.DeviceID, runtimeID); err != nil {
			return err
		}
	}
	if c.Executor != nil {
		c.Executor.Bind(id.DeviceID, runtimeID)
	}
	defer func() {
		var workerErr error
		if c.BeforeClose != nil {
			workerErr = c.BeforeClose()
		}
		if c.Executor != nil {
			c.Executor.CancelStreams()
			workerErr = errors.Join(workerErr, c.Executor.WaitStreams())
		}
		if c.Protocol != nil {
			c.Protocol.ShutdownBlocked = workerErr != nil
			c.ShutdownError = errors.Join(workerErr, c.Protocol.Close())
			if c.ShutdownError != nil {
				log.Print("Runner shutdown requires attention; durable evidence retained")
			}
		} else {
			c.ShutdownError = workerErr
		}
		if c.Executor != nil {
			c.Executor.Close()
		}
	}()
	backoff := 200 * time.Millisecond
	syncer := newWorkspaceSync(c, id.DeviceID)
	for {
		err := c.session(ctx, &id, runtimeID, ready, syncer)
		if ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, ErrUnauthorized) || err == nil {
			return err
		}
		log.Printf("Runner 连接失败：%v；%s 后重试", err, backoff)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		if backoff < time.Second {
			backoff *= 2
		}
	}
}

func (c *Client) session(ctx context.Context, id *Identity, runtimeID string, onReady func(), syncer *workspaceSync) error {
	if err := c.ensureToken(ctx, id, runtimeID); err != nil {
		return err
	}
	err := c.stream(ctx, *id, runtimeID, onReady, syncer)
	if !errors.Is(err, ErrUnauthorized) || c.PairToken == "" {
		return err
	}
	// The saved token was revoked. A new pairing code may replace it while
	// the stable device id stays on disk.
	id.Token = ""
	if err := c.ensureToken(ctx, id, runtimeID); err != nil {
		return err
	}
	return c.stream(ctx, *id, runtimeID, onReady, syncer)
}

func (c *Client) ensureToken(ctx context.Context, id *Identity, runtimeID string) error {
	changed := false
	if c.DeviceName != "" && id.Name != c.DeviceName {
		id.Name = c.DeviceName
		changed = true
	}
	if id.Token == "" {
		if c.PairToken == "" {
			return errors.New("缺少设备凭据")
		}
		token, err := c.pair(ctx, *id, runtimeID)
		if err != nil {
			return err
		}
		id.Token = token
		changed = true
	}
	if changed {
		if err := Save(c.DataDir, *id); err != nil {
			return err
		}
	}
	return nil
}

// agentBins is the catalogue-provided Agent list.
func (c *Client) agentBins() []AgentBin { return c.AgentBins }

func (c *Client) pair(ctx context.Context, id Identity, runtimeID string) (string, error) {
	snap := Probe(c.agentBins())
	return c.Transport.Pair(ctx, devices.PairInput{Token: c.PairToken, DeviceID: id.DeviceID, RuntimeID: runtimeID, Name: id.Name, OS: snap.OS, Arch: snap.Arch, Hostname: snap.Hostname, Capabilities: snap.Capabilities})
}

func (c *Client) stream(ctx context.Context, id Identity, runtimeID string, onReady func(), syncer *workspaceSync) error {
	conn, err := c.Transport.Connect(ctx, id.Token)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	defer conn.Close()
	snap := Probe(c.agentBins())
	hello := devices.Presence{
		Type:         "hello",
		DeviceID:     id.DeviceID,
		RuntimeID:    runtimeID,
		OS:           snap.OS,
		Arch:         snap.Arch,
		Hostname:     snap.Hostname,
		Capabilities: snap.Capabilities,
	}
	if err := conn.Send(ctx, hello); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	ackCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	ack, err := conn.Receive(ackCtx)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	log.Printf("Runner 已连接 Hub（设备：%s，运行实例：%s）", id.DeviceID, runtimeID)
	// hello_ack requests the initial directory; accepting the old ack shape
	// preserves connections to Hubs predating the explicit flag.
	if ack.ScanRequested || ack.Type == "hello_ack" || ack.Type == "hello" {
		if scanner, ok := c.Source.(WorkspaceScanner); ok {
			if err := scanner.Scan(ctx, id.DeviceID); err != nil {
				return err
			}
		}
	}
	if err := syncer.send(ctx, conn, true); err != nil {
		return err
	}

	errCh := make(chan error, 1)
	refreshCh := make(chan struct{}, 1)
	scanCh := make(chan struct{}, 1)
	readCtx, stopRead := context.WithCancel(ctx)
	fencedCh := make(chan devices.Presence, 8)
	readDone := make(chan struct{})
	defer func() {
		stopRead()
		<-readDone
		// EOF may win the main select after a fenced frame was already read.
		// Consume that definitive rejection before the outer loop reconnects.
		for {
			select {
			case frame := <-fencedCh:
				if c.Executor != nil {
					_ = c.Executor.FenceRejected(ctx, frame.SessionKey, frame.RunClaim)
				}
			default:
				return
			}
		}
	}()
	go func() {
		defer close(readDone)
		for {
			frame, err := conn.Receive(readCtx)
			if err != nil {
				errCh <- err
				return
			}
			switch frame.Type {
			case "scan":
				select {
				case scanCh <- struct{}{}:
				default:
				}
			case "fenced":
				select {
				case fencedCh <- frame:
				case <-readCtx.Done():
					return
				}
			case "refresh":
				select {
				case refreshCh <- struct{}{}:
				default:
				}
			case "attachment.put":
				if frame.PromptAttachment != nil {
					result := c.handlePromptAttachment(readCtx, id.Token, *frame.PromptAttachment)
					_ = conn.Send(readCtx, devices.Presence{Type: "attachment.result", PromptAttachment: &result})
				}
			case "directory.list":
				if frame.BrowseDirectory != nil {
					result := c.handleBrowseDirectory(*frame.BrowseDirectory)
					_ = conn.Send(readCtx, devices.Presence{Type: "directory.result", BrowseDirectory: &result})
				}
			case "workspace.init":
				if frame.WorkspaceInit != nil {
					result := c.handleWorkspaceInit(*frame.WorkspaceInit)
					_ = conn.Send(readCtx, devices.Presence{Type: "workspace.init.result", WorkspaceInit: &result})
				}
			case "workspace.delete":
				if frame.WorkspaceDelete != nil {
					result := c.handleWorkspaceDelete(*frame.WorkspaceDelete)
					_ = conn.Send(readCtx, devices.Presence{Type: "workspace.delete.result", WorkspaceDelete: &result})
				}
			}
		}
	}()
	step := func() error {
		if c.Executor == nil {
			return nil
		}
		if c.Protocol == nil {
			return errors.New("Runner 缺少协议执行器")
		}
		err := c.Protocol.Step(ctx, id.Token)
		if err == nil {
			err = c.Executor.Orchestrate(ctx, id.Token, c.Protocol)
		}
		if errors.Is(err, ErrReplacementPending) {
			return nil
		}
		if err == nil || errors.Is(err, ErrUnauthorized) || ctx.Err() != nil {
			return err
		}
		// An HTTP reply can be lost after its durable transition committed.
		// Keep the independent control connection alive and query on the next
		// scan. Receipts prevent re-launch; control EOF/revocation still fences.
		log.Printf("Runner 执行推进暂未确认：%v；下次推进重新查询", err)
		return nil
	}
	if err := step(); err != nil {
		return err
	}
	onReady()
	ticker := time.NewTicker(c.Heartbeat)
	defer ticker.Stop()
	stepTicker := time.NewTicker(c.RefreshInterval)
	defer stepTicker.Stop()
	// Drain cold-start history in bounded turns so control commands and
	// heartbeats can run between sessions. Idle pages do not drive this work.
	workTicker := time.NewTicker(250 * time.Millisecond)
	defer workTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-errCh:
			if ctx.Err() != nil {
				return nil
			}
			return err
		case frame := <-fencedCh:
			if c.Executor != nil {
				if err := c.Executor.FenceRejected(ctx, frame.SessionKey, frame.RunClaim); err != nil {
					return err
				}
			}
		case <-workTicker.C:
			if c.Protocol != nil && c.Protocol.HasObservationBacklog() {
				if err := step(); err != nil {
					return err
				}
			}
		case <-stepTicker.C:
			if err := step(); err != nil {
				return err
			}
		case <-refreshCh:
			if err := step(); err != nil {
				return err
			}
		case <-scanCh:
			if scanner, ok := c.Source.(WorkspaceScanner); ok {
				if err := scanner.Scan(ctx, id.DeviceID); err != nil {
					log.Printf("Runner 目录扫描失败，保留上次发现结果：%v", err)
					continue
				}
			}
			if err := step(); err != nil {
				return err
			}
			if c.ScanReport != nil {
				if err := c.ScanReport(ctx, id.Token, id.DeviceID, runtimeID); err != nil {
					log.Printf("Runner 目录候选上报失败：%v", err)
				}
			}
			if err := syncer.send(ctx, conn, true); err != nil {
				return err
			}
		case <-ticker.C:
			beat := devices.Presence{Type: "heartbeat", RuntimeID: runtimeID}
			if err := conn.Send(ctx, beat); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
		}
	}
}
