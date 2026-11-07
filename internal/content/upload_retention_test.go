package content_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "agentrepo/internal/content"
	"agentrepo/internal/storage/contentfs"
	testsupport "agentrepo/internal/testsupport"
)

// retentionClock is an injected clock. Tests move it forward by hand.
type retentionClock struct{ now time.Time }

func (c *retentionClock) Now() time.Time { return c.now }

const retentionGiB = int64(1) << 30

// retentionBlobs opens a hub store and attaches a Blobs with the given policy
// and clock. The clock is injected into the service, not read from SQL.
func retentionBlobs(t *testing.T, policy UploadPolicy, clock *retentionClock) (*testsupport.Service, *Blobs) {
	t.Helper()
	svc := testsupport.OpenService(t)
	b, err := NewBlobsWithPolicy(svc.DB, contentfs.New(svc.DataDir), policy)
	if err != nil {
		t.Fatal(err)
	}
	if clock != nil {
		SetClockForTest(b, clock.Now)
	}
	return svc, b
}

// retentionSpec declares a distinct object. The bytes are never uploaded for
// admission-only tests, so the size can be large.
func retentionSpec(n int, size int64, project string) BlobSpec {
	return BlobSpec{
		SHA256:     testsupport.BlobSHA([]byte(fmt.Sprintf("retention-%s-%d", project, n))),
		Size:       size,
		PartSize:   DefaultPartSize,
		Project:    project,
		SessionKey: "key-a",
		Kind:       "generic",
	}
}

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func TestUploadPolicyDefaultsAndValidation(t *testing.T) {
	def := DefaultUploadPolicy()
	if def.IdleTTL != 24*time.Hour || def.AbsoluteTTL != 7*24*time.Hour ||
		def.DeviceMaxBytes != 16*retentionGiB || def.DeviceMaxUploads != 32 || def.GlobalMaxBytes != 64*retentionGiB {
		t.Fatalf("defaults = %+v", def)
	}
	if err := def.Validate(); err != nil {
		t.Fatal(err)
	}
	if UploadTTL != 24*time.Hour {
		t.Fatalf("UploadTTL = %s", UploadTTL)
	}

	// Zero global bytes is the one value that disables a cap.
	disabled := def
	disabled.GlobalMaxBytes = 0
	if err := disabled.Validate(); err != nil {
		t.Fatalf("zero global must disable the cap: %v", err)
	}

	invalid := map[string]func(*UploadPolicy){
		"zero idle ttl":       func(p *UploadPolicy) { p.IdleTTL = 0 },
		"negative absolute":   func(p *UploadPolicy) { p.AbsoluteTTL = -time.Second },
		"zero device bytes":   func(p *UploadPolicy) { p.DeviceMaxBytes = 0 },
		"negative device max": func(p *UploadPolicy) { p.DeviceMaxBytes = -1 },
		"zero device uploads": func(p *UploadPolicy) { p.DeviceMaxUploads = 0 },
		"negative uploads":    func(p *UploadPolicy) { p.DeviceMaxUploads = -1 },
		"negative global":     func(p *UploadPolicy) { p.GlobalMaxBytes = -1 },
	}
	svc := testsupport.OpenService(t)
	for name, mutate := range invalid {
		p := DefaultUploadPolicy()
		mutate(&p)
		if err := p.Validate(); !errors.Is(err, ErrUploadPolicyInvalid) {
			t.Fatalf("%s: Validate = %v", name, err)
		}
		if _, err := NewBlobsWithPolicy(svc.DB, contentfs.New(t.TempDir()), p); !errors.Is(err, ErrUploadPolicyInvalid) {
			t.Fatalf("%s: NewBlobsWithPolicy = %v", name, err)
		}
	}

	// NewBlobs keeps its signature and uses the default policy.
	if got := NewBlobs(svc.DB, contentfs.New(t.TempDir())).Policy(); got != def {
		t.Fatalf("NewBlobs policy = %+v", got)
	}
}

