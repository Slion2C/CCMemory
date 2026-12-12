// Package lineage implements the upload authority protocol in ADR-0003.
// A lease authorizes history writes; it never proves exclusive execution.
package lineage

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"agentrepo/internal/sessions"
)

var (
	ErrConflict      = errors.New("protocol_conflict")
	ErrInvalid       = errors.New("protocol_invalid")
	ErrFenced        = errors.New("fenced")
	ErrMissing       = errors.New("protocol_not_found")
	ErrForbidden     = errors.New("protocol_forbidden")
	ErrCheckpointLag = errors.New("checkpoint_lag")
	// ErrSnapshotConsent means a non-managed directory needs an explicit
	// operator confirmation before its contents are uploaded as a snapshot.
	ErrSnapshotConsent      = errors.New("snapshot_consent_required")
	ErrCheckpointUnverified = errors.New("checkpoint_unverified")
	ErrRecoveryConfirmation = errors.New("recovery_confirmation_required")
	ErrUnsupported          = errors.New("protocol_capability_unavailable")
	// ErrLiveReceipt means a live.publish answer was missing or did not match the
	// batch. The Hub may or may not have applied it, so the request must be replayed.
	ErrLiveReceipt = errors.New("live_receipt_mismatch")
)

const Version = 1

type Runtime struct {
	DeviceID   string `json:"deviceId"`
	ID         string `json:"runtimeId"`
	Generation int64  `json:"generation"`
	MachineID  string `json:"machineId"`
}

type Copy struct {
	ID             string `json:"copyId"`
	DeviceID       string `json:"deviceId"`
	HomeID         string `json:"homeId"`
	FileInstanceID string `json:"fileInstanceId"`
	NativeKey      string `json:"nativeKey"`
	LineageID      string `json:"lineageId"`
}

type NativeCut struct {
	Offset         int64  `json:"offset"`
	Records        int64  `json:"recordCount"`
	Hash           string `json:"chainHash"`
	AdapterVersion string `json:"adapterVersion"`
}

type Claim struct {
	LeaseID string  `json:"leaseId"`
	Epoch   int64   `json:"epoch"`
	Runtime Runtime `json:"runtime"`
	CopyID  string  `json:"copyId"`
}

type Lease struct {
	Claim
	Mode      string    `json:"mode"`
	Base      Head      `json:"base"`
	ExpiresAt time.Time `json:"expiresAt"`
	RunID     string    `json:"runId,omitempty"`
}

type Reservation struct {
	ID           string    `json:"id"`
	RunID        string    `json:"runId"`
	Runtime      Runtime   `json:"runtime"`
	CopyID       string    `json:"copyId"`
	ExpectedHead Head      `json:"expectedHead"`
	CheckpointID string    `json:"checkpointId,omitempty"`
	Observed     *Claim    `json:"observed,omitempty"`
	ExpiresAt    time.Time `json:"expiresAt"`
}

type RunWorktree struct {
	Bound          bool      `json:"bound,omitempty"`
	RepositoryPath string    `json:"repositoryPath,omitempty"`
	DiscardUntil   time.Time `json:"discardUntil,omitempty"`
	Path           string    `json:"path"`
	CheckpointID   string    `json:"checkpointId"`
	Status         string    `json:"status"`
}
type Run struct {
	AbortAttempt           int                       `json:"abortAttempt,omitempty"`
	AbortIntegration       string                    `json:"abortIntegration,omitempty"`
	AbortMessage           string                    `json:"abortMessage,omitempty"`
	CodeCheckpointID       string                    `json:"codeCheckpointId,omitempty"`
	RequestedWorkspacePath string                    `json:"requestedWorkspacePath,omitempty"`
	WorkspaceID            string                    `json:"workspaceId,omitempty"`
	WorkspaceMode          string                    `json:"workspaceMode,omitempty"`
	SourceRunID            string                    `json:"sourceRunId,omitempty"`
	Integration            *sessions.CodeIntegration `json:"integration,omitempty"`
	CreateWorkspace        bool                      `json:"createWorkspace,omitempty"`
	WorkspacePath          string                    `json:"workspacePath,omitempty"`
	RestoreCheckpointID    string                    `json:"restoreCheckpointId,omitempty"`
	PreparationAttempt     int                       `json:"preparationAttempt,omitempty"`
	Worktree               *RunWorktree              `json:"worktree,omitempty"`
	ID                     string                    `json:"id"`
	Runtime                Runtime                   `json:"runtime"`
	CopyID                 string                    `json:"copyId"`
	Epoch                  int64                     `json:"epoch"`
	State                  string                    `json:"state"`
	SessionAcquired        string                    `json:"sessionAcquired"`
	ProcessHandle          string                    `json:"processHandle,omitempty"`
	RecoveryConfirmed      bool                      `json:"recoveryConfirmed,omitempty"`
	Failure                *StartFailure             `json:"failure,omitempty"`
	Evidence               *Evidence                 `json:"evidence,omitempty"`
	// Origin marks who owns preparation of a pending start. Hub-requested
	// starts are prepared by the Runner's managed-start path; a legacy transfer
	// target stays with the transfer workflow.
	Origin string `json:"origin,omitempty"`
	// TransportPolicy is the session policy frozen when this Run was reserved.
	// A Run never changes policy mid-flight; a connect-only Run leaves the Hub
	// history where it was.
	TransportPolicy string `json:"transportPolicy,omitempty"`
}

