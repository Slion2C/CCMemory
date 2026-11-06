package runner

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/platform/datalock"
	"agentrepo/internal/platform/fileidentity"
	"agentrepo/internal/platform/processjob"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

var ErrReplacementPending = errors.New("runtime replacement awaits administrator confirmation")

type ProtocolTransport interface {
	ProtocolAction(context.Context, string, lineage.Request) (lineage.Result, error)
	ProtocolSnapshot(context.Context, string) (lineage.Snapshot, error)
	ProtocolHistory(context.Context, string, string, int64) (lineage.HistoryPage, error)
}

// AcquiredProcess is a process accepted by the configured acquisition policy.
// A temporary worker-readiness policy marks its handle with assumed-native-.
type AcquiredProcess struct {
	Process ManagedProcess
	Handle  string
}
type AcquisitionError struct {
	Failure lineage.StartFailure
	Err     error
}

func (e *AcquisitionError) Error() string { return e.Err.Error() }
func (e *AcquisitionError) Unwrap() error { return e.Err }

var ErrCheckpointUploading = errors.New("检查点上传中")

type ProtocolReceipt struct {
	CaptureProcess      ManagedProcess        `json:"-"`
	WorkspaceCapture    bool                  `json:"-"`
	CheckpointRequestID string                `json:"checkpointRequestId,omitempty"`
	ManualCheckpoint    bool                  `json:"manualCheckpoint,omitempty"`
	PendingCheckpoint   bool                  `json:"pendingCheckpoint,omitempty"`
	Orphaned            bool                  `json:"orphaned,omitempty"`
	Agent               string                `json:"agent,omitempty"`
	CWD                 string                `json:"cwd,omitempty"`
	LineageID           string                `json:"lineageId"`
	Run                 lineage.Run           `json:"run"`
	Copy                lineage.Copy          `json:"copy"`
	Claim               lineage.Claim         `json:"claim"`
	Phase               string                `json:"phase"`
	Evidence            *lineage.Evidence     `json:"evidence,omitempty"`
	Failure             *lineage.StartFailure `json:"failure,omitempty"`
	Checkpoint          *lineage.Checkpoint   `json:"checkpoint,omitempty"`
}

// ProtocolRunner owns runtime registration, physical-copy observation and the
// primitive lease lifecycle. Workflow sequencing belongs to its caller.
type ProtocolRunner struct {
	// ShutdownBlocked prevents runtime release if application workers did not join.
	ShutdownBlocked bool
	// LocalStopped is true only after verified stops and a durable runtime marker.
	LocalStopped bool
	// WaitingReplacement is populated while the same device awaits administrator fencing.
	WaitingReplacement *lineage.RuntimeReplacement
	// ObservationPaused lets application preparation yield update responsibility.
	ObservationPaused map[string]bool
	ObservationBudget time.Duration
	// CheckpointInterval captures a native checkpoint for each lease this
	// Runner holds at most this often. Zero disables periodic capture; explicit
	// Hub requests are still answered.
	CheckpointInterval time.Duration
	// DeferBodies keeps record bodies off the Step path for observed leases.
	// Step then registers or heartbeats the lease with no Lines. Bodies go out
	// only through FlushCanonical, which the live worker calls on its delta
	// schedule under the byte budget. Chain, expectedHead and full-line semantics
	// are unchanged.
	DeferBodies bool
	// Live receives the latest snapshot after each Step. It must return
	// immediately; the live-sync worker runs its uploads on its own goroutine.
	Live               func(token string, snap lineage.Snapshot)
	observeNext        int
	observationBacklog bool
	OnActivated        func(string)
	Prepare            func(context.Context, string, *ProtocolRunner) error
	Selection          map[string]string
	DiscoverNew        func(context.Context, ProtocolReceipt) (sessions.Session, bool, error)

	Dir        string
	Transport  ProtocolTransport
	Source     WorkspaceSource
	Adapters   map[string]sessions.TranscriptAdapter
	Acquire    func(context.Context, sessions.RunView) (AcquiredProcess, error)
	BeforeStop func(context.Context, string, ProtocolReceipt) error
	Active     func(context.Context, string, ProtocolReceipt, ManagedProcess) error
	// Capture freezes native objects locally; Publish performs network IO later.
	// The capture mode is "quiesced" after a managed stop and "live" for a
	// snapshot of a session whose process the Runner does not own.
	StoppedHistory           func(context.Context, ProtocolReceipt) (lineage.Transcript, error)
	CapturedHistory          func(context.Context, ProtocolReceipt) (lineage.Transcript, error)
	Capture                  func(context.Context, ProtocolReceipt, string) (lineage.Checkpoint, error)
	ReleaseCheckpointPin     func(context.Context, ProtocolReceipt) error
	Publish                  func(context.Context, string, ProtocolReceipt) error
	runtime                  lineage.Runtime
	device, runtimeID, token string
	processes                map[string]ManagedProcess
	receipts                 map[string]ProtocolReceipt
	homeLocks                map[string]func()
	transcriptCache          map[string]transcriptCache
	lastCapture              map[string]time.Time
	captureCursor            int
	// Checkpoint capture runs on one background worker, so Step never waits on a
	// network or a full native capture. Each job carries its own runner clone with
	// the token and runtime it was scheduled with, so the worker never reads Step's
	// mutable fields.
	captureJobs  chan captureJob
	captureStart sync.Once
	captureWG    sync.WaitGroup
	captureStop  context.CancelFunc
	captureDone  chan struct{}
}

func protocolID() string { var b [16]byte; _, _ = rand.Read(b[:]); return hex.EncodeToString(b[:]) }

// PhysicalCopyID names a canonical home and OS file instance, not a native UUID alone.
func PhysicalCopyID(device, home, instance, native string) string {
	return digestID(device, home, instance, native)
}