func TestUploadPolicyExpiryFormulas(t *testing.T) {
	p := DefaultUploadPolicy()
	t0 := time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)

	if got := p.InitialExpiry(t0); !got.Equal(t0.Add(24 * time.Hour)) {
		t.Fatalf("initial = %s", got)
	}
	short := p
	short.AbsoluteTTL = 2 * time.Hour
	if got := short.InitialExpiry(t0); !got.Equal(t0.Add(2 * time.Hour)) {
		t.Fatalf("initial with short absolute = %s", got)
	}

	// Renewal slides from now and never shortens the current expiry.
	if got := p.RenewedExpiry(t0, t0.Add(24*time.Hour), t0.Add(23*time.Hour)); !got.Equal(t0.Add(47 * time.Hour)) {
		t.Fatalf("renew = %s", got)
	}
	if got := p.RenewedExpiry(t0, t0.Add(47*time.Hour), t0.Add(time.Hour)); !got.Equal(t0.Add(47 * time.Hour)) {
		t.Fatalf("renew shortened = %s", got)
	}
	// Renewal is capped at the absolute deadline.
	if got := p.RenewedExpiry(t0, t0.Add(100*time.Hour), t0.Add(160*time.Hour)); !got.Equal(t0.Add(7 * 24 * time.Hour)) {
		t.Fatalf("renew past absolute = %s", got)
	}
	// After the absolute deadline the result is not in the future.
	if got := p.RenewedExpiry(t0, t0.Add(160*time.Hour), t0.Add(169*time.Hour)); got.After(t0.Add(169 * time.Hour)) {
		t.Fatalf("renewal past absolute stayed alive: %s", got)
	}
}

// Boundary: 32 pending uploads are admitted and the 33rd is rejected. Resuming
// one of the 32 is still allowed, and other owners are unaffected.
func TestDeviceUploadCountBoundary(t *testing.T) {
	clock := &retentionClock{now: time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)}
	_, b := retentionBlobs(t, DefaultUploadPolicy(), clock)
	ctx := context.Background()
	caller := deviceCaller("dev-a", "/work/a")

	var first UploadState
	for i := 1; i <= 32; i++ {
		state, err := b.Init(ctx, retentionSpec(i, 4, "/work/a"), caller)
		if err != nil {
			t.Fatalf("upload %d rejected: %v", i, err)
		}
		if i == 1 {
			first = state
		}
	}
	_, err := b.Init(ctx, retentionSpec(33, 4, "/work/a"), caller)
	if !errors.Is(err, ErrBlobQuotaExceeded) {
		t.Fatalf("33rd upload = %v", err)
	}
	var quota *BlobQuotaError
	if !errors.As(err, &quota) || quota.Scope != QuotaScopeDeviceUploads || quota.Limit != 32 || quota.InUse != 32 {
		t.Fatalf("quota error = %#v", err)
	}

	resumed, err := b.Init(ctx, retentionSpec(1, 4, "/work/a"), caller)
	if err != nil || resumed.UploadID != first.UploadID {
		t.Fatalf("resume at the limit = %+v %v", resumed, err)
	}
	if _, err := b.Init(ctx, retentionSpec(33, 4, "/work/b"), deviceCaller("dev-b", "/work/b")); err != nil {
		t.Fatalf("other owner blocked: %v", err)
	}

	// Once the idle expiry passes, expired rows no longer count.
	clock.now = clock.now.Add(25 * time.Hour)
	if _, err := b.Init(ctx, retentionSpec(34, 4, "/work/a"), caller); err != nil {
		t.Fatalf("expired uploads still counted: %v", err)
	}
}

// Boundary: two 8 GiB uploads fill the 16 GiB device byte cap exactly. One more
// byte is rejected, and resuming an upload at the cap is allowed.
func TestDeviceByteBoundary(t *testing.T) {
	_, b := retentionBlobs(t, DefaultUploadPolicy(), nil)
	ctx := context.Background()
	caller := deviceCaller("dev-a", "/work/a")
	eightGiB := 8 * retentionGiB

	first, err := b.Init(ctx, retentionSpec(1, eightGiB, "/work/a"), caller)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Init(ctx, retentionSpec(2, eightGiB, "/work/a"), caller); err != nil {
		t.Fatalf("exact 16 GiB rejected: %v", err)
	}
	_, err = b.Init(ctx, retentionSpec(3, 1, "/work/a"), caller)
	var quota *BlobQuotaError
	if !errors.As(err, &quota) || quota.Scope != QuotaScopeDeviceBytes || quota.Limit != 16*retentionGiB {
		t.Fatalf("16 GiB + 1 byte = %v", err)
	}
	resumed, err := b.Init(ctx, retentionSpec(1, eightGiB, "/work/a"), caller)
	if err != nil || resumed.UploadID != first.UploadID {
		t.Fatalf("resume over the byte cap = %+v %v", resumed, err)
	}
}