type StartFailure struct {
	Reason          string `json:"reason"`
	ProcessState    string `json:"processState"`
	SessionAcquired string `json:"sessionAcquired"`
	Message         string `json:"message,omitempty"`
}

type Evidence struct {
	ExitError       string  `json:"exitError,omitempty"`
	ID              string  `json:"id"`
	RunID           string  `json:"runId"`
	EpochAtStop     int64   `json:"epochAtStop"`
	Supervisor      string  `json:"supervisor"`
	InputClosed     bool    `json:"inputClosed"`
	ActiveProcesses *uint32 `json:"activeProcesses"`
	FinalHistory    Head    `json:"finalHistory"`
	CheckpointID    string  `json:"checkpointId,omitempty"`
	// HistoryUnsynced records that a connect-only Run deliberately uploaded no
	// native history. FinalHistory then names the Hub head at stop, not the local
	// final head, and no checkpoint may be attached. Such evidence never satisfies
	// handoff, restore or recoverability.
	HistoryUnsynced bool `json:"historyUnsynced,omitempty"`
	// Imported cursors are not record-chain proofs and never enter Head.
	LegacyCursor *sessions.HistoryCursor `json:"legacyCursor,omitempty"`
}

type Checkpoint struct {
	Workspace      *sessions.WorkspaceCheckpoint `json:"workspace,omitempty"`
	SavedAt        time.Time                     `json:"savedAt,omitempty"`
	ID             string                        `json:"id"`
	NativeCut      NativeCut                     `json:"nativeCut"`
	CoversThrough  Head                          `json:"coversThrough"`
	Manifest       string                        `json:"manifest"`
	Objects        []string                      `json:"objects"`
	Recoverability string                        `json:"recoverability"`
	CaptureMode    string                        `json:"captureMode"`
	Claim          Claim                         `json:"claim"`
	Archived       bool                          `json:"archived"`
	// Code is the optional code-checkpoint binding. Nil means the checkpoint has no code
	// evidence and is handled exactly as before.
	Code *CodeBinding `json:"code,omitempty"`
	// StoredRecoverability keeps the label as it was stored, when a read demoted a legacy verified
	// label that no trusted proof backs. It is audit provenance and is never used for authority.
	StoredRecoverability string `json:"storedRecoverability,omitempty"`
}

// CodeBinding ties a checkpoint to a code snapshot. Its digests name CAS objects, and
// the verifier checks that they agree with each other and with the checkpoint.
type CodeBinding struct {
	// SnapshotSHA and TreeSHA are git object IDs of the parentless snapshot and its tree.
	SnapshotSHA string `json:"snapshotSha"`
	TreeSHA     string `json:"treeSha"`
	// Kind is "git" (empty for legacy bindings) or "directory". A directory
	// snapshot restores into an empty plain directory, not a Git worktree.
	Kind string `json:"kind,omitempty"`
	// ManifestSHA256 is the CAS digest of the code manifest. BundleSHA256 is the CAS digest
	// of the git bundle that holds the snapshot.
	ManifestSHA256 string `json:"manifestSha256"`
	BundleSHA256   string `json:"bundleSha256"`
	// SourceHEAD is provenance only. The snapshot does not contain its history.
	SourceHEAD     string `json:"sourceHead,omitempty"`
	AdapterVersion string `json:"adapterVersion"`
	ExcludeRules   string `json:"excludeRules"`
	// CheckpointID must equal the checkpoint it is attached to.
	CheckpointID string `json:"checkpointId"`
}