func digestID(parts ...string) string {
	raw, _ := json.Marshal(parts)
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}
func (p *ProtocolRunner) Bind(device, runtime string) error {
	p.device, p.runtimeID = device, runtime
	p.processes = map[string]ManagedProcess{}
	p.receipts = map[string]ProtocolReceipt{}
	p.homeLocks = map[string]func(){}
	p.lastCapture = map[string]time.Time{}
	paths, err := filepath.Glob(filepath.Join(p.Dir, "runner", "protocol-runs", "*.json"))
	if err != nil {
		return err
	}
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var r ProtocolReceipt
		if err = json.Unmarshal(raw, &r); err != nil {
			return err
		}
		if r.Run.ID == "" || r.Run.Runtime.DeviceID != device {
			return fmt.Errorf("invalid protocol receipt")
		}
		p.receipts[r.Run.ID] = r
	}
	return nil
}
func (p *ProtocolRunner) save(r ProtocolReceipt) error {
	path := filepath.Join(p.Dir, "runner", "protocol-runs", digestID(r.Run.ID)+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err = atomicfile.Write(path, raw); err == nil {
		p.receipts[r.Run.ID] = r
	}
	return err
}
func (p *ProtocolRunner) action(ctx context.Context, q lineage.Request) (lineage.Result, error) {
	q.Version = lineage.Version
	if q.RequestID == "" {
		q.RequestID = protocolID()
	}
	if q.Runtime.ID == "" {
		q.Runtime = p.runtime
	}
	return p.Transport.ProtocolAction(ctx, p.token, q)
}
func (p *ProtocolRunner) register(ctx context.Context, snap lineage.Snapshot) error {
	if snap.Runtime.ID == p.runtimeID {
		p.runtime = snap.Runtime
		p.WaitingReplacement = nil
		return nil
	}
	if snap.Runtime.ID != "" {
		var previous lineage.Runtime
		raw, err := os.ReadFile(filepath.Join(p.Dir, "runner", "stopped-runtime.json"))
		if err != nil || json.Unmarshal(raw, &previous) != nil || previous != snap.Runtime {
			pending := &lineage.RuntimeReplacement{OldRuntime: snap.Runtime, NewRuntime: lineage.Runtime{DeviceID: p.device, ID: p.runtimeID, Generation: snap.Runtime.Generation, MachineID: p.device}}
			res, requestErr := p.action(ctx, lineage.Request{Action: "runtime.replacement.request", RequestID: digestID(p.runtimeID, "replacement", fmt.Sprint(snap.Runtime.Generation)), Replacement: pending})
			if requestErr != nil {
				return requestErr
			}
			if res.Replacement == nil {
				return fmt.Errorf("replacement request missing response")
			}
			p.WaitingReplacement = res.Replacement
			return ErrReplacementPending
		}
		// A prior process may have durable stop evidence. Replay it before
		// releasing its runtime; an ambiguous start remains fenced for review.
		for _, r := range p.receipts {
			if r.Run.Runtime == snap.Runtime && (r.Evidence != nil || r.Failure != nil) {
				if err := p.report(ctx, r); err != nil {
					return err
				}
			}
		}
		if _, err := p.action(ctx, lineage.Request{Action: "runtime.release", Runtime: snap.Runtime}); err != nil {
			return fmt.Errorf("previous runtime requires stop evidence or explicit replacement: %w", err)
		}
	}
	rt := lineage.Runtime{DeviceID: p.device, ID: p.runtimeID, Generation: snap.Runtime.Generation, MachineID: p.device}
	res, err := p.action(ctx, lineage.Request{Action: "runtime.register", Runtime: rt})
	if err != nil {
		return err
	}
	p.runtime = *res.Runtime
	return nil
}

func (p *ProtocolRunner) Step(ctx context.Context, token string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.token = token
	snap, err := p.Transport.ProtocolSnapshot(ctx, token)
	if err != nil {
		return err
	}
	if p.runtime.Generation == 0 {
		if err = p.register(ctx, snap); err != nil {
			return err
		}
		snap, err = p.Transport.ProtocolSnapshot(ctx, token)
		if err != nil {
			return err
		}
	}
	if snap.Runtime != p.runtime {
		for id := range p.processes {
			if err := p.stopLocal(ctx, id); err != nil {
				return err
			}
		}
		return lineage.ErrFenced
	}
	if p.Prepare != nil {
		if err = p.Prepare(ctx, token, p); err != nil {
			return err
		}
		snap, err = p.Transport.ProtocolSnapshot(ctx, token)
		if err != nil {
			return err
		}
	}
	states := map[string]lineage.State{}
	copies := map[string]lineage.Copy{}
	for _, s := range snap.States {
		states[s.ID] = s
	}
	for _, c := range snap.Copies {
		copies[c.ID] = c
	}
	for id, r := range p.receipts {
		if r.Phase == "acknowledged" && p.processes[id] == nil {
			continue
		}
		// A receipt can outlive the Hub lineage it belonged to, for example
		// after the Hub database is replaced. Its evidence cannot be replayed,
		// but it must not block work on every other lineage.
		if r.Orphaned {
			if states[r.LineageID].Runs[id].ID == "" && p.processes[id] == nil {
				continue
			}
			r.Orphaned = false
			if err = p.save(r); err != nil {
				return err
			}
		}
		s := states[r.LineageID]
		run := s.Runs[id]
		if process := p.processes[id]; process != nil {
			if exit, ok := process.(interface{ Exited() bool }); ok && exit.Exited() {
				if err = p.stopLocal(ctx, id); err != nil {
					return err
				}
				r = p.receipts[id]
			}
		}
		if r.Copy.ID == "" && p.processes[id] != nil && run.State == "initializing" {
			if err = p.advanceInitial(ctx, r); err != nil {
				return err
			}
			continue
		}
		if run.Evidence != nil {
			if r.PendingCheckpoint {
				if err = p.finishCheckpoint(ctx, r); err != nil {
					log.Printf("Runner 检查点仍待同步：%v", err)
				}
				continue
			}
			if r.Phase != "acknowledged" {
				r.Phase = "acknowledged"
				if err = p.save(r); err != nil {
					return err
				}
			}
			continue
		}
		if p.processes[id] != nil && (s.Lease == nil || s.Lease.Claim != r.Claim || run.State == "stopping" || run.State == "stop_unknown") {
			if run.State == "stopping" && s.Lease != nil && s.Lease.Claim == r.Claim && p.BeforeStop != nil {
				if err = p.BeforeStop(ctx, token, r); err != nil {
					return err
				}
			}
			if err = p.stopLocal(ctx, id); err != nil {
				return err
			}
			r = p.receipts[id]
		}
		if r.Evidence != nil || r.Failure != nil {
			if err = p.report(ctx, r); err != nil {
				return err
			}
		}
	}
	snap, err = p.Transport.ProtocolSnapshot(ctx, token)
	if err != nil {
		return err
	}
	states = map[string]lineage.State{}
	for _, s := range snap.States {
		states[s.ID] = s
	}
	// A prepared Hub start must not wait behind unrelated history reads.
	if p.Prepare != nil {
		for _, s := range snap.States {
			if s.Reservation != nil && s.Reservation.Runtime == p.runtime && s.Reservation.CopyID != "" {
				if _, done := p.receipts[s.Reservation.RunID]; done {
					continue
				}
				for _, c := range snap.Copies {
					if c.ID == s.Reservation.CopyID {
						if err = p.start(ctx, s, c); err != nil {
							return err
						}
						return nil
					}
				}
			}
		}
	}
	items, _, err := p.Source.Snapshot(ctx, p.device)
	if err != nil {
		return err
	}
	observedAt := time.Now()
	start := p.observeNext
	if start >= len(items) {
		start = 0
	}
	p.observationBacklog = false
	for i := start; i < len(items); i++ {
		item := items[i]
		p.observeNext = i + 1
		if item.File == "" || item.RepoKey == "" || p.Adapters[item.Agent] == nil {
			continue
		}
		if p.Selection != nil {
			id, e := CandidateID(p.device, item)
			if e != nil {
				continue
			}
			line, ok := p.Selection[id]
			if !ok {
				continue
			}
			if copies[id].ID == "" {
				legacy := false
				for _, c := range copies {
					if c.DeviceID == p.device && c.NativeKey == item.Key && c.LineageID == line && (c.HomeID == "" || PhysicalCopyID(p.device, c.HomeID, c.FileInstanceID, c.NativeKey) == id) {
						legacy = true
						break
					}
				}
				if !legacy {
					copies[id] = lineage.Copy{ID: id, DeviceID: p.device, NativeKey: item.Key, LineageID: line}
				}
			}
		}
		if err = p.observe(ctx, item, states, copies); err != nil {
			return fmt.Errorf("observe %s: %w", item.Key, err)
		}
		if p.ObservationBudget > 0 && time.Since(observedAt) >= p.ObservationBudget && i+1 < len(items) {
			p.observationBacklog = true
			break
		}
	}
	if !p.observationBacklog {
		p.observeNext = 0
	}
	// Re-read after uploads. Reservation expectations are checked at commit;
	// no stale snapshot can manufacture an acquired lease.
	snap, err = p.Transport.ProtocolSnapshot(ctx, token)
	if err != nil {
		return err
	}
	for _, s := range snap.States {
		if run := s.Runs[s.CurrentRun]; run.State == "pending" && run.Runtime == p.runtime && s.Reservation == nil && s.Lease != nil && s.Lease.Mode == "observed" && s.Lease.Runtime == p.runtime && s.Lease.CopyID == run.CopyID {
			res, err := p.action(ctx, lineage.Request{Action: "start.reserve", LineageID: s.ID, Copy: lineage.Copy{ID: run.CopyID}, RunID: run.ID, ReservationID: "start-" + run.ID, ExpectedHead: s.HistoryHead, Claim: s.Lease.Claim})
			if err != nil {
				return err
			}
			s = *res.State
		}
		if reserve := s.Reservation; reserve != nil && reserve.Runtime == p.runtime {
			for _, c := range snap.Copies {
				if c.ID == reserve.CopyID {
					if err = p.start(ctx, s, c); err != nil {
						return err
					}
					break
				}
			}
		}
	}
	if p.Active != nil {
		for id, process := range p.processes {
			r := p.receipts[id]
			if r.Phase == "running" || r.Phase == "initializing" {
				if err = p.Active(ctx, token, r, process); err != nil {
					return err
				}
			}
		}
	}
	// Capture and checkpoint upload never run on the Step path. They are scheduled
	// with this tick's token and snapshot, and a background worker runs them.
	p.scheduleCapture(token, snap)
	if p.Live != nil {
		// Live must not block: it only records the latest snapshot for a background worker.
		p.Live(token, snap)
	}
	return nil
}

func checkpointID(lineageID, copyID string, claim lineage.Claim, head lineage.Head) string {
	return "checkpoint-" + digestID(lineageID, copyID, claim.LeaseID, head.Hash)
}

// CheckpointID preserves the old deterministic identity for legacy records and
// exact old-request replay. New captures must use NewCheckpointID: one canonical
// head can have distinct native, code, capture-mode or manifest snapshots.
func CheckpointID(lineageID, copyID string, claim lineage.Claim, head lineage.Head) string {
	return checkpointID(lineageID, copyID, claim, head)
}

// NewCheckpointID creates a snapshot identity once, before binding code evidence
// or persisting the capture. Resends keep that captured ID; they never regenerate
// it from a canonical history head or replace it during publication.
func NewCheckpointID() (string, error) { return newCheckpointIDFrom(rand.Reader) }

func newCheckpointIDFrom(entropy io.Reader) (string, error) {
	var nonce [32]byte
	if _, err := io.ReadFull(entropy, nonce[:]); err != nil {
		return "", fmt.Errorf("generate checkpoint identity: %w", err)
	}
	return "checkpoint-" + hex.EncodeToString(nonce[:]), nil
}

// captureJob is one scheduled capture pass. Its runner is a clone made on the Step
// goroutine, so the token and runtime are fixed when the job is created.
type captureJob struct {
	runner *ProtocolRunner
	snap   lineage.Snapshot
}

// scheduleCapture queues one capture pass without blocking. Only the newest pass
// matters, so a queued older pass is replaced. The worker runs it off the Step path.
func (p *ProtocolRunner) scheduleCapture(token string, snap lineage.Snapshot) {
	if p.Capture == nil || p.StoppedHistory == nil || p.CapturedHistory == nil || p.Publish == nil {
		return
	}
	p.captureStart.Do(p.startCaptureWorker)
	job := captureJob{runner: p.captureClone(token), snap: snap}
	p.captureWG.Add(1)
	for {
		select {
		case p.captureJobs <- job:
			return
		default:
			select {
			case old := <-p.captureJobs:
				_ = old
				p.captureWG.Done()
			default:
			}
		}
	}
}

// startCaptureWorker runs queued capture passes one at a time until Close.
func (p *ProtocolRunner) startCaptureWorker() {
	p.captureJobs = make(chan captureJob, 1)
	ctx, cancel := context.WithCancel(context.Background())
	p.captureStop = cancel
	p.captureDone = make(chan struct{})
	go func() {
		defer close(p.captureDone)
		cursor := 0
		for {
			select {
			case <-ctx.Done():
				return
			case job := <-p.captureJobs:
				job.runner.captureCursor = cursor
				job.runner.captureDue(ctx, job.snap)
				cursor = job.runner.captureCursor
				p.captureWG.Done()
			}
		}
	}()
}

// captureClone copies the immutable configuration and the scheduling values of this
// runner. The maps that a capture pass writes are fresh, so the worker never shares
// mutable state with Step. lastCapture is shared only with the worker, which is its
// sole writer. DeferBodies is deliberately not copied: a capture pass must upload
// the frozen tail itself, or a manual save could never reach its exact cut while the
// step path defers record bodies.
func (p *ProtocolRunner) captureClone(token string) *ProtocolRunner {
	return &ProtocolRunner{
		Transport: p.Transport, CheckpointInterval: p.CheckpointInterval, Dir: p.Dir, Adapters: p.Adapters,
		StoppedHistory: p.StoppedHistory, CapturedHistory: p.CapturedHistory, Capture: p.Capture, Publish: p.Publish,
		Selection: maps.Clone(p.Selection), ReleaseCheckpointPin: p.ReleaseCheckpointPin,
		runtime: p.runtime, device: p.device, runtimeID: p.runtimeID, token: token,
		processes: maps.Clone(p.processes), receipts: map[string]ProtocolReceipt{},
		homeLocks: map[string]func(){}, transcriptCache: map[string]transcriptCache{},
		lastCapture: p.lastCapture,
	}
}

// WaitCaptures blocks until every scheduled capture pass has finished. Tests use it
// to observe checkpoint effects. Production never needs to wait.
func (p *ProtocolRunner) WaitCaptures() {
	p.captureWG.Wait()
}

// stopCaptureWorker stops the worker and releases jobs that were never run, so
// WaitCaptures cannot hang after Close.
func (p *ProtocolRunner) stopCaptureWorker() bool {
	if p.captureStop == nil {
		return true
	}
	p.captureStop()
	select {
	case <-p.captureDone:
	case <-time.After(5 * time.Second):
		return false
	}
	for {
		select {
		case <-p.captureJobs:
			p.captureWG.Done()
		default:
			return true
		}
	}
}

// captureDue answers explicit Hub save requests and periodic captures the
// Runner's own leases. Capture failures are logged, never fatal: a session
// being written right now usually makes the next scan succeed.
func (p *ProtocolRunner) captureDue(ctx context.Context, snap lineage.Snapshot) {
	if p.Capture == nil || p.StoppedHistory == nil || p.CapturedHistory == nil || p.Publish == nil {
		return
	}
	copies := map[string]lineage.Copy{}
	for _, c := range snap.Copies {
		copies[c.ID] = c
	}
	now := time.Now()
	start := p.captureCursor
	for i := range snap.States {
		index := (start + i) % len(snap.States)
		p.captureCursor = index
		if ctx.Err() != nil || time.Since(now) >= 8*time.Second {
			return
		}
		s := snap.States[index]
		request := s.CheckpointRequest
		if request != nil && request.DeviceID != "" && request.DeviceID != p.device {
			continue
		}
		if s.Lease == nil || s.Lease.Runtime != p.runtime {
			continue
		}
		if request == nil {
			_, pendingErr := os.Stat(p.pendingCapturePath(s.ID, s.Lease.CopyID))
			if os.IsNotExist(pendingErr) && p.CheckpointInterval <= 0 {
				continue
			}
			if last, ok := p.lastCapture[s.ID]; os.IsNotExist(pendingErr) && ok && now.Sub(last) < p.CheckpointInterval {
				continue
			}
		}
		copy, ok := copies[s.Lease.CopyID]
		if !ok || copy.LineageID != s.ID {
			continue
		}
		if err := p.captureCheckpoint(ctx, s, copy, request); err != nil {
			if errors.Is(err, ErrCheckpointUploading) {
				continue
			}
			log.Printf("Runner 检查点保存未完成（%s）：%v", s.ID, err)
			id := ""
			if request != nil {
				id = request.ID
			}
			detail := "本机保存未完成，等待安全采集边界或连接恢复。"
			if errors.Is(err, lineage.ErrConflict) {
				detail = "检查点保存发生协议冲突，请重试；持续出现时请检查 Runner 日志。"
			}
			// Git may include credential-bearing URLs in its stderr. Only surface
			// the locally defined preflight diagnostics to the browser.
			for _, prefix := range []string{"检查点暂不支持", "等待受管", "等待 Agent", "原生文件编码", "未配置检查点", "原生记录脱敏"} {
				if strings.HasPrefix(err.Error(), prefix) {
					detail = err.Error()
					break
				}
			}
			if len(detail) > 1024 {
				detail = "文件未通过检查点预检。"
			}
			progress := s.CheckpointSync
			if request != nil {
				progress = request
			}
			if progress == nil || progress.Stage != "FAILED" || progress.Detail != detail {
				p.checkpointProgress(ctx, s, copy, id, "FAILED", detail)
			}
			if request == nil {
				// A session written during the whole window must not make every
				// scan re-read and re-hash its files. Manual requests keep
				// retrying so they can answer as soon as a stable cut appears.
				p.lastCapture[s.ID] = now
			}
			continue
		}
		p.lastCapture[s.ID] = now
	}
}

// captureCheckpoint freezes the native package first, uploads the transcript
// encoded in that frozen package, and only then commits checkpoint.put. That
// order makes coversThrough a prefix of Hub history at commit time.
func (p *ProtocolRunner) checkpointProgress(ctx context.Context, s lineage.State, c lineage.Copy, id, stage, detail string) {
	_, _ = p.action(ctx, lineage.Request{Action: "checkpoint.progress", LineageID: s.ID, Copy: c, Claim: s.Lease.Claim, CheckpointRequestID: id, Stage: stage, Detail: detail})
}

func (p *ProtocolRunner) releasePin(ctx context.Context, r ProtocolReceipt) error {
	if p.ReleaseCheckpointPin != nil && r.Checkpoint != nil && r.Checkpoint.Workspace != nil {
		return p.ReleaseCheckpointPin(ctx, r)
	}
	return nil
}

func (p *ProtocolRunner) pendingCapturePath(id, copyID string) string {
	return filepath.Join(p.Dir, "runner", "checkpoint-uploads", digestID(id, copyID)+".json")
}

func (p *ProtocolRunner) captureCheckpoint(ctx context.Context, s lineage.State, c lineage.Copy, request *lineage.CheckpointRequest) error {
	r := ProtocolReceipt{
		LineageID: s.ID,
		Copy:      c,
		Claim:     s.Lease.Claim,
		Run:       lineage.Run{ID: s.Lease.RunID, Runtime: s.Lease.Runtime, CopyID: c.ID},
	}
	r.ManualCheckpoint = request != nil
	r.WorkspaceCapture = true
	r.CaptureProcess = p.processes[r.Run.ID]
	path := p.pendingCapturePath(s.ID, c.ID)
	raw, err := os.ReadFile(path)
	if err == nil {
		var pending ProtocolReceipt
		if err = json.Unmarshal(raw, &pending); err != nil {
			return err
		}
		if pending.Checkpoint == nil || pending.LineageID != s.ID {
			return lineage.ErrConflict
		}
		if pending.Copy.ID != c.ID || pending.Claim.Runtime.DeviceID != r.Claim.Runtime.DeviceID {
			return lineage.ErrFenced
		}
		if cp, ok := s.Checkpoints[pending.Checkpoint.ID]; ok && !cp.Archived && lineage.SameCheckpointContent(cp, *pending.Checkpoint) {
			if err := p.releasePin(ctx, pending); err != nil {
				return err
			}
			return os.Remove(path)
		}
		// A fresh lease for this exact physical copy can finish a frozen upload.
		// Hub checks the current claim and history prefix before pinning it.
		pending.Claim = r.Claim
		pending.Checkpoint.Claim = r.Claim
		r = pending
	} else if !os.IsNotExist(err) {
		return err
	}
	if r.Checkpoint == nil {
		mode := "live"
		previous := s.Runs[s.CurrentRun]
		if r.ManualCheckpoint && r.Run.ID == "" && previous.State == "stopped" && previous.Evidence != nil && previous.CopyID == c.ID && previous.Runtime.DeviceID == p.device {
			mode = "quiesced"
			r.Run = previous
		}
		cp, err := p.Capture(ctx, r, mode)
		if err != nil {
			return err
		}
		if cp.ID == "" {
			cp.ID, err = NewCheckpointID()
			if err != nil {
				return err
			}
		}
		r.Checkpoint = &cp
		if existing, ok := s.Checkpoints[cp.ID]; ok && lineage.SameCheckpointContent(existing, cp) && lineage.RecoveryAuthorized(existing) && request == nil {
			return p.releasePin(ctx, r)
		}
		if request != nil {
			r.CheckpointRequestID = request.ID
		}
		if cp.Workspace != nil {
			if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				return err
			}
			raw, err = json.Marshal(r)
			if err != nil {
				return err
			}
			if err = atomicfile.Write(path, raw); err != nil {
				return err
			}
			p.checkpointProgress(ctx, s, c, r.CheckpointRequestID, "LOCAL_CAPTURED", "本机已采集，等待上传")
		}
	}
	cp := r.Checkpoint
	scan, err := p.CapturedHistory(ctx, r)
	if err != nil {
		return err
	}
	state, copy := s, c
	if state.HistoryHead.Records <= cp.CoversThrough.Records {
		if err = p.upload(ctx, &state, &copy, scan); err != nil {
			return err
		}
	}
	if state.HistoryHead.Records < cp.CoversThrough.Records {
		return lineage.ErrCheckpointLag
	}
	if cp.Workspace != nil && (s.CheckpointSync == nil || s.CheckpointSync.Stage != "UPLOADING") {
		p.checkpointProgress(ctx, s, c, r.CheckpointRequestID, "UPLOADING", "正在校验 Git 引用及会话对象")
	}
	if err = p.Publish(ctx, p.token, r); err != nil {
		return err
	}
	q := lineage.Request{Action: "checkpoint.put", LineageID: s.ID, Copy: c, Claim: r.Claim, Checkpoint: cp, RequestID: digestID(s.ID, "checkpoint", cp.ID, r.Claim.LeaseID)}
	if r.CheckpointRequestID != "" {
		q.CheckpointRequestID = r.CheckpointRequestID
		q.RequestID = digestID(s.ID, "checkpoint", cp.ID, r.Claim.LeaseID, r.CheckpointRequestID)
	}
	result, err := p.action(ctx, q)
	if err != nil {
		return err
	}
	_, err = p.confirmCheckpoint(ctx, s.ID, *cp, result, false)
	if err == nil && cp.Workspace != nil {
		if err = p.releasePin(ctx, r); err != nil {
			return err
		}
		if removeErr := os.Remove(path); removeErr != nil && !os.IsNotExist(removeErr) {
			return removeErr
		}
	}
	return err
}