// Boundary: eight owners declaring 8 GiB each reach the 64 GiB global cap.
// The ninth owner's single byte is rejected. Zero disables the global cap.
func TestGlobalByteBoundary(t *testing.T) {
	ctx := context.Background()
	eightGiB := 8 * retentionGiB

	_, b := retentionBlobs(t, DefaultUploadPolicy(), nil)
	for i := 1; i <= 8; i++ {
		repo := fmt.Sprintf("/work/g%d", i)
		if _, err := b.Init(ctx, retentionSpec(i, eightGiB, repo), deviceCaller(fmt.Sprintf("dev-g%d", i), repo)); err != nil {
			t.Fatalf("owner %d at 8 GiB: %v", i, err)
		}
	}
	_, err := b.Init(ctx, retentionSpec(9, 1, "/work/g9"), deviceCaller("dev-g9", "/work/g9"))
	var quota *BlobQuotaError
	if !errors.As(err, &quota) || quota.Scope != QuotaScopeGlobalBytes || quota.Limit != 64*retentionGiB {
		t.Fatalf("64 GiB + 1 byte = %v", err)
	}

	unlimited := DefaultUploadPolicy()
	unlimited.GlobalMaxBytes = 0
	_, open := retentionBlobs(t, unlimited, nil)
	for i := 1; i <= 9; i++ {
		repo := fmt.Sprintf("/work/g%d", i)
		if _, err := open.Init(ctx, retentionSpec(i, eightGiB, repo), deviceCaller(fmt.Sprintf("dev-g%d", i), repo)); err != nil {
			t.Fatalf("global disabled, owner %d: %v", i, err)
		}
	}
}

// Expiry is exact: an upload expires at created+IdleTTL and is still valid one
// nanosecond earlier.
func TestUploadExpiryExactBoundary(t *testing.T) {
	clock := &retentionClock{now: time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)}
	svc, b := retentionBlobs(t, DefaultUploadPolicy(), clock)
	ctx := context.Background()
	caller := deviceCaller("dev-a", "/work/a")

	state, err := b.Init(ctx, retentionSpec(1, 4, "/work/a"), caller)
	if err != nil {
		t.Fatal(err)
	}
	want := clock.now.Add(24 * time.Hour)
	if !state.ExpiresAt.Equal(want) {
		t.Fatalf("expiry = %s, want %s", state.ExpiresAt, want)
	}
	clock.now = want.Add(-time.Nanosecond)
	if _, err := b.Status(ctx, state.UploadID, caller); err != nil {
		t.Fatalf("one nanosecond early = %v", err)
	}
	clock.now = want
	if _, err := b.Status(ctx, state.UploadID, caller); !errors.Is(err, ErrUploadNotFound) {
		t.Fatalf("at the exact expiry = %v", err)
	}
	if _, ok, _ := svc.DB.GetBlobUpload(ctx, state.UploadID); ok {
		t.Fatal("expired upload row survived access")
	}
}

// Absolute boundary: with IdleTTL 1h and AbsoluteTTL 2h, renewals slide the
// expiry until exactly created+2h. That instant is expired, with no renewal past it.
func TestAbsoluteExpiryExactBoundary(t *testing.T) {
	policy := DefaultUploadPolicy()
	policy.IdleTTL = time.Hour
	policy.AbsoluteTTL = 2 * time.Hour
	start := time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)
	clock := &retentionClock{now: start}
	_, b := retentionBlobs(t, policy, clock)
	ctx := context.Background()
	caller := deviceCaller("dev-a", "/work/a")
	spec := retentionSpec(1, 4, "/work/a")

	first, err := b.Init(ctx, spec, caller)
	if err != nil {
		t.Fatal(err)
	}
	clock.now = start.Add(50 * time.Minute)
	renewed, err := b.Init(ctx, spec, caller)
	if err != nil || renewed.UploadID != first.UploadID || !renewed.ExpiresAt.Equal(start.Add(110*time.Minute)) {
		t.Fatalf("slide to 1h50m = %+v %v", renewed, err)
	}
	clock.now = start.Add(105 * time.Minute)
	capped, err := b.Init(ctx, spec, caller)
	if err != nil || !capped.ExpiresAt.Equal(start.Add(2*time.Hour)) {
		t.Fatalf("renewal must cap at the absolute deadline = %+v %v", capped, err)
	}
	clock.now = start.Add(2*time.Hour - time.Nanosecond)
	if _, err := b.Status(ctx, first.UploadID, caller); err != nil {
		t.Fatalf("one nanosecond before absolute = %v", err)
	}
	clock.now = start.Add(2 * time.Hour)
	if _, err := b.Status(ctx, first.UploadID, caller); !errors.Is(err, ErrUploadNotFound) {
		t.Fatalf("at absolute = %v", err)
	}
	// An absolute-expired upload is never resumed. A new Init creates a new one.
	fresh, err := b.Init(ctx, spec, caller)
	if err != nil || fresh.UploadID == first.UploadID {
		t.Fatalf("absolute-expired upload resumed: %+v %v", fresh, err)
	}
}

