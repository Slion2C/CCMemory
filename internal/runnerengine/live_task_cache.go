package runnerengine

import (
	"os"
	"path/filepath"
	"sync"
	"time"

	"agentrepo/internal/live"
)

// liveTaskCache memoizes the durable deltas/ task set and each lineage's baseline
// task existence for one worker pass. The scheduler asks those questions for
// every ready unit; answering them with a Glob plus one JSON decode per unit made
// the hot path O(N^2 * M) filesystem work. Mutations performed by this worker
// invalidate the affected facts explicitly, and a directory/file metadata stamp
// catches writes made through another TaskStore instance (tests, operators).
type liveTaskCache struct {
	mu sync.Mutex

	deltaDir    string
	deltaStamp  taskDirStamp
	deltaLoaded bool
	deltaErr    error
	// deltaPending and deltaLegacyExact map a lineage ID to its durable facts.
	deltaPending     map[string]bool
	deltaLegacyExact map[string]bool
	// deltaDirty marks lineages whose facts must be reloaded after a Save/Remove.
	deltaDirty map[string]bool

	baselines map[string]baselineTaskFact
}

// taskDirStamp is the directory metadata that names the task set generation.
type taskDirStamp struct {
	exists bool
	mtime  time.Time
}

func statTaskDir(dir string) taskDirStamp {
	info, err := os.Stat(dir)
	if err != nil {
		return taskDirStamp{}
	}
	return taskDirStamp{exists: true, mtime: info.ModTime()}
}

func (s taskDirStamp) same(other taskDirStamp) bool {
	return s.exists == other.exists && s.mtime.Equal(other.mtime)
}

// baselineTaskFact caches whether one lineage's baseline task exists and whether
// it failed validation. A task that exists but is corrupt still counts as pending.
type baselineTaskFact struct {
	path    string
	stamp   fileStamp
	pending bool
	checked bool
}

// fileStamp is one task file's metadata generation.
type fileStamp struct {
	exists bool
	size   int64
	mtime  time.Time
}

func statTaskFile(path string) fileStamp {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{}
	}
	return fileStamp{exists: true, size: info.Size(), mtime: info.ModTime()}
}

func (s fileStamp) same(other fileStamp) bool {
	return s.exists == other.exists && s.size == other.size && s.mtime.Equal(other.mtime)
}

func (l *LiveSync) taskCache() *liveTaskCache {
	l.tasksMu.Lock()
	defer l.tasksMu.Unlock()
	if l.tasks == nil {
		l.tasks = &liveTaskCache{}
	}
	return l.tasks
}

// beginTaskTick starts a fresh pass. Durable tasks may have changed while an
// earlier flow was yielding, so the set is reloaded on first use.
func (l *LiveSync) beginTaskTick() {
	c := l.taskCache()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resetDeltaLocked(l.deltaTaskDir())
	c.baselines = nil
}

func (c *liveTaskCache) resetDeltaLocked(dir string) {
	c.deltaDir = dir
	c.deltaStamp = taskDirStamp{}
	c.deltaLoaded = false
	c.deltaErr = nil
	c.deltaPending = nil
	c.deltaLegacyExact = nil
	c.deltaDirty = nil
}

func (l *LiveSync) deltaTaskDir() string {
	return filepath.Join(l.dir, "deltas")
}

// invalidateDeltaTasks drops the cached delta facts after this worker saved or
// removed a task. sourceID names the affected lineage; the whole set is reloaded
// once on the next lookup, which is the smallest correct invalidation for one
// directory.
func (l *LiveSync) invalidateDeltaTasks(sourceID string) {
	if sourceID == "" {
		return
	}
	c := l.taskCache()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.deltaDirty == nil {
		c.deltaDirty = map[string]bool{}
	}
	c.deltaDirty[sourceID] = true
}

// invalidateBaselineTask drops one lineage's cached baseline fact after this
// worker saved or removed the task file.
func (l *LiveSync) invalidateBaselineTask(lineageID string) {
	if lineageID == "" {
		return
	}
	c := l.taskCache()
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.baselines, lineageID)
}

// loadDeltaFactsLocked reloads the deltas/ directory once and rebuilds the
// per-lineage fact maps. Caller holds c.mu.
func (c *liveTaskCache) loadDeltaFactsLocked() {
	c.deltaStamp = statTaskDir(c.deltaDir)
	c.deltaLoaded = true
	c.deltaErr = nil
	c.deltaPending = map[string]bool{}
	c.deltaLegacyExact = map[string]bool{}
	c.deltaDirty = nil
	tasks, err := livesync.TaskStore{Dir: c.deltaDir}.Load()
	if err != nil {
		c.deltaErr = err
		return
	}
	for _, task := range tasks {
		if task.SourceKey == "" {
			continue
		}
		c.deltaPending[task.SourceKey] = true
		if task.Publish != nil && task.Publish.Live != nil && task.Publish.Live.FenceMode == "" {
			c.deltaLegacyExact[task.SourceKey] = true
		}
	}
}

// deltaFacts returns a lineage's durable delta facts, reloading when the set was
// explicitly invalidated or the directory changed since it was read.
func (l *LiveSync) deltaFacts(sourceID string) (pending, legacyExact bool, err error) {
	dir := l.deltaTaskDir()
	c := l.taskCache()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.deltaDir != dir {
		c.resetDeltaLocked(dir)
	}
	needsReload := !c.deltaLoaded || c.deltaDirty[sourceID] || !c.deltaStamp.same(statTaskDir(dir))
	if needsReload {
		c.loadDeltaFactsLocked()
	}
	return c.deltaPending[sourceID], c.deltaLegacyExact[sourceID], c.deltaErr
}

// baselineFacts returns one lineage's cached baseline-existence fact, reloading
// when the task file metadata changed. A corrupt task counts as pending.
func (l *LiveSync) baselineFacts(lineageID string) bool {
	path := l.baselineTaskPath(lineageID)
	stamp := statTaskFile(path)
	c := l.taskCache()
	c.mu.Lock()
	fact, ok := c.baselines[lineageID]
	if ok && fact.path == path && fact.stamp.same(stamp) {
		c.mu.Unlock()
		return fact.pending
	}
	c.mu.Unlock()

	_, present, err := l.loadBaselineTask(lineageID)
	pending := err != nil || present

	c.mu.Lock()
	if c.baselines == nil {
		c.baselines = map[string]baselineTaskFact{}
	}
	c.baselines[lineageID] = baselineTaskFact{path: path, stamp: stamp, pending: pending, checked: true}
	c.mu.Unlock()
	return pending
}
