package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"agentrepo/internal/agents"
	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/runner"
	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/sessions/redact"
	"agentrepo/internal/storage/sessionfs"
	"agentrepo/internal/transport/hubclient"
)

// liveSync runs low-bandwidth uploads for leases this Runner holds: a redacted
// history projection and byte-range event deltas on top of a full baseline. It
// runs on its own goroutine. Step only hands over the latest snapshot, so
// startup, input and shutdown never wait for these uploads.
type liveSync struct {
	dir       string
	hubURL    string
	adapters  map[string]sessions.TranscriptAdapter
	source    runner.WorkspaceSource
	transport *hubclient.ControlClient
	protocol  *runner.ProtocolRunner
	objectDir string
	debounce  livesync.Debounce
	budget    livesync.ByteBudget
	interval  time.Duration

	mu       sync.Mutex
	token    string
	snap     lineage.Snapshot
	hasSnap  bool
	changed  map[string]time.Time
	sizes    map[string]int64
	lastSent map[string]time.Time
	done     chan struct{}
}

// newLiveSync wires the worker to the protocol runner's capture and publish hooks.
// The runner must already have Capture and Publish set.
func newLiveSync(cfg Config, p *runner.ProtocolRunner, source runner.WorkspaceSource, transport *hubclient.ControlClient, adapters map[string]sessions.TranscriptAdapter) *liveSync {
	return &liveSync{
		dir:       filepath.Join(cfg.DataDir, "runner", "live"),
		hubURL:    cfg.HubURL,
		adapters:  adapters,
		source:    source,
		transport: transport,
		protocol:  p,
		objectDir: filepath.Join(cfg.DataDir, "runner", "checkpoint-objects"),
		debounce:  livesync.NewDebounce(cfg.DeltaInterval),
		budget:    livesync.ByteBudget{Max: cfg.DeltaBytesPerHour, Window: time.Hour},
		interval:  cfg.DeltaInterval,
		changed:   map[string]time.Time{},
		sizes:     map[string]int64{},
		lastSent:  map[string]time.Time{},
		done:      make(chan struct{}),
	}
}

// Offer records the latest snapshot. It never blocks.
func (l *liveSync) Offer(token string, snap lineage.Snapshot) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.token, l.snap, l.hasSnap = token, snap, true
}

// Done closes when Run returns.
func (l *liveSync) Done() <-chan struct{} { return l.done }

// Run ticks until ctx ends. A failed item is logged and retried on a later tick.
func (l *liveSync) Run(ctx context.Context) {
	defer close(l.done)
	if l.interval <= 0 {
		return
	}
	ticker := time.NewTicker(l.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			l.tick(ctx)
		}
	}
}

func (l *liveSync) tick(ctx context.Context) {
	l.mu.Lock()
	token, snap, ok := l.token, l.snap, l.hasSnap
	l.mu.Unlock()
	if !ok || ctx.Err() != nil {
		return
	}
	now := time.Now()
	for _, s := range snap.States {
		if ctx.Err() != nil {
			return
		}
		if s.Lease == nil || s.Lease.Runtime != snap.Runtime {
			continue
		}
		if err := l.syncLease(ctx, now, token, snap, s); err != nil {
			log.Printf("实时上传暂停（%s）：%v", s.ID, err)
		}
	}
}

// findSource returns the native file that backs a copy on this Runner.
func (l *liveSync) findSource(ctx context.Context, device string, c lineage.Copy) (sessions.Session, error) {
	items, _, err := l.source.Snapshot(ctx, device)
	if err != nil {
		return sessions.Session{}, err
	}
	for _, item := range items {
		home, _ := filepath.EvalSymlinks(item.Home)
		if item.Key == c.NativeKey && home == c.HomeID {
			return item, nil
		}
	}
	return sessions.Session{}, errors.New("原生会话文件不可用")
}