// Sliding renewal through Init and PutPart keeps a live upload alive until the
// absolute cap, and then nothing revives it.
func TestSlidingRenewalCapsAtAbsoluteDeadline(t *testing.T) {
	start := time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)
	clock := &retentionClock{now: start}
	_, b := retentionBlobs(t, DefaultUploadPolicy(), clock)
	ctx := context.Background()
	caller := deviceCaller("dev-a", "/work/a")
	absolute := start.Add(7 * 24 * time.Hour)
	data := []byte("0123456789")
	spec := BlobSpec{SHA256: testsupport.BlobSHA(data), Size: int64(len(data)), PartSize: 4, Project: "/work/a", SessionKey: "key-a"}

	first, err := b.Init(ctx, spec, caller)
	if err != nil {
		t.Fatal(err)
	}
	for step := 1; step <= 7; step++ {
		clock.now = start.Add(time.Duration(step) * 23 * time.Hour)
		state, err := b.Init(ctx, spec, caller)
		if err != nil || state.UploadID != first.UploadID {
			t.Fatalf("step %d resume = %+v %v", step, state, err)
		}
		want := earlier(clock.now.Add(24*time.Hour), absolute)
		if !state.ExpiresAt.Equal(want) {
			t.Fatalf("step %d expiry = %s, want %s", step, state.ExpiresAt, want)
		}
	}

	// A committed part renews as well: from 161h, one part keeps it to the cap.
	if _, err := b.PutPart(ctx, first.UploadID, caller, 1, testsupport.BlobSHA(data[:4]), bytes.NewReader(data[:4])); err != nil {
		t.Fatalf("part at cap-minus-7h = %v", err)
	}
	status, err := b.Status(ctx, first.UploadID, caller)
	if err != nil || !status.ExpiresAt.Equal(absolute) {
		t.Fatalf("status after part = %+v %v", status, err)
	}

	clock.now = absolute.Add(-time.Nanosecond)
	if _, err := b.Status(ctx, first.UploadID, caller); err != nil {
		t.Fatalf("just before absolute = %v", err)
	}
	clock.now = absolute
	if _, err := b.Status(ctx, first.UploadID, caller); !errors.Is(err, ErrUploadNotFound) {
		t.Fatalf("at absolute = %v", err)
	}
	if _, err := b.PutPart(ctx, first.UploadID, caller, 1, testsupport.BlobSHA(data[:4]), bytes.NewReader(data[:4])); !errors.Is(err, ErrUploadNotFound) {
		t.Fatalf("part after absolute = %v", err)
	}
}

// A part committed mid-window slides the idle expiry without changing the
// recorded part size or the uploaded-parts list.
func TestPartCommitSlidesIdleWithoutChangingLayout(t *testing.T) {
	start := time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)
	clock := &retentionClock{now: start}
	_, b := retentionBlobs(t, DefaultUploadPolicy(), clock)
	ctx := context.Background()
	caller := deviceCaller("dev-a", "/work/a")
	data := []byte("0123456789")
	spec := BlobSpec{SHA256: testsupport.BlobSHA(data), Size: 10, PartSize: 4, Project: "/work/a", SessionKey: "key-a"}

	state, err := b.Init(ctx, spec, caller)
	if err != nil {
		t.Fatal(err)
	}
	clock.now = start.Add(23 * time.Hour)
	part, err := b.PutPart(ctx, state.UploadID, caller, 1, testsupport.BlobSHA(data[:4]), bytes.NewReader(data[:4]))
	if err != nil {
		t.Fatal(err)
	}
	if !part.CreatedAt.Equal(clock.now) {
		t.Fatalf("part created at %s, want injected clock %s", part.CreatedAt, clock.now)
	}
	status, err := b.Status(ctx, state.UploadID, caller)
	if err != nil || !status.ExpiresAt.Equal(start.Add(47*time.Hour)) {
		t.Fatalf("expiry after part = %+v %v", status, err)
	}
	if status.PartSize != 4 || status.PartCount != 3 || len(status.UploadedParts) != 1 || status.UploadedParts[0] != 1 {
		t.Fatalf("layout changed: %+v", status)
	}
}

// renewFault wraps the real store and fails only the expiry renewal.
type renewFault struct {
	Store
	fail bool
}

var errRenewFault = errors.New("injected renewal fault")

func (f *renewFault) RefreshBlobUploadExpiry(ctx context.Context, uploadID string, now, expires time.Time) error {
	if f.fail {
		return errRenewFault
	}
	return f.Store.RefreshBlobUploadExpiry(ctx, uploadID, now, expires)
}