// Parent kinds distinguish a checkpoint branch from a cross-agent handoff.
// Legacy rows have no Kind and read back as a checkpoint branch (fork).
const (
	ParentKindFork    = "fork"
	ParentKindHandoff = "handoff"
)

type Parent struct {
	Kind         string `json:"kind,omitempty"`
	LineageID    string `json:"lineageId"`
	CheckpointID string `json:"checkpointId"`
	Head         Head   `json:"head"`
}

// IsFork reports whether this parent link is a checkpoint branch. A missing
// Kind is legacy fork data; every non-handoff kind keeps fork semantics.
func (p *Parent) IsFork() bool { return p != nil && p.Kind != ParentKindHandoff }

// UnmarshalJSON gives legacy rows that predate Kind the fork default on every
// read, without a storage migration.
func (p *Parent) UnmarshalJSON(data []byte) error {
	type plain Parent
	var v plain
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	if v.Kind == "" {
		v.Kind = ParentKindFork
	}
	*p = Parent(v)
	return nil
}

// CheckpointRequest is an explicit administrator save. It carries the device
// that should capture; an empty DeviceID lets any observing Runner answer.
// The request expires so a dead Runner cannot pin the UI in "saving" forever.
type CheckpointRequest struct {
	Stage     string    `json:"stage,omitempty"`
	Detail    string    `json:"detail,omitempty"`
	ID        string    `json:"id"`
	DeviceID  string    `json:"deviceId,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

// SyncRequest is an explicit on-demand sync request (manual refresh or
// one-shot import). Like CheckpointRequest, it expires so a dead Runner cannot
// pin the UI in "syncing" forever.
type SyncRequest struct {
	ID          string    `json:"id"`
	DeviceID    string    `json:"deviceId,omitempty"`
	CandidateID string    `json:"candidateId,omitempty"`
	Stage       string    `json:"stage,omitempty"`
	Detail      string    `json:"detail,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
}

