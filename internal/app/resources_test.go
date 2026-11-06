package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agentrepo/internal/content"
	"agentrepo/internal/storage/contentfs"
	"agentrepo/internal/storage/sqlite"
)

// sweepStore replaces only the expiry query that the cleanup loop makes. Every
// other store call goes to the real SQLite store.
type sweepStore struct {
	*sqlite.Store
	expired func(context.Context) ([]string, error)
}

func (s sweepStore) ExpiredBlobUploads(ctx context.Context, _ time.Time) ([]string, error) {
	return s.expired(ctx)
}

// fixtureResources opens a real database under a fresh temporary directory and
// assembles the resources with the expiry query replaced by expired. The test
// cleanup closes the resources, which is idempotent.
func fixtureResources(t *testing.T, readOnly bool, expired func(context.Context) ([]string, error)) (*resources, string) {
	t.Helper()
	dir := t.TempDir()
	// A read-only open needs an existing database, so create and close one first.
	seed, err := sqlite.Open(databasePath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	open := sqlite.Open
	if readOnly {
		open = sqlite.OpenReadOnly
	}
	st, err := open(databasePath(dir))
	if err != nil {
		t.Fatal(err)
	}
	blobs, err := content.NewBlobsWithPolicy(sweepStore{Store: st, expired: expired}, contentfs.New(dir), content.DefaultUploadPolicy())
	if err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	r := newResources(dir, st, blobs, nil, false, readOnly)
	t.Cleanup(func() { _ = r.Close() })
	return r, dir
}

func TestResourcesNilPolicySelectsDefault(t *testing.T) {
	// openResources keeps its original signature and must still use the default.
	r, err := openResources(t.TempDir(), nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if got := r.blobs.Policy(); got != content.DefaultUploadPolicy() {
		t.Fatalf("policy = %+v, want default", got)
	}
}

func TestResourcesCustomPolicyIsUsed(t *testing.T) {
	custom := content.UploadPolicy{
		IdleTTL:          time.Hour,
		AbsoluteTTL:      2 * time.Hour,
		DeviceMaxBytes:   1 << 20,
		DeviceMaxUploads: 3,
		GlobalMaxBytes:   0,
	}
	r, err := openResourcesWithUploadPolicy(t.TempDir(), nil, false, false, &custom)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if got := r.blobs.Policy(); got != custom {
		t.Fatalf("policy = %+v, want %+v", got, custom)
	}
}

func TestResourcesInvalidPolicyClosesDatabase(t *testing.T) {
	dir := t.TempDir()
	invalid := content.DefaultUploadPolicy()
	invalid.DeviceMaxUploads = 0
	r, err := openResourcesWithUploadPolicy(dir, nil, false, false, &invalid)
	if !errors.Is(err, content.ErrUploadPolicyInvalid) {
		t.Fatalf("error = %v, want ErrUploadPolicyInvalid", err)
	}
	if r != nil {
		t.Fatal("an invalid policy returned resources")
	}
	// Windows refuses to remove an open SQLite file, so removal shows the handle is closed.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("database handle left open after invalid policy: %v", err)
	}
}

func TestResourcesReadOnlyNeverSweeps(t *testing.T) {
	var sweeps atomic.Int32
	r, _ := fixtureResources(t, true, func(context.Context) ([]string, error) {
		sweeps.Add(1)
		return nil, nil
	})
	if r.cleanup != nil || r.cancelCleanup != nil {
		t.Fatal("read-only resources started the cleanup loop")
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if n := sweeps.Load(); n != 0 {
		t.Fatalf("read-only resources ran %d sweeps", n)
	}
}

func TestResourcesCloseJoinsCleanupBeforeDatabase(t *testing.T) {
	// The first pass blocks in the store until Close cancels its context. This
	// is the case that would crash if SQLite closed under an in-flight pass.
	entered := make(chan struct{})
	var once sync.Once
	r, dir := fixtureResources(t, false, func(ctx context.Context) ([]string, error) {
		once.Do(func() { close(entered) })
		<-ctx.Done()
		return nil, ctx.Err()
	})
	<-entered
	if err := r.Close(); err != nil {
		t.Fatalf("Close after a cancelled pass = %v, want nil", err)
	}
	select {
	case <-r.cleanup.Done():
	default:
		t.Fatal("Close returned while the cleanup loop was still running")
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("database handle leaked after Close: %v", err)
	}
}

// interruptError has the shape of the driver error for a statement stopped by
// sqlite3_interrupt: it reports SQLITE_INTERRUPT through Code.
type interruptError struct{}

func (interruptError) Error() string { return "interrupted (9)" }
func (interruptError) Code() int     { return sqliteInterruptCode }

func TestResourcesCloseIgnoresStatementInterruptedByShutdown(t *testing.T) {
	// modernc.org/sqlite reports a cancelled in-flight statement as SQLITE_INTERRUPT,
	// not context.Canceled. Shutdown must not report that as a failed sweep.
	entered := make(chan struct{})
	var once sync.Once
	r, _ := fixtureResources(t, false, func(ctx context.Context) ([]string, error) {
		once.Do(func() { close(entered) })
		<-ctx.Done()
		return nil, fmt.Errorf("删除上传记录：%w", interruptError{})
	})
	<-entered
	if err := r.Close(); err != nil {
		t.Fatalf("Close after an interrupted statement = %v, want nil", err)
	}
}

// errCleanupFault stands in for a real sweep fault, such as a staging directory
// that cannot be removed.
var errCleanupFault = errors.New("无法删除上传暂存目录：拒绝访问")

func TestCleanupFaultFilterKeepsOnlyFaults(t *testing.T) {
	interrupt := interruptError{}
	cases := []struct {
		name       string
		err        error
		cancelOnly bool
		fault      error // the fault that must survive faultsOnly; nil when none may remain
	}{
		{"nil", nil, true, nil},
		{"bare cancellation", context.Canceled, true, nil},
		{"wrapped cancellation", fmt.Errorf("查询：%w", context.Canceled), true, nil},
		{"bare interrupt", interrupt, true, nil},
		{"wrapped interrupt", fmt.Errorf("删除：%w", interrupt), true, nil},
		{"joined cancellations", errors.Join(context.Canceled, interrupt), true, nil},
		{"bare fault", errCleanupFault, false, errCleanupFault},
		{"fault joined with cancellation", errors.Join(errCleanupFault, context.Canceled), false, errCleanupFault},
		{"nested joins", errors.Join(errors.Join(errCleanupFault, interrupt), fmt.Errorf("查询：%w", context.Canceled)), false, errCleanupFault},
	}
	for _, tc := range cases {
		if got := cancellationOnly(tc.err); got != tc.cancelOnly {
			t.Fatalf("%s: cancellationOnly = %v, want %v", tc.name, got, tc.cancelOnly)
		}
		got := faultsOnly(tc.err)
		if tc.fault == nil {
			if got != nil {
				t.Fatalf("%s: faultsOnly = %v, want nil", tc.name, got)
			}
			continue
		}
		if !errors.Is(got, tc.fault) {
			t.Fatalf("%s: faultsOnly = %v, lost the fault", tc.name, got)
		}
		if errors.Is(got, context.Canceled) {
			t.Fatalf("%s: cancellation survived in %v", tc.name, got)
		}
		var coded interface{ Code() int }
		if errors.As(got, &coded) {
			t.Fatalf("%s: interrupt survived in %v", tc.name, got)
		}
	}
}

// A fault joined with a cancellation is the shape CleanupExpired returns when
// Close cancels a pass that had already failed to remove a staging directory.
// Close must report the fault and must not report the cancellation.
func TestResourcesCloseKeepsFaultJoinedWithCancellation(t *testing.T) {
	entered := make(chan struct{})
	var once sync.Once
	r, _ := fixtureResources(t, false, func(ctx context.Context) ([]string, error) {
		once.Do(func() { close(entered) })
		<-ctx.Done()
		return nil, errors.Join(errCleanupFault, ctx.Err())
	})
	<-entered
	err := r.Close()
	if !errors.Is(err, errCleanupFault) {
		t.Fatalf("Close = %v, want the fault joined with cancellation", err)
	}
	if strings.Contains(err.Error(), context.Canceled.Error()) {
		t.Fatalf("Close reported the cancellation as a fault: %v", err)
	}
}

func TestResourcesCloseIgnoresJoinedCancellation(t *testing.T) {
	entered := make(chan struct{})
	var once sync.Once
	r, _ := fixtureResources(t, false, func(ctx context.Context) ([]string, error) {
		once.Do(func() { close(entered) })
		<-ctx.Done()
		return nil, errors.Join(ctx.Err(), interruptError{})
	})
	<-entered
	if err := r.Close(); err != nil {
		t.Fatalf("Close after a pass that only saw cancellation = %v, want nil", err)
	}
}

func TestResourcesCloseReportsCleanupFailure(t *testing.T) {
	boom := errors.New("expiry query failed")
	r, _ := fixtureResources(t, false, func(context.Context) ([]string, error) {
		return nil, boom
	})
	// The first pass always runs before the loop can observe cancellation, so
	// this failure is recorded deterministically before Close returns.
	if err := r.Close(); !errors.Is(err, boom) {
		t.Fatalf("Close = %v, want the cleanup failure", err)
	}
	if err := r.Close(); !errors.Is(err, boom) {
		t.Fatalf("second Close = %v, want the same failure", err)
	}
}