// A committed part still reports success when its renewal fails. The failure
// is counted, Status shows the expiry that is actually stored, and the next
// committed part renews again.
func TestPartSucceedsWhenRenewalFails(t *testing.T) {
	start := time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)
	clock := &retentionClock{now: start}
	svc := testsupport.OpenService(t)
	store := &renewFault{Store: svc.DB}
	b, err := NewBlobsWithPolicy(store, contentfs.New(svc.DataDir), DefaultUploadPolicy())
	if err != nil {
		t.Fatal(err)
	}
	SetClockForTest(b, clock.Now)
	ctx := context.Background()
	caller := deviceCaller("dev-a", "/work/a")
	data := []byte("0123456789")
	spec := BlobSpec{SHA256: testsupport.BlobSHA(data), Size: 10, PartSize: 4, Project: "/work/a", SessionKey: "key-a"}

	state, err := b.Init(ctx, spec, caller)
	if err != nil {
		t.Fatal(err)
	}
	store.fail = true
	clock.now = start.Add(23 * time.Hour)
	if _, err := b.PutPart(ctx, state.UploadID, caller, 1, testsupport.BlobSHA(data[:4]), bytes.NewReader(data[:4])); err != nil {
		t.Fatalf("committed part reported %v", err)
	}
	status, err := b.Status(ctx, state.UploadID, caller)
	if err != nil || !status.ExpiresAt.Equal(start.Add(24*time.Hour)) || len(status.UploadedParts) != 1 {
		t.Fatalf("status after failed renewal = %+v %v", status, err)
	}
	count, last := b.RenewalFailures()
	if count != 1 || !errors.Is(last, errRenewFault) {
		t.Fatalf("renewal failures = %d %v", count, last)
	}

	store.fail = false
	if _, err := b.PutPart(ctx, state.UploadID, caller, 2, testsupport.BlobSHA(data[4:8]), bytes.NewReader(data[4:8])); err != nil {
		t.Fatal(err)
	}
	status, err = b.Status(ctx, state.UploadID, caller)
	if err != nil || !status.ExpiresAt.Equal(start.Add(47*time.Hour)) {
		t.Fatalf("status after recovered renewal = %+v %v", status, err)
	}
	if count, _ := b.RenewalFailures(); count != 1 {
		t.Fatalf("failure count changed: %d", count)
	}
}

// Aborting an upload releases its declared quota immediately.
func TestAbortReleasesQuota(t *testing.T) {
	policy := DefaultUploadPolicy()
	policy.DeviceMaxUploads = 1
	_, b := retentionBlobs(t, policy, nil)
	ctx := context.Background()
	caller := deviceCaller("dev-a", "/work/a")

	state, err := b.Init(ctx, retentionSpec(1, 4, "/work/a"), caller)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Init(ctx, retentionSpec(2, 4, "/work/a"), caller); !errors.Is(err, ErrBlobQuotaExceeded) {
		t.Fatalf("second upload with cap 1 = %v", err)
	}
	if err := b.Abort(ctx, state.UploadID, caller); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Init(ctx, retentionSpec(2, 4, "/work/a"), caller); err != nil {
		t.Fatalf("quota not released by abort: %v", err)
	}
}

// Over-quota resume: an existing upload is always resumable, but a new one is
// refused while the owner is at its limit. Completed-object dedupe never checks quota.
func TestCompletedDedupeNeedsNoUploadQuota(t *testing.T) {
	policy := DefaultUploadPolicy()
	policy.DeviceMaxUploads = 1
	_, b := retentionBlobs(t, policy, nil)
	ctx := context.Background()
	caller := deviceCaller("dev-a", "/work/a")
	done := []byte("already-stored")
	doneSpec := BlobSpec{SHA256: testsupport.BlobSHA(done), Size: int64(len(done)), PartSize: 4, Project: "/work/a", SessionKey: "key-a", Kind: "generic"}
	testsupport.UploadBlob(t, b, doneSpec, caller, done)

	// Fill the one pending slot, so the owner is now at its limit.
	if _, err := b.Init(ctx, retentionSpec(5, 4, "/work/a"), caller); err != nil {
		t.Fatal(err)
	}
	again, err := b.Init(ctx, doneSpec, caller)
	if err != nil || !again.Deduplicated {
		t.Fatalf("completed dedupe at quota = %+v %v", again, err)
	}
	if _, err := b.Init(ctx, retentionSpec(6, 4, "/work/a"), caller); !errors.Is(err, ErrBlobQuotaExceeded) {
		t.Fatalf("new upload at quota = %v", err)
	}
}

// Size hint: a resume keeps the original part layout even when the client
// asks for a different part size.
func TestResumeKeepsOriginalPartSize(t *testing.T) {
	_, b := retentionBlobs(t, DefaultUploadPolicy(), nil)
	ctx := context.Background()
	caller := deviceCaller("dev-a", "/work/a")
	spec := BlobSpec{SHA256: testsupport.BlobSHA([]byte("0123456789")), Size: 10, PartSize: 4, Project: "/work/a", SessionKey: "key-a"}

	first, err := b.Init(ctx, spec, caller)
	if err != nil {
		t.Fatal(err)
	}
	hint := spec
	hint.PartSize = 8
	resumed, err := b.Init(ctx, hint, caller)
	if err != nil || resumed.UploadID != first.UploadID {
		t.Fatalf("resume = %+v %v", resumed, err)
	}
	if resumed.PartSize != 4 || resumed.PartCount != 3 {
		t.Fatalf("hint changed layout: %+v", resumed)
	}
}