func fenceOf(s lineage.State) livesync.Fence {
	return livesync.Fence{
		LeaseID:           s.Lease.Claim.LeaseID,
		ClaimEpoch:        s.Lease.Claim.Epoch,
		RuntimeGeneration: s.Lease.Runtime.Generation,
		HeadRecords:       s.HistoryHead.Records,
		HeadHash:          s.HistoryHead.Hash,
	}
}

// fenceCheck re-reads the Hub before each upload. Work planned under an older
// lease, epoch or runtime generation is refused.
func (l *liveSync) fenceCheck(token, lineageID string, planned livesync.Fence) func(context.Context) error {
	return func(ctx context.Context) error {
		snap, err := l.transport.ProtocolSnapshot(ctx, token)
		if err != nil {
			return err
		}
		for _, s := range snap.States {
			if s.ID == lineageID {
				if s.Lease == nil {
					return livesync.ErrFenceChanged
				}
				return livesync.CheckFence(planned, fenceOf(s))
			}
		}
		return livesync.ErrFenceChanged
	}
}

func (l *liveSync) store(token string, c lineage.Copy, device string, project string, lineageID string) livesync.ObjectStore {
	return &liveBlobStore{client: &hubclient.BlobClient{HubURL: l.hubURL, Token: token, LineageID: lineageID, CopyID: c.ID, Project: project}, sessionKey: "device:" + device + ":" + c.NativeKey}
}

type liveBlobStore struct {
	client     *hubclient.BlobClient
	sessionKey string
}

func (b *liveBlobStore) PutFile(ctx context.Context, kind, path string) (string, error) {
	return b.client.Upload(ctx, path, hubclient.BlobMeta{Project: b.client.Project, SessionKey: b.sessionKey, Kind: kind})
}

func (l *liveSync) syncLease(ctx context.Context, now time.Time, token string, snap lineage.Snapshot, s lineage.State) error {
	var copy lineage.Copy
	for _, c := range snap.Copies {
		if c.ID == s.Lease.CopyID {
			copy = c
		}
	}
	if copy.ID == "" {
		return nil
	}
	item, err := l.findSource(ctx, s.Lease.Runtime.DeviceID, copy)
	if err != nil {
		return err
	}
	info, err := os.Stat(item.File)
	if err != nil {
		return err
	}
	if l.sizes[s.ID] != info.Size() || l.changed[s.ID].IsZero() {
		l.sizes[s.ID] = info.Size()
		l.changed[s.ID] = now
	}
	if !l.debounce.Due(now, l.changed[s.ID], l.lastSent[s.ID]) {
		return nil
	}
	planned := fenceOf(s)
	check := l.fenceCheck(token, s.ID, planned)
	device := s.Lease.Runtime.DeviceID
	store := l.store(token, copy, device, item.RepoKey, s.ID)
	if err := l.sendProjection(ctx, store, check, s.ID, item, info.Size()); err != nil {
		return err
	}
	if err := l.sendDelta(ctx, now, token, store, check, s, copy, item); err != nil {
		return err
	}
	l.lastSent[s.ID] = now
	return nil
}