type State struct {
	Branch            *CheckpointBranch `json:"branch,omitempty"`
	ProjectID         string            `json:"projectId,omitempty"`
	WorkspaceBindings map[string]string `json:"workspaceBindings,omitempty"`
	DeviceCopies      map[string]string `json:"deviceCopies,omitempty"`
	DeviceWorkspaces  map[string]string `json:"deviceWorkspaces,omitempty"`
	// SnapshotConsent records an explicit operator approval to upload a
	// non-managed directory as a checkpoint snapshot. Keys come from
	// snapshotConsentKey(device, path).
	SnapshotConsent map[string]bool       `json:"snapshotConsent,omitempty"`
	CheckpointSync  *CheckpointRequest    `json:"checkpointSync,omitempty"`
	ID              string                `json:"lineageId"`
	RepoKey         string                `json:"repoKey"`
	Title           string                `json:"title,omitempty"`
	Agent           string                `json:"agent,omitempty"`
	UpdatedAt       time.Time             `json:"updatedAt,omitempty"`
	Epoch           int64                 `json:"epoch"`
	HistoryHead     Head                  `json:"historyHead"`
	Lease           *Lease                `json:"lease,omitempty"`
	IssuedClaims    map[string]Claim      `json:"issuedClaims"`
	Reservation     *Reservation          `json:"reservation,omitempty"`
	Runs            map[string]Run        `json:"runs"`
	Checkpoints     map[string]Checkpoint `json:"checkpoints"`
	// Restorable and RestorableCheckpoint are derived attempt hints. A checkpoint is restorable when
	// its label is partial or verified, it is unarchived, and it covers HistoryHead exactly. They let
	// a user try a restore or start, but they prove nothing: the attempt is re-checked against the
	// native manifest, CAS, code, lease, epoch, runtime and copy before execution. PutState never
	// stores them, and a client-supplied value is overwritten on every resolved read.
	Restorable           bool   `json:"restorable"`
	RestorableCheckpoint string `json:"restorableCheckpoint,omitempty"`
	// RecoverableCheckpoint and Recoverable are derived display hints for snapshot readiness backed
	// by accepted evidence on some current target. They are recomputed from accepted evidence on
	// every resolved read and are never stored by PutState, so a stale or client-supplied value cannot
	// become authority.
	RecoverableCheckpoint string `json:"recoverableCheckpoint,omitempty"`
	Recoverable           bool   `json:"recoverable"`
	// Recovery maps checkpoint IDs to derived display status. Like the fields above, it is a
	// hint, not authority, and PutState never stores it. Authority lives only in the unexported
	// recoveryProofs set, which encoding/json cannot read or write.
	Recovery          map[string]RecoveryStatus `json:"recovery,omitempty"`
	recoveryProofs    RecoveryProofSet
	Parent            *Parent                `json:"parent,omitempty"`
	HistoryGap        bool                   `json:"historyGap"`
	Open              bool                   `json:"open"`
	CurrentRun        string                 `json:"currentRun,omitempty"`
	CheckpointRequest *CheckpointRequest     `json:"checkpointRequest,omitempty"`
	SyncRequest       *SyncRequest           `json:"syncRequest,omitempty"`
	Inputs            []sessions.QueuedInput `json:"inputs,omitempty"`
	InputVersion      int64                  `json:"inputLockVersion,omitempty"`
	InputHolder       string                 `json:"inputHolder,omitempty"`

	// MaintenanceDeviceID survives lease expiry and runtime replacement. Only
	// successful managed activation transfers an established responsibility.
	MaintenanceDeviceID string `json:"maintenanceDeviceId,omitempty"`

	// TransportPolicy selects what this lineage may upload. Empty means "sync",
	// the historical behaviour. "connect-only" limits the session to live remote
	// control: no history, projection, delta, dependency or checkpoint uploads.
	// An active Run keeps the policy it was reserved with.
	TransportPolicy          string     `json:"transportPolicy,omitempty"`
	TransportPolicyVersion   int        `json:"transportPolicyVersion,omitempty"`
	TransportPolicyUpdatedAt *time.Time `json:"transportPolicyUpdatedAt,omitempty"`
}