// Concurrent identical Inits share one row. The quota then counts that row only.
func TestConcurrentIdenticalInitsShareOneRow(t *testing.T) {
	policy := DefaultUploadPolicy()
	policy.DeviceMaxUploads = 2
	_, b := retentionBlobs(t, policy, nil)
	ctx := context.Background()
	caller := deviceCaller("dev-a", "/work/a")
	spec := retentionSpec(1, 4, "/work/a")

	const n = 16
	ids := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			state, err := b.Init(ctx, spec, caller)
			ids[i], errs[i] = state.UploadID, err
		}(i)
	}
	wg.Wait()
	for i := range ids {
		if errs[i] != nil || ids[i] != ids[0] {
			t.Fatalf("init %d = %q %v, want %q", i, ids[i], errs[i], ids[0])
		}
	}
	// Exactly one row exists, so a second distinct upload still fits the cap of two.
	if _, err := b.Init(ctx, retentionSpec(2, 4, "/work/a"), caller); err != nil {
		t.Fatalf("second distinct upload: %v", err)
	}
	if _, err := b.Init(ctx, retentionSpec(3, 4, "/work/a"), caller); !errors.Is(err, ErrBlobQuotaExceeded) {
		t.Fatalf("third upload = %v", err)
	}
}

// Quota admission is atomic. With a cap of five, twenty racing Inits admit
// exactly five and reject fifteen with the quota error.
func TestConcurrentAdmissionIsAtomic(t *testing.T) {
	policy := DefaultUploadPolicy()
	policy.DeviceMaxUploads = 5
	_, b := retentionBlobs(t, policy, nil)
	ctx := context.Background()
	caller := deviceCaller("dev-a", "/work/a")

	const n = 20
	var admitted, rejected, other atomic.Int32
	var wg sync.WaitGroup
	for i := 1; i <= n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := b.Init(ctx, retentionSpec(i, 4, "/work/a"), caller)
			switch {
			case err == nil:
				admitted.Add(1)
			case errors.Is(err, ErrBlobQuotaExceeded):
				rejected.Add(1)
			default:
				other.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if admitted.Load() != 5 || rejected.Load() != 15 || other.Load() != 0 {
		t.Fatalf("admitted=%d rejected=%d other=%d", admitted.Load(), rejected.Load(), other.Load())
	}
}

// Quota reservation is per declared size. A rejected admission leaves no row,
// so a smaller upload from the same owner still fits.
func TestRejectedAdmissionLeavesNoRow(t *testing.T) {
	policy := DefaultUploadPolicy()
	policy.DeviceMaxBytes = 10
	_, b := retentionBlobs(t, policy, nil)
	ctx := context.Background()
	caller := deviceCaller("dev-a", "/work/a")

	if _, err := b.Init(ctx, retentionSpec(1, 11, "/work/a"), caller); !errors.Is(err, ErrBlobQuotaExceeded) {
		t.Fatalf("oversized = %v", err)
	}
	if _, err := b.Init(ctx, retentionSpec(2, 10, "/work/a"), caller); err != nil {
		t.Fatalf("exact device bytes = %v", err)
	}
}

// listFault wraps the real store and can fail the expired-upload listing.
type listFault struct {
	Store
	fail atomic.Bool
}

var errListFault = errors.New("injected list fault")

func (f *listFault) ExpiredBlobUploads(ctx context.Context, now time.Time) ([]string, error) {
	if f.fail.Load() {
		return nil, errListFault
	}
	return f.Store.ExpiredBlobUploads(ctx, now)
}

type passRecord struct {
	removed int
	err     error
}

// The observer sees every pass. A failing pass followed by a successful one is
// visible to the observer, while onDone receives only the final pass.
func TestRunCleanupObservedReportsEveryPass(t *testing.T) {
	start := time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)
	clock := &retentionClock{now: start}
	svc := testsupport.OpenService(t)
	store := &listFault{Store: svc.DB}
	b, err := NewBlobsWithPolicy(store, contentfs.New(svc.DataDir), DefaultUploadPolicy())
	if err != nil {
		t.Fatal(err)
	}
	SetClockForTest(b, clock.Now)
	SetCleanupIntervalForTest(b, 5*time.Millisecond)
	ctx := context.Background()
	if _, err := b.Init(ctx, retentionSpec(1, 4, "/work/a"), deviceCaller("dev-a", "/work/a")); err != nil {
		t.Fatal(err)
	}
	clock.now = start.Add(25 * time.Hour)

	store.fail.Store(true)
	passes := make(chan passRecord, 4096)
	var doneCalls atomic.Int32
	var doneErr error
	runCtx, cancel := context.WithCancel(context.Background())
	run := b.RunCleanupObserved(runCtx,
		func(err error) { doneCalls.Add(1); doneErr = err },
		func(removed int, err error) { passes <- passRecord{removed: removed, err: err} })

	sawFailure := false
	deadline := time.After(5 * time.Second)
	for done := false; !done; {
		select {
		case p := <-passes:
			switch {
			case p.err != nil:
				if !errors.Is(p.err, errListFault) {
					t.Fatalf("pass error = %v", p.err)
				}
				if !sawFailure {
					sawFailure = true
					store.fail.Store(false)
				}
			case p.removed == 1:
				done = true
			default:
				t.Fatalf("pass removed %d with no error", p.removed)
			}
		case <-deadline:
			t.Fatal("no successful pass after the injected failure")
		}
	}
	if !sawFailure {
		t.Fatal("observer never saw the failing pass")
	}
	cancel()
	if err := run.Wait(); err != nil {
		t.Fatalf("final pass error = %v", err)
	}
	if doneCalls.Load() != 1 || doneErr != nil {
		t.Fatalf("onDone calls=%d err=%v", doneCalls.Load(), doneErr)
	}
}