// sendProjection plans, persists and sends one envelope. A pending envelope from
// an earlier attempt is replayed byte for byte.
func (l *liveSync) sendProjection(ctx context.Context, store livesync.ObjectStore, check func(context.Context) error, sourceKey string, item sessions.Session, size int64) error {
	ps := livesync.ProjectionStore{Dir: l.dir}
	batch, path, ok, err := ps.LoadPending(sourceKey)
	if err != nil {
		return err
	}
	state, err := ps.LoadState(sourceKey)
	if err != nil {
		return err
	}
	if !ok {
		adapter := l.adapters[item.Agent]
		if adapter == nil {
			return fmt.Errorf("缺少 %s 适配器", item.Agent)
		}
		read, err := sessionfs.ReadIncrementalLines(item.File, state.Offset)
		if err != nil {
			return err
		}
		records, err := l.records(adapter, read.Lines)
		if err != nil {
			return err
		}
		batch, err = livesync.PlanProjection(state, read.FileHeadHash, size, records, redact.Text)
		if errors.Is(err, livesync.ErrNeedFullRead) {
			full, err := sessionfs.ReadIncrementalLines(item.File, 0)
			if err != nil {
				return err
			}
			records, err = l.records(adapter, full.Lines)
			if err != nil {
				return err
			}
			batch, err = livesync.PlanProjection(state, full.FileHeadHash, size, records, redact.Text)
			if err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		if batch.Empty() {
			return nil
		}
		if path, err = ps.SavePending(batch); err != nil {
			return err
		}
	}
	_, err = livesync.SendProjection(ctx, store, check, ps, state, batch, path)
	return err
}

// records decodes complete lines one by one, as the history sync does, so each
// record keeps its own offsets and messages.
func (l *liveSync) records(adapter sessions.TranscriptAdapter, lines []sessionfs.IncrementalLine) ([]livesync.SourceRecord, error) {
	out := make([]livesync.SourceRecord, 0, len(lines))
	for _, line := range lines {
		msgs, _ := sessionfs.DecodeIncremental(adapter, []sessionfs.IncrementalLine{line})
		out = append(out, livesync.SourceRecord{Offset: line.Offset, EndOffset: line.EndOffset, Raw: line.Data, Messages: msgs})
	}
	return out, nil
}

// sendDelta uploads pending deltas first, then plans a new one from the baseline.
// A changed baseline captures a full checkpoint, which is the only full upload
// the live path performs.
func (l *liveSync) sendDelta(ctx context.Context, now time.Time, token string, store livesync.ObjectStore, check func(context.Context) error, s lineage.State, copy lineage.Copy, item sessions.Session) error {
	ts := livesync.TaskStore{Dir: filepath.Join(l.dir, "deltas")}
	if err := os.MkdirAll(ts.Dir, 0o700); err != nil {
		return err
	}
	pending, err := ts.Load()
	if err != nil {
		return err
	}
	for _, task := range pending {
		if task.SourceKey != s.ID {
			continue
		}
		fence := l.fenceCheck(token, s.ID, task.Manifest.Fence)
		if _, err := livesync.ExecuteDelta(ctx, store, fence, ts, task); err != nil {
			if errors.Is(err, livesync.ErrFenceChanged) || errors.Is(err, livesync.ErrHeadRegressed) {
				// Work bound to an old lease is discarded, never replayed on a new one.
				_ = ts.Remove(task)
			}
			return err
		}
	}
	base, ok, err := l.loadBaseline(s.ID)
	if err != nil {
		return err
	}
	if !ok {
		return l.captureBaseline(ctx, token, s, copy, item)
	}
	info, err := os.Stat(item.File)
	if err != nil {
		return err
	}
	head, err := sessionfs.ReadIncrementalLines(item.File, info.Size())
	if err != nil {
		return err
	}
	historyBase, err := historyBaseOf(item.File, item.Agent)
	if err != nil {
		return err
	}
	var missing []string
	for _, dep := range base.Dependencies {
		if _, err := os.Stat(filepath.Join(l.objectDir, dep)); err != nil {
			missing = append(missing, dep)
		}
	}
	dec := livesync.PlanDelta(base, livesync.DeltaInput{FileHeadHash: head.FileHeadHash, Size: info.Size(), HistoryBase: historyBase, MissingDependencies: missing})
	switch dec.Kind {
	case livesync.DecisionNone:
		return nil
	case livesync.DecisionBaseline:
		log.Printf("实时增量转为新基线（%s）：%s", dec.Reason, s.ID)
		return l.captureBaseline(ctx, token, s, copy, item)
	}
	scope, to, err := livesync.ReadScope(item.File, dec.From, livesync.MaxScopeBytes)
	if err != nil {
		return err
	}
	if len(scope) == 0 {
		return nil
	}
	dec.To = to
	if !l.budget.Reserve(now, int64(len(scope))) {
		return fmt.Errorf("增量流量已达每小时上限，稍后重试")
	}
	manifest, err := livesync.NewDeltaManifest(base, dec, scope, fenceOf(s), now)
	if err != nil {
		return err
	}
	task, err := livesync.NewDeltaTask(ts.Dir, s.ID, manifest, scope)
	if err != nil {
		return err
	}
	if err := ts.Save(task); err != nil {
		return err
	}
	_, err = livesync.ExecuteDelta(ctx, store, check, ts, task)
	return err
}

// captureBaseline freezes a full native checkpoint, publishes it, and records it
// as the baseline future deltas are measured from. Publish runs only after the
// frozen objects exist locally.
func (l *liveSync) captureBaseline(ctx context.Context, token string, s lineage.State, copy lineage.Copy, item sessions.Session) error {
	r := runner.ProtocolReceipt{LineageID: s.ID, Copy: copy, Claim: s.Lease.Claim, Run: lineage.Run{ID: s.Lease.RunID, Runtime: s.Lease.Runtime, CopyID: copy.ID}}
	cp, err := l.protocol.Capture(ctx, r, "live")
	if err != nil {
		return err
	}
	r.Checkpoint = &cp
	if err := l.protocol.Publish(ctx, token, r); err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(l.objectDir, cp.Manifest))
	if err != nil {
		return err
	}
	engine := agents.StateEngine()
	manifest, err := engine.ReadManifest(raw)
	if err != nil {
		return err
	}
	adapter, ok := engine.For(manifest.Agent)
	if !ok {
		return fmt.Errorf("缺少 %s 适配器", manifest.Agent)
	}
	var frozen string
	var deps []string
	for _, f := range manifest.Files {
		if f.Kind == adapter.MainKind() {
			frozen = filepath.Join(l.objectDir, f.SHA256)
		} else {
			deps = append(deps, f.SHA256)
		}
	}
	if frozen == "" {
		return fmt.Errorf("基线缺少主会话文件")
	}
	head, err := sessionfs.ReadIncrementalLines(frozen, cp.NativeCut.Offset)
	if err != nil {
		return err
	}
	historyBase, err := historyBaseOf(frozen, item.Agent)
	if err != nil {
		return err
	}
	base := livesync.Baseline{ManifestSHA256: cp.Manifest, FileHeadHash: head.FileHeadHash, Offset: cp.NativeCut.Offset, HistoryBase: historyBase, Dependencies: deps}
	return l.saveBaseline(s.ID, base)
}