// confirmCheckpoint accepts only the Hub's exact stored snapshot, never an ID
// or a bare success status. A legacy transport without State must prove it by a
// snapshot read. A mismatched State is not repaired by a later, unrelated read.
func (p *ProtocolRunner) confirmCheckpoint(ctx context.Context, lineageID string, candidate lineage.Checkpoint, result lineage.Result, allowArchived bool) (lineage.Checkpoint, error) {
	state := result.State
	if state == nil {
		snapshot, err := p.Transport.ProtocolSnapshot(ctx, p.token)
		if err != nil {
			return lineage.Checkpoint{}, err
		}
		for _, current := range snapshot.States {
			if current.ID == lineageID {
				copy := current
				state = &copy
				break
			}
		}
	}
	if state == nil || state.ID != lineageID {
		return lineage.Checkpoint{}, lineage.ErrCheckpointReceipt
	}
	stored, ok := state.Checkpoints[candidate.ID]
	if !ok || !lineage.SameCheckpointContent(candidate, stored) || (!allowArchived && stored.Archived) {
		return lineage.Checkpoint{}, lineage.ErrCheckpointReceipt
	}
	return stored, nil
}

// storeStoppedCheckpoint never republishes a snapshot already confirmed in the
// current Hub state. This also prevents a new fail-soft code-upload result from
// changing a candidate whose put may previously have committed with a lost ACK.
func (p *ProtocolRunner) storeStoppedCheckpoint(ctx context.Context, r *ProtocolReceipt, state lineage.State, request lineage.Request, confirmExisting bool) (lineage.Checkpoint, error) {
	if r.Checkpoint == nil {
		return lineage.Checkpoint{}, lineage.ErrCheckpointReceipt
	}
	r.Checkpoint.Claim = r.Claim
	if _, exists := state.Checkpoints[r.Checkpoint.ID]; exists {
		stored, err := p.confirmCheckpoint(ctx, r.LineageID, *r.Checkpoint, lineage.Result{State: &state}, true)
		if err != nil || !confirmExisting {
			return stored, err
		}
		// A final checkpoint may have committed before the stop evidence. A
		// separate, fixed confirmation put lets the Hub safely fill that link;
		// replaying the first cached receipt alone would never run the reducer.
	} else {
		if err := p.Publish(ctx, p.token, *r); err != nil {
			return lineage.Checkpoint{}, err
		}
		// Publish may drop failed code evidence. Save that effective candidate
		// before the put can leave, so restarts replay the same snapshot.
		r.Checkpoint.Claim = r.Claim
		if err := p.save(*r); err != nil {
			return lineage.Checkpoint{}, err
		}
	}
	request.Action, request.Checkpoint = "checkpoint.put", r.Checkpoint
	result, err := p.action(ctx, request)
	if err != nil {
		return lineage.Checkpoint{}, err
	}
	return p.confirmCheckpoint(ctx, r.LineageID, *r.Checkpoint, result, true)
}