// When the last pass fails, Wait and onDone both report that error, and the
// loop has delivered every failing pass to the observer.
func TestRunCleanupFinalErrorReachesOnDone(t *testing.T) {
	start := time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)
	clock := &retentionClock{now: start}
	svc := testsupport.OpenService(t)
	store := &listFault{Store: svc.DB}
	store.fail.Store(true)
	b, err := NewBlobsWithPolicy(store, contentfs.New(svc.DataDir), DefaultUploadPolicy())
	if err != nil {
		t.Fatal(err)
	}
	SetClockForTest(b, clock.Now)
	SetCleanupIntervalForTest(b, 5*time.Millisecond)

	passes := make(chan passRecord, 4096)
	var doneCalls atomic.Int32
	var doneErr error
	runCtx, cancel := context.WithCancel(context.Background())
	run := b.RunCleanupObserved(runCtx,
		func(err error) { doneCalls.Add(1); doneErr = err },
		func(removed int, err error) { passes <- passRecord{removed: removed, err: err} })

	for seen := 0; seen < 2; {
		select {
		case p := <-passes:
			if !errors.Is(p.err, errListFault) {
				t.Fatalf("pass error = %v", p.err)
			}
			seen++
		case <-time.After(5 * time.Second):
			t.Fatal("no failing passes observed")
		}
	}
	cancel()
	if err := run.Wait(); !errors.Is(err, errListFault) {
		t.Fatalf("Wait = %v", err)
	}
	if doneCalls.Load() != 1 || !errors.Is(doneErr, errListFault) {
		t.Fatalf("onDone calls=%d err=%v", doneCalls.Load(), doneErr)
	}
}

var (
	errRemoveFault = errors.New("injected remove fault")
	errDeleteFault = errors.New("injected delete fault")
)

// removeFault replaces RemoveAll. It can fail, and it can run a hook first.
type removeFault struct {
	Files
	fail     bool
	onRemove func()
}

func (f *removeFault) RemoveAll(path string) error {
	if f.onRemove != nil {
		f.onRemove()
	}
	if f.fail {
		return errRemoveFault
	}
	return nil
}

// deleteFault lets the first expired-row delete through, then fails the next.
// It counts only while armed, so earlier Inits do not consume the count.
type deleteFault struct {
	Store
	armed bool
	calls int
}

func (f *deleteFault) DeleteExpiredBlobUpload(ctx context.Context, uploadID string, now time.Time) (bool, error) {
	if f.armed {
		f.calls++
		if f.calls >= 2 {
			return false, errDeleteFault
		}
	}
	return f.Store.DeleteExpiredBlobUpload(ctx, uploadID, now)
}

// seedExpiredUploads creates two uploads through the real service, then moves
// the clock past their expiry.
func seedExpiredUploads(t *testing.T, svc *testsupport.Service, clock *retentionClock) []UploadState {
	t.Helper()
	start := clock.now
	b, err := NewBlobsWithPolicy(svc.DB, contentfs.New(svc.DataDir), DefaultUploadPolicy())
	if err != nil {
		t.Fatal(err)
	}
	SetClockForTest(b, clock.Now)
	caller := deviceCaller("dev-a", "/work/a")
	var out []UploadState
	for i := 1; i <= 2; i++ {
		state, err := b.Init(context.Background(), retentionSpec(i, 4, "/work/a"), caller)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, state)
	}
	clock.now = start.Add(25 * time.Hour)
	return out
}