func (l *liveSync) baselinePath(lineageID string) string {
	return filepath.Join(l.dir, "baseline-"+lineageID+".json")
}

func (l *liveSync) loadBaseline(lineageID string) (livesync.Baseline, bool, error) {
	raw, err := os.ReadFile(l.baselinePath(lineageID))
	if errors.Is(err, os.ErrNotExist) {
		return livesync.Baseline{}, false, nil
	}
	if err != nil {
		return livesync.Baseline{}, false, err
	}
	var b livesync.Baseline
	if err := json.Unmarshal(raw, &b); err != nil {
		return livesync.Baseline{}, false, fmt.Errorf("基线记录损坏：%w", err)
	}
	return b, true, nil
}

func (l *liveSync) saveBaseline(lineageID string, b livesync.Baseline) error {
	if err := os.MkdirAll(l.dir, 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(b)
	if err != nil {
		return err
	}
	return atomicfile.Write(l.baselinePath(lineageID), raw)
}

// historyBaseOf returns the canonical JSON of a Codex rollout's history_base, or
// "" for other Agents and for rollouts without one. A change forces a new baseline.
func historyBaseOf(path, agent string) (string, error) {
	if agent != "codex" {
		return "", nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	line, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return "", err
	}
	for i, b := range line {
		if b == '\n' {
			line = line[:i]
			break
		}
	}
	var meta struct {
		Payload struct {
			HistoryBase json.RawMessage `json:"history_base"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(line, &meta); err != nil {
		return "", fmt.Errorf("Codex 首行无法解析：%w", err)
	}
	if len(meta.Payload.HistoryBase) == 0 {
		return "", nil
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, meta.Payload.HistoryBase); err != nil {
		return "", err
	}
	return buf.String(), nil
}