func (p *ProtocolRunner) observe(ctx context.Context, item sessions.Session, states map[string]lineage.State, copies map[string]lineage.Copy) error {
	home, err := filepath.EvalSymlinks(item.Home)
	if err != nil {
		return err
	}
	home, err = filepath.Abs(home)
	if err != nil {
		return err
	}
	if p.homeLocks[home] == nil {
		lock, err := datalock.Acquire(filepath.Join(home, ".agentrepo-runner"))
		if err != nil {
			return err
		}
		p.homeLocks[home] = func() { _ = lock.Unlock(); _ = lock.Close() }
	}
	instance, err := fileidentity.ID(item.File)
	if err != nil {
		return err
	}
	var copy lineage.Copy
	for _, c := range copies {
		if c.DeviceID == p.device && c.NativeKey == item.Key && c.LineageID != "" && ((c.HomeID == home && c.FileInstanceID == instance) || (c.HomeID == "" && c.FileInstanceID == "")) {
			copy = c
			if c.HomeID != "" {
				break
			}
		}
	}
	if copy.ID == "" {
		copy = lineage.Copy{ID: PhysicalCopyID(p.device, home, instance, item.Key), DeviceID: p.device, NativeKey: item.Key, LineageID: "platform-" + item.Agent + "-" + item.ID}
	}
	s, exists := states[copy.LineageID]
	if !exists {
		res, err := p.action(ctx, lineage.Request{Action: "lineage.create", LineageID: copy.LineageID, RepoKey: item.RepoKey})
		if err != nil {
			return err
		}
		s = *res.State
	}
	if copy.HomeID == "" || copies[copy.ID].ID == "" {
		copy.HomeID, copy.FileInstanceID = home, instance
		if _, err = p.action(ctx, lineage.Request{Action: "copy.register", LineageID: s.ID, Copy: copy}); err != nil {
			return err
		}
		copies[copy.ID] = copy
	}
	scan, err := p.readObserved(ctx, item, copy.ID)
	if err != nil {
		return err
	}
	if err = p.upload(ctx, &s, &copy, scan); err != nil {
		return err
	}
	states[s.ID] = s
	copies[copy.ID] = copy
	return nil
}