func rowsPresent(t *testing.T, svc *testsupport.Service, states []UploadState) int {
	t.Helper()
	n := 0
	for _, s := range states {
		if _, ok, err := svc.DB.GetBlobUpload(context.Background(), s.UploadID); err != nil {
			t.Fatal(err)
		} else if ok {
			n++
		}
	}
	return n
}

// A RemoveAll failure followed by cancellation must report both, not only the
// cancellation.
func TestCleanupJoinsRemoveErrorWithCancellation(t *testing.T) {
	clock := &retentionClock{now: time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)}
	svc := testsupport.OpenService(t)
	states := seedExpiredUploads(t, svc, clock)

	ctx, cancel := context.WithCancel(context.Background())
	files := &removeFault{Files: contentfs.New(svc.DataDir), fail: true, onRemove: cancel}
	b, err := NewBlobsWithPolicy(svc.DB, files, DefaultUploadPolicy())
	if err != nil {
		t.Fatal(err)
	}
	SetClockForTest(b, clock.Now)

	removed, err := b.CleanupExpired(ctx)
	if removed != 1 {
		t.Fatalf("removed = %d, want 1 before the cancellation", removed)
	}
	if !errors.Is(err, errRemoveFault) || !errors.Is(err, context.Canceled) {
		t.Fatalf("cleanup error dropped a cause: %v", err)
	}
	if n := rowsPresent(t, svc, states); n != 1 {
		t.Fatalf("rows still present = %d, want 1 (the second expired row was not reached)", n)
	}
}

// A RemoveAll failure followed by a store error must report both.
func TestCleanupJoinsRemoveErrorWithStoreError(t *testing.T) {
	clock := &retentionClock{now: time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)}
	svc := testsupport.OpenService(t)
	states := seedExpiredUploads(t, svc, clock)

	store := &deleteFault{Store: svc.DB, armed: true}
	files := &removeFault{Files: contentfs.New(svc.DataDir), fail: true}
	b, err := NewBlobsWithPolicy(store, files, DefaultUploadPolicy())
	if err != nil {
		t.Fatal(err)
	}
	SetClockForTest(b, clock.Now)

	removed, err := b.CleanupExpired(context.Background())
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if !errors.Is(err, errRemoveFault) || !errors.Is(err, errDeleteFault) {
		t.Fatalf("cleanup error dropped a cause: %v", err)
	}
	if n := rowsPresent(t, svc, states); n != 1 {
		t.Fatalf("rows still present = %d, want 1", n)
	}
}

// A pure cancellation with no filesystem error must stay unwrapped, so callers
// can recognise it with == context.Canceled.
func TestCleanupPureCancelStaysUnwrapped(t *testing.T) {
	clock := &retentionClock{now: time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)}
	svc := testsupport.OpenService(t)
	seedExpiredUploads(t, svc, clock)

	ctx, cancel := context.WithCancel(context.Background())
	files := &removeFault{Files: contentfs.New(svc.DataDir), onRemove: cancel}
	b, err := NewBlobsWithPolicy(svc.DB, files, DefaultUploadPolicy())
	if err != nil {
		t.Fatal(err)
	}
	SetClockForTest(b, clock.Now)

	removed, err := b.CleanupExpired(ctx)
	if removed != 1 || err != context.Canceled {
		t.Fatalf("removed=%d err=%#v, want 1 and exactly context.Canceled", removed, err)
	}
}

// Managed cleanup runs one pass at startup, removes expired uploads, reports
// the final error once through onDone, and closes Done when stopped.
func TestRunCleanupJoinsAndStops(t *testing.T) {
	clock := &retentionClock{now: time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)}
	svc, b := retentionBlobs(t, DefaultUploadPolicy(), clock)
	ctx := context.Background()
	caller := deviceCaller("dev-a", "/work/a")
	state, err := b.Init(ctx, retentionSpec(1, 4, "/work/a"), caller)
	if err != nil {
		t.Fatal(err)
	}
	clock.now = clock.now.Add(25 * time.Hour)

	var calls atomic.Int32
	runCtx, cancel := context.WithCancel(context.Background())
	run := b.RunCleanup(runCtx, func(error) { calls.Add(1) })
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, ok, err := svc.DB.GetBlobUpload(ctx, state.UploadID)
		if err == nil && !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("startup cleanup pass did not remove the expired upload")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := run.Wait(); err != nil {
		t.Fatalf("clean stop = %v", err)
	}
	select {
	case <-run.Done():
	default:
		t.Fatal("Done is not closed after Wait")
	}
	if calls.Load() != 1 {
		t.Fatalf("onDone called %d times", calls.Load())
	}
}
