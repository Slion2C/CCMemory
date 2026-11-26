package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"sync"
	"time"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/catalog"
	"agentrepo/internal/content"
	"agentrepo/internal/devices"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/gitmeta"
	"agentrepo/internal/storage/sessionfs"
	"agentrepo/internal/storage/sqlite"
)

type resources struct {
	*catalog.Service
	db      *sqlite.Store
	blobs   *content.Blobs
	devices *devices.Devices

	// cleanup is the managed upload sweep. Read-only resources have none, so
	// verify never deletes upload rows or staging directories.
	cleanup       *content.CleanupRun
	cancelCleanup context.CancelFunc
	// The fields below are written only on the cleanup goroutine, through
	// observeCleanupPass and logRenewalFailures. Close reads them after Wait
	// has joined that goroutine.
	passFailures            int
	lastPassErr             error
	reportedRenewalFailures uint64

	closeOnce sync.Once
	closeErr  error
}

func databasePath(dir string) string { return filepath.Join(dir, "hub", "agentrepo.db") }

// openResources keeps the original signature for callers that predate the
// upload policy. It uses content.DefaultUploadPolicy.
func openResources(dir string, roots []sessions.Root, local, readOnly bool) (*resources, error) {
	return openResourcesWithUploadPolicy(dir, roots, local, readOnly, nil)
}

// openResourcesWithUploadPolicy opens the database and the content store. A nil
// policy selects content.DefaultUploadPolicy. A writable open starts the managed
// cleanup loop. A read-only open never starts it.
func openResourcesWithUploadPolicy(dir string, roots []sessions.Root, local, readOnly bool, policy *content.UploadPolicy) (*resources, error) {
	return openResourcesWithCatalog(dir, roots, nil, local, readOnly, policy)
}

func openResourcesWithCatalog(dir string, roots []sessions.Root, transcripts []sessions.TranscriptAdapter, local, readOnly bool, policy *content.UploadPolicy) (*resources, error) {
	var st *sqlite.Store
	var err error
	if readOnly {
		st, err = sqlite.OpenReadOnly(databasePath(dir))
	} else {
		st, err = sqlite.Open(databasePath(dir))
	}
	if err != nil {
		return nil, err
	}
	if !readOnly {
		// The project/workspace catalogue migration is a startup cost, not a
		// per-poll cost: historically every snapshot/session read scanned all
		// lineages on the writer connection to keep the catalogue current. A
		// read-only verify never writes.
		if err := lineage.MigrateWorkspaceCatalog(context.Background(), st, time.Now().UTC()); err != nil {
			_ = st.Close()
			return nil, err
		}
	}
	resolved := content.DefaultUploadPolicy()
	if policy != nil {
		resolved = *policy
	}
	blobs, err := content.NewBlobsWithPolicy(st, dir, resolved)
	if err != nil {
		// Nothing has been started yet, so closing the database is the only cleanup.
		_ = st.Close()
		return nil, err
	}
	return newResourcesWithTranscripts(dir, st, blobs, roots, transcripts, local, readOnly), nil
}

func newResources(dir string, st *sqlite.Store, blobs *content.Blobs, roots []sessions.Root, local, readOnly bool) *resources {
	return newResourcesWithTranscripts(dir, st, blobs, roots, nil, local, readOnly)
}

func newResourcesWithTranscripts(dir string, st *sqlite.Store, blobs *content.Blobs, roots []sessions.Root, transcripts []sessions.TranscriptAdapter, local, readOnly bool) *resources {
	if len(transcripts) == 0 {
		transcripts = agentcatalog.Default().Transcripts()
	}
	derivedDir := sessionfs.DerivedBase(dir)
	var source sessions.Source = sqlite.Source{Store: st, DeviceID: st.DeviceID()}
	if local {
		cat := sessionfs.New(roots, transcripts...)
		cat.DerivedDir = derivedDir
		source = sessionfs.Source{Catalog: cat, Directory: sqlite.Source{Store: st, DeviceID: st.DeviceID(), LocalOnly: true}}
	}
	var deviceHub *devices.Devices
	if !local && !readOnly {
		deviceHub = devices.NewDevices(st, nil)
	}
	support := sessions.RepositorySupport{Enrich: gitmeta.Enrich}
	if deviceHub != nil {
		support.Online = deviceHub.Online
		support.Refreshed = deviceHub.BroadcastRefresh
	}
	svc := catalog.New(st, source, sessionfs.HistoryReader{Adapters: transcripts, DerivedDir: derivedDir}, st.DeviceID(), sessionfs.LegacyAnnotations{File: filepath.Join(dir, "metadata.json")}, support)
	r := &resources{Service: svc, db: st, blobs: blobs, devices: deviceHub}
	if !readOnly {
		r.startRunCleanup()
	}
	return r
}