func (p *ProtocolRunner) upload(ctx context.Context, s *lineage.State, c *lineage.Copy, scan lineage.Transcript) error {
	return p.uploadWith(ctx, s, c, scan, p.DeferBodies)
}

// uploadWith is upload with an explicit deferral decision. The step path passes
// p.DeferBodies so record bodies wait for the live worker's FlushCanonical. The
// stop path passes false: the Hub releases the lease in the same transaction that
// accepts the final evidence, so the exact local tail must reach the Hub first.
// A failed flush returns an error and leaves the durable evidence and the lease
// in place, so a later step can retry before the stop is acknowledged.
func (p *ProtocolRunner) uploadWith(ctx context.Context, s *lineage.State, c *lineage.Copy, scan lineage.Transcript, deferBodies bool) error {
	if s.DiscardedBranch() {
		return nil
	}
	if bound := s.DeviceCopies[p.device]; bound != "" && bound != c.ID {
		return nil
	}
	if p.ObservationPaused[s.ID] && (s.Lease == nil || s.Lease.Mode == "observed") {
		return nil
	}
	// An explicit Hub start on another runtime transfers update responsibility.
	// Leave any local tail untouched until the chosen runtime takes over.
	if next := s.Runs[s.CurrentRun]; next.Origin == "hub" && next.Runtime != p.runtime && (next.State == "pending" || next.State == "starting" || next.State == "initializing") {
		return nil
	}
	local := scan.Heads[len(scan.Heads)-1]
	// Find a common record boundary, never compare native offsets to hashes.
	base := lineage.EmptyHead()
	if s.HistoryHead.Records < int64(len(scan.Heads)) && scan.Heads[s.HistoryHead.Records] == s.HistoryHead {
		base = s.HistoryHead
	} else {
		for base.Records < s.HistoryHead.Records && base.Records < local.Records {
			page, err := p.Transport.ProtocolHistory(ctx, p.token, s.ID, base.Records)
			if err != nil {
				return err
			}
			if page.From != base || len(page.Lines) == 0 {
				return lineage.ErrConflict
			}
			diverged := false
			for _, line := range page.Lines {
				next, err := lineage.Advance(base, []string{line})
				if err != nil {
					return err
				}
				if next.Records >= int64(len(scan.Heads)) || scan.Heads[next.Records] != next {
					diverged = true
					break
				}
				base = next
			}
			if diverged {
				break
			}
		}
	}
	if run := s.Runs[s.CurrentRun]; run.State == "pending" && run.Runtime == p.runtime && run.CopyID == c.ID && base != s.HistoryHead {
		return lineage.ErrCheckpointLag
	}
	if local == base && s.Lease == nil {
		selected := p.Selection != nil && (p.Selection[c.ID] == s.ID || p.Selection[PhysicalCopyID(p.device, c.HomeID, c.FileInstanceID, c.NativeKey)] == s.ID)
		if selected && local == s.HistoryHead {
			res, err := p.action(ctx, lineage.Request{Action: "observer.register", LineageID: s.ID, Copy: *c, Base: base, LocalHead: local, WantLease: true})
			if err != nil {
				return err
			}
			*s = *res.State
			return nil
		}
		// A Hub start intent chooses its Copy only after checking local files.
		// When this copy is already at the Hub head, explicitly acquire an
		// observed lease before reserving its same-copy managed upgrade.
		for _, run := range s.Runs {
			pendingLocal := run.State == "pending" && run.ID == s.CurrentRun && run.Runtime == p.runtime && local == s.HistoryHead
			sameCopy := run.CopyID == c.ID || (run.CopyID == "" && run.Origin == "hub" && pendingLocal)
			if sameCopy && run.Runtime.DeviceID == p.device && (run.State == "not_started" || run.State == "failed" || pendingLocal) {
				res, err := p.action(ctx, lineage.Request{Action: "observer.register", LineageID: s.ID, Copy: *c, Base: base, LocalHead: local, WantLease: true})
				if err != nil {
					return err
				}
				*s = *res.State
				break
			}
		}
		return nil
	}
	if base != s.HistoryHead || (s.Lease != nil && (s.Lease.Runtime != p.runtime || s.Lease.CopyID != c.ID)) {
		if local == base {
			return nil
		}
		// A live lease on this physical copy cannot be forked underneath its
		// process. Stop/reconcile first; external writers stay untouched.
		res, err := p.action(ctx, lineage.Request{Action: "branch.capture", LineageID: s.ID, Copy: *c, Base: base, ForkID: "branch-" + protocolID(), ForkCopyID: protocolID()})
		if err != nil {
			return err
		}
		*s, *c = *res.State, *res.Copy
	}
	// With DeferBodies, record bodies never travel on this path. The lease is
	// kept current with metadata only, and the tail waits for FlushCanonical.
	// Managed leases defer too. Their tail goes out through the same budgeted
	// FlushCanonical schedule, which binds to the lease and runtime, so a managed
	// run never sends tool bodies on the Step path.
	if deferBodies {
		return p.deferredMetadata(ctx, s, c)
	}
	for s.HistoryHead.Records < local.Records || (s.Lease != nil && s.Lease.Runtime == p.runtime && s.Lease.CopyID == c.ID) {
		start := s.HistoryHead.Records
		end := start
		size := 0
		for end < local.Records && end-start < 256 && size+len(scan.Lines[end]) <= 512*1024 {
			size += len(scan.Lines[end])
			end++
		}
		if end == start && start < local.Records {
			return fmt.Errorf("protocol record exceeds batch limit")
		}
		if s.Lease == nil {
			res, err := p.action(ctx, lineage.Request{Action: "observer.register", LineageID: s.ID, Copy: *c, Base: s.HistoryHead, LocalHead: scan.Heads[end], Lines: scan.Lines[start:end], WantLease: end > start})
			if err != nil {
				return err
			}
			*s = *res.State
			if res.Authority != "claim" {
				return nil
			}
		}
		if s.Lease.Runtime != p.runtime || s.Lease.CopyID != c.ID {
			return lineage.ErrFenced
		}
		q := lineage.Request{Action: "observer.heartbeat", LineageID: s.ID, Copy: *c, Claim: s.Lease.Claim}
		if end > start {
			q.Action = "history.batch"
			q.ExpectedHead = s.HistoryHead
			q.ResultingHead = scan.Heads[end]
			q.Lines = scan.Lines[start:end]
			q.BatchID = digestID(q.Claim.LeaseID, q.ExpectedHead.Hash, q.ResultingHead.Hash)
		}
		res, err := p.action(ctx, q)
		if err != nil {
			return err
		}
		*s = *res.State
		if s.HistoryHead == local {
			return nil
		}
	}
	return nil
}