// Listening is a Runner-discovered native session. Discovery never imports it:
// selected means the session is bound to a lineage. It is not a second session
// model; the lineage stays the source of truth once selected.
type Listening struct {
	ID            string    `json:"id"`
	CopyID        string    `json:"copyId,omitempty"`
	DeviceID      string    `json:"deviceId"`
	LineageID     string    `json:"lineageId,omitempty"`
	NativeKey     string    `json:"nativeKey"`
	RepoKey       string    `json:"repoKey"`
	Title         string    `json:"title"`
	Agent         string    `json:"agent"`
	CWD           string    `json:"cwd"`
	Selected      bool      `json:"selected"`
	Present       bool      `json:"present"`
	SyncedRecords int64     `json:"syncedRecords"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

// SessionView is the Hub view of one logical session: a lineage plus its
// physical copies. A pending Run is the start intent; there is no separate
// order record.
type SessionView struct {
	Branches  []CheckpointBranchView  `json:"branches,omitempty"`
	ID        string                  `json:"id"`
	Title     string                  `json:"title"`
	Agent     string                  `json:"agent"`
	RepoKey   string                  `json:"repoKey"`
	Workspace *sessions.RepoWorkspace `json:"workspace,omitempty"`
	UpdatedAt time.Time               `json:"updatedAt"`
	State     State                   `json:"state"`
	Copies    []Copy                  `json:"copies"`
}

type Inventory struct {
	Candidates []Listening `json:"candidates"`
	AutoListen bool        `json:"autoListen,omitempty"`
}

// Caller is constructed by the authenticated transport, never decoded from a
// request. Repo grants are exact stable identities, with "*" as full access.
type Caller struct {
	Principal string
	DeviceID  string
	Admin     bool
	Repos     []string
}

type Request struct {
	Integration         *sessions.CodeIntegration `json:"integration,omitempty"`
	WorkspacePath       string                    `json:"workspacePath,omitempty"`
	Worktree            *RunWorktree              `json:"worktree,omitempty"`
	Stage               string                    `json:"stage,omitempty"`
	Detail              string                    `json:"detail,omitempty"`
	Version             int                       `json:"version"`
	Action              string                    `json:"action"`
	RequestID           string                    `json:"requestId"`
	RequestHash         string                    `json:"requestHash,omitempty"`
	LineageID           string                    `json:"lineageId,omitempty"`
	RepoKey             string                    `json:"repoKey,omitempty"`
	Runtime             Runtime                   `json:"runtime"`
	Replace             bool                      `json:"replace,omitempty"`
	Replacement         *RuntimeReplacement       `json:"replacement,omitempty"`
	Copy                Copy                      `json:"copy"`
	Claim               Claim                     `json:"claim"`
	Base                Head                      `json:"base"`
	LocalHead           Head                      `json:"localHead"`
	ExpectedHead        Head                      `json:"expectedHead"`
	ResultingHead       Head                      `json:"resultingHead"`
	Lines               []string                  `json:"lines,omitempty"`
	BatchID             string                    `json:"batchId,omitempty"`
	WantLease           bool                      `json:"wantLease,omitempty"`
	RunID               string                    `json:"runId,omitempty"`
	ReservationID       string                    `json:"reservationId,omitempty"`
	CheckpointID        string                    `json:"checkpointId,omitempty"`
	SessionAcquired     string                    `json:"sessionAcquired,omitempty"`
	ProcessHandle       string                    `json:"processHandle,omitempty"`
	RecoveryConfirmed   bool                      `json:"recoveryConfirmed,omitempty"`
	Failure             *StartFailure             `json:"failure,omitempty"`
	Evidence            *Evidence                 `json:"evidence,omitempty"`
	Checkpoint          *Checkpoint               `json:"checkpoint,omitempty"`
	CheckpointRequestID string                    `json:"checkpointRequestId,omitempty"`
	SyncRequestID       string                    `json:"syncRequestId,omitempty"`
	ForkID              string                    `json:"forkId,omitempty"`
	ForkCopyID          string                    `json:"forkCopyId,omitempty"`
	HistoryGap          bool                      `json:"historyGap,omitempty"`
	Live                *LivePublish              `json:"live,omitempty"`
	Diagnostic          *LiveStatusReport         `json:"diagnostic,omitempty"`
	// TransportPolicy is the requested session policy for "session.policy".
	TransportPolicy string `json:"transportPolicy,omitempty"`
}

type RuntimeReplacementImpact struct {
	LineageID string   `json:"lineageId"`
	RepoKey   string   `json:"repoKey"`
	Title     string   `json:"title"`
	RunIDs    []string `json:"runIds"`
}

type RuntimeReplacement struct {
	ID         string                     `json:"id"`
	OldRuntime Runtime                    `json:"oldRuntime"`
	NewRuntime Runtime                    `json:"newRuntime"`
	ExpiresAt  time.Time                  `json:"expiresAt"`
	UsedAt     *time.Time                 `json:"usedAt,omitempty"`
	Affected   []RuntimeReplacementImpact `json:"affected"`
}

type Result struct {
	Replacement *RuntimeReplacement `json:"replacement,omitempty"`
	Event       *sessions.HubEvent  `json:"event,omitempty"`
	State       *State              `json:"state,omitempty"`
	Runtime     *Runtime            `json:"runtime,omitempty"`
	Copy        *Copy               `json:"copy,omitempty"`
	Content     string              `json:"content,omitempty"`
	Authority   string              `json:"authority,omitempty"`
	Archived    bool                `json:"archived,omitempty"`
	Live        *LiveReceipt        `json:"live,omitempty"`
	Diagnostic  *LiveStatusRecord   `json:"diagnostic,omitempty"`
}

type Receipt struct {
	Hash   string `json:"hash"`
	Result Result `json:"result"`
	// Summary is set for the bounded receipts of high-frequency content
	// actions. Those actions commit many times per minute and their Result.State
	// snapshot duplicates the lineage row, so only the idempotency facts and the
	// small result fields are retained. A nil Summary is the historical full
	// receipt and is replayed exactly.
	Summary *ReceiptSummary `json:"summary,omitempty"`
}

// ReceiptSummary is the bounded idempotency record stored for a high-frequency
// content action. It keeps the protocol version of the request, the lineage and
// the canonical head the first commit produced, plus the small fields of Result
// (event, live authority, ...). Result.State itself is intentionally omitted and
// rebuilt from the current committed lineage row when a retry is answered.
//
// A summary never grants authority: every replay still re-checks runtime
// fencing, repository scope and the current state.
type ReceiptSummary struct {
	Version int    `json:"version"`
	StateID string `json:"stateId,omitempty"`
	Head    Head   `json:"head"`
	Result  Result `json:"result"`
}

// MarshalJSON stores a summary receipt as a compact object instead of writing
// the zero Result shape beside it.
func (r Receipt) MarshalJSON() ([]byte, error) {
	if r.Summary == nil {
		type full Receipt
		return json.Marshal(full(r))
	}
	type bounded struct {
		Hash    string         `json:"hash"`
		Summary ReceiptSummary `json:"summary"`
	}
	return json.Marshal(bounded{Hash: r.Hash, Summary: *r.Summary})
}

// summaryResult rebuilds the replay result of a summarized receipt against one
// committed state read in the same transaction. The first commit's canonical
// head is restored so a caller's ACK validation is not defeated by canonical
// history that moved on after the original answer was lost.
func (r Receipt) summaryResult(state State) Result {
	if r.Summary == nil {
		return r.Result
	}
	out := r.Summary.Result
	snapshot := state
	if r.Summary.StateID != "" && snapshot.ID == "" {
		snapshot.ID = r.Summary.StateID
	}
	if r.Summary.Head.Valid() {
		snapshot.HistoryHead = r.Summary.Head
	}
	out.State = &snapshot
	return out
}

type HistoryPage struct {
	From    Head     `json:"from"`
	Through Head     `json:"through"`
	Head    Head     `json:"head"`
	Lines   []string `json:"lines"`
}

type Snapshot struct {
	Replacements []RuntimeReplacement `json:"replacements"`
	Runtime      Runtime              `json:"runtime"`
	States       []State              `json:"states"`
	Copies       []Copy               `json:"copies"`
	// Capabilities names optional protocol behavior this Hub accepts. A name that
	// is absent means the Hub does not accept that behavior.
	Capabilities []string `json:"capabilities,omitempty"`
}

// WorkspaceTx is the workspace catalogue slice of a protocol transaction.
type WorkspaceTx interface {
	WorkspaceCatalog() (WorkspaceCatalog, error)
	PutWorkspaceCatalog(WorkspaceCatalog) error
}

// RuntimeTx is the runtime, replacement and listening slice.
type RuntimeTx interface {
	Runtime(string) (Runtime, error)
	PutRuntime(Runtime) error
	Replacement(string) (RuntimeReplacement, error)
	Replacements(device string, after time.Time) ([]RuntimeReplacement, error)
	PutReplacement(RuntimeReplacement) error
	// Listening returns typed Runner discovery rows. An empty device returns all.
	Listening(string) ([]Listening, error)
	PutListening(Listening) error
}

// StateTx is the lineage state slice.
type StateTx interface {
	State(string) (State, error)
	PutState(State) error
	// DeleteState removes a lineage and every protocol row it owns. Callers
	// must first prove that no live, pending, unknown or child session depends
	// on it.
	DeleteState(string) error
	States() ([]State, error)
}

// CopyTx is the native-copy slice.
type CopyTx interface {
	Copy(string) (Copy, error)
	PutCopy(Copy) error
	Copies() ([]Copy, error)
}

// ReceiptTx is the idempotency receipt slice.
type ReceiptTx interface {
	Receipt(string, string, string) (Receipt, error)
	PutReceipt(string, string, string, Receipt) error
}

// HistoryTx is the canonical history chain slice.
type HistoryTx interface {
	HeadAt(string, int64) (Head, error)
	History(string, int64, int) ([]string, error)
	Append(string, Head, []string) (*sessions.HubEvent, error)
	ForkHistory(string, string, Head) error
	// Pin checks object ownership in the same transaction and retains the CAS
	// references. A missing closure fails the entire checkpoint/fork operation.
	Pin(State, Copy, Checkpoint) error
	UnpinWorkspace(State, Checkpoint) error
}

// LiveTx is the projection/delta slice. It never reads or writes the canonical
// HistoryHead.
type LiveTx interface {
	LiveStatus(lineage string) (LiveStatusRecord, error)
	PutLiveStatus(LiveStatusRecord) error
	LiveHead(lineage, copy, kind string) (LiveHead, error)
	PutLiveHead(LiveHead) error
	// LiveBatch returns the durable receipt of an accepted live batch by its ID.
	LiveBatch(lineage, kind, batch string) (Receipt, error)
	PutLiveBatch(lineage, kind, batch string, r Receipt) error
	// AppendLive stores accepted live items in acceptance order.
	AppendLive(lineage string, items []LiveItem) error
	// LiveItems returns up to limit items with Seq greater than after.
	LiveItems(lineage, kind string, after int64, limit int) ([]LiveItem, error)
	// SearchLive returns projection items whose message text contains query,
	// newest first. Delta items carry no searchable text.
	SearchLive(lineage, query string, limit int) ([]LiveItem, error)
	// ObjectOwned reports whether the CAS object is referenced by this copy's
	// device session inside the lineage repository. An empty kind matches any
	// kind; a negative size skips the size check.
	ObjectOwned(state State, copy Copy, sha string, size int64, kind string) (bool, error)
	// PinLive retains the CAS objects an accepted live batch names, in the same
	// transaction as the batch. Its rows block object deletion while the batch exists.
	PinLive(state State, kind, batch string, shas []string) error
}

// StateRuntimeTx is the slice expiry needs: lineage state plus runtime fences.
type StateRuntimeTx interface {
	StateTx
	RuntimeTx
}

// RuntimeReader is the narrow runtime view the expiry fence reads. It lets a
// pure read transaction apply the same clock/runtime fences as a write without
// being able to persist them.
type RuntimeReader interface {
	Runtime(string) (Runtime, error)
}

// ReadTransaction is the read-only view of the protocol aggregates. A pure read
// path (snapshot, session list, history page, live projection, execution view)
// takes one of these on the reader pool, so it never contends for the global
// writer lock. No method here can persist the effects of Expire: a read samples
// the clock/runtime fences in memory only, and a later write transaction applies
// them authoritatively.
type ReadTransaction interface {
	WorkspaceCatalog() (WorkspaceCatalog, error)
	Runtime(string) (Runtime, error)
	Replacements(device string, after time.Time) ([]RuntimeReplacement, error)
	Listening(string) ([]Listening, error)
	State(string) (State, error)
	States() ([]State, error)
	Copy(string) (Copy, error)
	Copies() ([]Copy, error)
	Receipt(string, string, string) (Receipt, error)
	HeadAt(string, int64) (Head, error)
	History(string, int64, int) ([]string, error)
	LiveStatus(string) (LiveStatusRecord, error)
	LiveHead(lineage, copy, kind string) (LiveHead, error)
	LiveBatch(lineage, kind, batch string) (Receipt, error)
	LiveItems(lineage, kind string, after int64, limit int) ([]LiveItem, error)
	SearchLive(lineage, query string, limit int) ([]LiveItem, error)
}

// Transaction is the composite used by cross-aggregate protocol actions.
// Single-aggregate helpers take the narrow interface they actually use.
type Transaction interface {
	WorkspaceTx
	RuntimeTx
	StateTx
	CopyTx
	ReceiptTx
	HistoryTx
	LiveTx
}

type Store interface {
	ProtocolTransaction(context.Context, func(Transaction) error) error
}

// ReadStore is the optional read-pool extension of Store. A Store that
// implements it lets Service run pure reads on a multi-connection read pool; a
// legacy Store (usually a test double) automatically falls back to
// ProtocolTransaction. The fallback is still correct but shares the writer.
type ReadStore interface {
	ProtocolReadTransaction(context.Context, func(ReadTransaction) error) error
}

// CheckpointVerifier is an adapter-backed trust boundary. It must verify the
// manifest closure AND that nativeCut maps to coversThrough, and reject live
// snapshots unless the adapter provides a consistency contract. Nil disables
// verified checkpoints, rather than trusting a caller's "verified" string.
type CheckpointVerifier func(context.Context, Copy, Checkpoint) error