// startRunCleanup starts the one managed sweep. Its context comes from
// context.Background, not from the caller, so only Close ends it.
func (r *resources) startRunCleanup() {
	ctx, cancel := context.WithCancel(context.Background())
	r.cancelCleanup = cancel
	r.cleanup = r.blobs.RunCleanupObserved(ctx, nil, r.observeCleanupPass)
}

// observeCleanupPass runs on the cleanup goroutine after every pass. A pass cut
// short by Close is expected and is not recorded as a failure. Any other error
// is logged and counted. A later clean pass does not clear it: a failed pass
// may have deleted an upload row whose staging directory is still on disk, and
// no later pass can find that row again.
//
// Only the cancellation leaves of a pass error are dropped. A fault joined with
// a cancellation is still a fault, and only that fault is logged and counted.
func (r *resources) observeCleanupPass(removed int, err error) {
	if faults := faultsOnly(err); faults != nil {
		r.passFailures++
		r.lastPassErr = faults
		log.Printf("上传清理失败（本轮删除 %d 条过期上传记录）：%v", removed, faults)
	}
	r.logRenewalFailures()
}

// sqliteInterruptCode is SQLITE_INTERRUPT. modernc.org/sqlite returns it when a
// running statement is stopped because its context was cancelled.
const sqliteInterruptCode = 9

// cancellationOnly reports whether every leaf of err is cancellation: a bare
// context.Canceled or a driver SQLITE_INTERRUPT. Nil counts as cancellation.
// Joined errors are walked recursively, so one fault leaf makes the whole
// error a fault. The cleanup context is cancelled only by Close, so a
// cancellation leaf means a pass was cut short by shutdown.
func cancellationOnly(err error) bool {
	if err == nil || err == context.Canceled || isInterrupt(err) {
		return true
	}
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		children := e.Unwrap()
		if len(children) == 0 {
			return false
		}
		for _, child := range children {
			if !cancellationOnly(child) {
				return false
			}
		}
		return true
	case interface{ Unwrap() error }:
		inner := e.Unwrap()
		return inner != nil && cancellationOnly(inner)
	}
	return false
}

// faultsOnly returns err with its cancellation leaves removed, or nil when err
// holds only cancellation. Joined errors are filtered child by child. A single
// wrapper is kept whole when it is not pure cancellation, so a fault wrapped
// around a joined cancellation keeps its message, and the cancellation text
// stays in that one log line. Keeping extra text is the safe direction.
func faultsOnly(err error) error {
	if err == nil || cancellationOnly(err) {
		return nil
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		var kept []error
		for _, child := range multi.Unwrap() {
			if fault := faultsOnly(child); fault != nil {
				kept = append(kept, fault)
			}
		}
		return errors.Join(kept...)
	}
	return err
}

// isInterrupt reports whether err itself is a driver SQLITE_INTERRUPT. Wrapped
// errors are handled by cancellationOnly, which walks Unwrap.
func isInterrupt(err error) bool {
	coded, ok := err.(interface{ Code() int })
	return ok && coded.Code() == sqliteInterruptCode
}

// logRenewalFailures logs the cumulative renewal failure count when it changes.
// A failed renewal does not fail the part that was already committed.
func (r *resources) logRenewalFailures() {
	count, last := r.blobs.RenewalFailures()
	if count == r.reportedRenewalFailures {
		return
	}
	r.reportedRenewalFailures = count
	log.Printf("上传续期失败累计 %d 次（最近一次：%v）", count, last)
}

// Close stops the cleanup loop, waits for it to exit, and then closes SQLite.
// The wait comes first because a pass in flight still uses the database. Close
// does not report its own cancellation as an error. It does report a pass that
// failed for any other reason, even if a later pass succeeded. Close is
// idempotent and returns the same result on every call.
func (r *resources) Close() error {
	r.closeOnce.Do(func() {
		var errs []error
		if r.cleanup != nil {
			r.cancelCleanup()
			// Wait returns the final pass error. observeCleanupPass has already
			// counted every non-cancellation failure, including that one.
			_ = r.cleanup.Wait()
			if r.passFailures > 0 {
				errs = append(errs, fmt.Errorf("上传清理在运行期间失败 %d 轮，最近一次：%w", r.passFailures, r.lastPassErr))
			}
		}
		r.logRenewalFailures()
		if err := r.db.Close(); err != nil {
			errs = append(errs, err)
		}
		r.closeErr = errors.Join(errs...)
	})
	return r.closeErr
}