func (p *ProtocolRunner) start(ctx context.Context, s lineage.State, c lineage.Copy) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r := s.Runs[s.Reservation.RunID]
	if _, exists := p.receipts[r.ID]; exists {
		return nil
	} // consumed before launch, including crashes
	receipt := ProtocolReceipt{LineageID: s.ID, Run: r, Copy: c, Phase: "starting"}
	if err := p.save(receipt); err != nil {
		return err
	}
	var acquired AcquiredProcess
	var err error
	if p.Acquire == nil {
		err = &AcquisitionError{Failure: lineage.StartFailure{Reason: "version_incompatible", ProcessState: "not_created", SessionAcquired: "never"}, Err: fmt.Errorf("native session acquisition adapter unavailable")}
	} else {
		acquired, err = p.Acquire(ctx, sessions.RunView{ID: r.ID, DeviceID: p.device, RuntimeID: p.runtime.ID, NativeKey: c.NativeKey, CopyID: c.ID, Home: c.HomeID, State: r.State})
	}
	if err != nil {
		failure := lineage.StartFailure{Reason: "unknown", ProcessState: "created_alive_or_unknown", SessionAcquired: "unknown"}
		var known *AcquisitionError
		if errors.As(err, &known) {
			failure = known.Failure
		}
		receipt.Failure = &failure
		receipt.Phase = "failed"
		if saveErr := p.save(receipt); saveErr != nil {
			return saveErr
		}
		log.Printf("Runner 启动未获原生会话确认：%v", err)
		return p.report(ctx, receipt)
	}
	if acquired.Process == nil || acquired.Handle == "" {
		if acquired.Process != nil {
			_ = stopManaged(ctx, acquired.Process)
			_ = acquired.Process.Close()
		}
		return fmt.Errorf("invalid acquisition proof")
	}
	p.processes[r.ID] = acquired.Process
	q := lineage.Request{Action: "lease.activate", LineageID: s.ID, Copy: c, RunID: r.ID, ReservationID: s.Reservation.ID, SessionAcquired: "yes", ProcessHandle: acquired.Handle}
	if s.Reservation.Observed != nil {
		q.Action = "lease.upgrade"
		q.Claim = *s.Reservation.Observed
	}
	res, err := p.action(ctx, q)
	if err != nil {
		// An ACK can be lost after activation. Stop first, then use the next
		// snapshot to reconcile the epoch; never leave an unconfirmed process.
		stopCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if stopErr := p.stopLocal(stopCtx, r.ID); stopErr != nil {
			return errors.Join(err, stopErr)
		}
		return err
	}
	receipt.Run = res.State.Runs[r.ID]
	receipt.Claim = res.State.Lease.Claim
	receipt.Phase = "running"
	if err = p.save(receipt); err != nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = p.stopLocal(stopCtx, r.ID)
		return err
	}
	if p.Active != nil {
		return p.Active(ctx, p.token, receipt, acquired.Process)
	}
	return nil
}

func (p *ProtocolRunner) stopLocal(ctx context.Context, id string) error {
	process := p.processes[id]
	if process == nil {
		return nil
	}
	exitError := ""
	if exited, ok := process.(interface{ ExitError() string }); ok {
		exitError = exited.ExitError()
	}
	if err := stopManaged(ctx, process); err != nil {
		return err
	}
	r := p.receipts[id]
	zero := uint32(0)
	r.Evidence = &lineage.Evidence{ID: "stop-" + id, RunID: id, EpochAtStop: r.Run.Epoch, Supervisor: processjob.Supervisor(), InputClosed: true, ActiveProcesses: &zero, FinalHistory: lineage.EmptyHead()}
	r.Evidence.ExitError = exitError
	r.Phase = "stopped"
	// Persist the process fact before attempting any export or network call.
	if err := p.save(r); err != nil {
		return err
	}
	_ = process.Close()
	delete(p.processes, id)
	if p.Capture != nil && r.Copy.ID != "" {
		cp, err := p.Capture(ctx, r, "quiesced")
		if err != nil {
			log.Printf("Runner 进程已停止，检查点捕获未完成：%v", err)
			return nil
		}
		if cp.ID == "" {
			cp.ID, err = NewCheckpointID()
			if err != nil {
				log.Printf("Runner 进程已停止，检查点身份生成失败：%v", err)
				return nil
			}
		}
		r.Checkpoint = &cp
		r.Evidence.FinalHistory = cp.CoversThrough
		if err = p.save(r); err != nil {
			return err
		}
	}
	return nil
}
func (p *ProtocolRunner) report(ctx context.Context, r ProtocolReceipt) error {
	q := lineage.Request{Runtime: r.Run.Runtime, LineageID: r.LineageID, Copy: r.Copy, RunID: r.Run.ID, Claim: r.Claim}
	if r.Evidence != nil {
		snap, err := p.Transport.ProtocolSnapshot(ctx, p.token)
		if err != nil {
			return err
		}
		var state lineage.State
		for _, s := range snap.States {
			if s.ID == r.LineageID {
				state = s
				break
			}
		}
		run := state.Runs[r.Run.ID]
		if run.Evidence != nil {
			r.Phase = "acknowledged"
			return p.save(r)
		}
		if run.ID == "" {
			r.Orphaned = true
			if err = p.save(r); err != nil {
				return err
			}
			log.Printf("Runner 本地回执对应的 Hub 会话不存在或不可见，已保留本地证据并停止上报：%s", r.LineageID)
			return nil
		}
		// Reconcile a lost activation response without weakening epoch checks.
		r.Run = run
		r.Evidence.EpochAtStop = run.Epoch
		if run.Epoch == 0 {
			r.Evidence.FinalHistory = state.HistoryHead
		}
		if state.Lease != nil && state.Lease.RunID == run.ID {
			r.Claim = state.Lease.Claim
			q.Claim = r.Claim
			r.Evidence.FinalHistory = state.HistoryHead
		}
		if r.Copy.ID != "" && state.Lease != nil && state.Lease.RunID == run.ID && p.StoppedHistory != nil {
			scan, err := p.StoppedHistory(ctx, r)
			if err != nil {
				return err
			}
			if len(scan.Heads) == 0 || !scan.Complete {
				return lineage.ErrCheckpointLag
			}
			copy := r.Copy
			// The stop is reported in the same transaction that releases the lease.
			// A deferred tail must be flushed here, or the evidence would name the old
			// Hub head as the final local head and those records would never enter
			// canonical history. A refusal keeps both the evidence and the lease.
			if err = p.uploadWith(ctx, &state, &copy, scan, false); err != nil {
				return err
			}
			local := scan.Heads[len(scan.Heads)-1]
			if state.HistoryHead != local {
				return lineage.ErrCheckpointLag
			}
			r.Evidence.FinalHistory = state.HistoryHead
		}
		if r.Checkpoint != nil && p.Publish != nil && snap.Runtime == run.Runtime && r.Claim.Epoch > 0 {
			if state.Lease != nil && state.Lease.RunID == run.ID && p.CapturedHistory != nil {
				scan, err := p.CapturedHistory(ctx, r)
				if err != nil {
					return err
				}
				if state.HistoryHead.Records >= int64(len(scan.Heads)) || scan.Heads[state.HistoryHead.Records] != state.HistoryHead {
					return lineage.ErrCheckpointLag
				}
				copy := r.Copy
				if err = p.uploadWith(ctx, &state, &copy, scan, false); err != nil {
					return err
				}
				// The frozen cut is the final head this evidence may name. An upload
				// skipped for another reason (for example a paused observation) leaves
				// the Hub behind, and the evidence must not claim it reached the cut.
				cut := scan.Heads[len(scan.Heads)-1]
				if state.HistoryHead != cut {
					return lineage.ErrCheckpointLag
				}
				r.Evidence.FinalHistory = state.HistoryHead
			}
			stored, checkpointErr := p.storeStoppedCheckpoint(ctx, &r, state, q, false)
			if checkpointErr != nil {
				// Package conflicts must not fabricate a final package or prevent a
				// normal stop from recording exact process/history evidence.
				r.PendingCheckpoint = true
				r.Evidence.CheckpointID = ""
				log.Printf("Runner 进程已停止，检查点仍待同步或确认：%v", checkpointErr)
			} else {
				r.PendingCheckpoint = false
				r.Checkpoint = &stored
				r.Evidence.CheckpointID = stored.ID
				if err := p.releasePin(ctx, r); err != nil {
					return err
				}
			}
		}
		if err = p.save(r); err != nil {
			return err
		}
		q.Action = "stop.evidence"
		if r.Copy.ID == "" {
			q.Action = "init.stop"
		}
		if snap.Runtime != run.Runtime {
			q.Action = "archive.stale"
		}
		q.Evidence = r.Evidence
	} else if r.Failure != nil {
		q.Action = "start_failed"
		q.Failure = r.Failure
	} else {
		return nil
	}
	q.RequestID = digestID(r.Run.ID, q.Action)
	_, err := p.action(ctx, q)
	if err == nil {
		r.Phase = "acknowledged"
		if r.PendingCheckpoint {
			r.Phase = "stopped_pending_checkpoint"
		}
		err = p.save(r)
	}
	return err
}

// Close uses a fresh context: cancellation of the control connection must not
// cancel local stop verification or durable receipt creation.
func (p *ProtocolRunner) Close() error {
	// Stop background capture first, so no pass runs after the runtime is released.
	captureJoined := p.stopCaptureWorker()
	if !captureJoined {
		p.ShutdownBlocked = true
	}
	defer func() {
		for _, release := range p.homeLocks {
			release()
		}
		p.homeLocks = map[string]func(){}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var failures []error
	if !captureJoined {
		failures = append(failures, errors.New("capture worker did not join before shutdown"))
	}
	for id := range p.processes {
		if err := p.stopLocal(ctx, id); err != nil {
			failures = append(failures, err)
		}
	}
	clean := len(p.processes) == 0 && !p.ShutdownBlocked
	p.LocalStopped = false
	for _, r := range p.receipts {
		if r.Run.Runtime != p.runtime || r.Evidence != nil {
			continue
		}
		if r.Failure == nil || (r.Failure.ProcessState != "not_created" && r.Failure.ProcessState != "created_exited_tree_zero") {
			clean = false
		}
	}
	if clean && p.runtime.Generation > 0 {
		raw, _ := json.Marshal(p.runtime)
		path := filepath.Join(p.Dir, "runner", "stopped-runtime.json")
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			failures = append(failures, err)
		} else if err = atomicfile.Write(path, raw); err != nil {
			failures = append(failures, err)
		} else {
			p.LocalStopped = true
		}
	} else if clean {
		p.LocalStopped = true
	}

	for _, r := range p.receipts {
		if r.Evidence != nil && r.Phase != "acknowledged" {
			if err := p.report(ctx, r); err != nil {
				failures = append(failures, err)
			}
		}
	}
	if p.LocalStopped && p.runtime.Generation > 0 {
		_, err := p.action(ctx, lineage.Request{Action: "runtime.release"})
		if err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (p *ProtocolRunner) finishCheckpoint(ctx context.Context, r ProtocolReceipt) error {
	if r.Checkpoint == nil || p.Publish == nil {
		return nil
	}
	snapshot, err := p.Transport.ProtocolSnapshot(ctx, p.token)
	if err != nil {
		return err
	}
	var state lineage.State
	for _, current := range snapshot.States {
		if current.ID == r.LineageID {
			state = current
			break
		}
	}
	if state.ID == "" {
		return lineage.ErrCheckpointReceipt
	}
	stored, err := p.storeStoppedCheckpoint(ctx, &r, state, lineage.Request{LineageID: r.LineageID, Copy: r.Copy, Claim: r.Claim, RunID: r.Run.ID, Runtime: r.Run.Runtime, RequestID: digestID(r.Run.ID, "final-checkpoint-confirm", r.Checkpoint.ID)}, true)
	if err != nil {
		return err
	}
	r.Checkpoint = &stored
	if err := p.releasePin(ctx, r); err != nil {
		return err
	}
	r.PendingCheckpoint = false
	r.Phase = "acknowledged"
	return p.save(r)
}

func (p *ProtocolRunner) HasObservationBacklog() bool { return p.observationBacklog }
