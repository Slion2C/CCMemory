package agentstate

import (
	"context"
	"encoding/json"
	"io"
	"time"

	command "agentrepo/internal/agents/command"
	sessions "agentrepo/internal/sessions"
)

// SourceFile is one native file selected for a state package. Adapters produce
// it; the engine owns hashing, transport and the manifest.
type SourceFile struct {
	NativePath string
	Logical    string // slash-separated path below the Agent home
	Kind       string
	Size       int64
	ModTime    time.Time
	SessionID  string          // optional per-file identity for inherited native history
	AgentData  json.RawMessage // adapter-owned export metadata captured with this file
}

// Layout is an adapter's resolution of one session inside its native home.
type Layout struct {
	Home       string
	MainFile   string
	SessionID  string
	ProjectDir string // Claude: encoded cwd; agents without projects leave it empty
	SessionDir string // companions root, empty when the agent has none
	// AttachmentsEnabled is set by the engine before Collect when the engine
	// owns the v2 attachment closure. An adapter must then defer structured
	// local-reference blocking to the engine's discovery pass instead of
	// blocking inside Collect. The zero value keeps the v1 default-deny audit.
	AttachmentsEnabled bool
}

// RecordInfo is the Agent-neutral identity carried by one native record.
type RecordInfo struct {
	SessionID string
	CWD       string
	Version   string
}

// Scan is what one transcript pass learned about a single file.
type Scan struct {
	Records      int
	CWDs         map[string]int
	Version      Version
	HaveVersion  bool
	Malformed    int
	Unterminated bool
}

// AuthStatus is the Agent-neutral result of a readiness probe.
type AuthStatus struct {
	Ready  bool
	Method string
	Detail string
}

// SessionIDValidator is an optional interface implemented by an Adapter whose
// native session IDs use a safe non-UUID format.
type SessionIDValidator = sessions.SessionIDValidator

// Adapter owns every native-format detail. The engine owns the manifest, CAS
// transport, two-phase planning and atomic writes, so adding an Agent means
// implementing this interface, not branching in the engine.
//
// Adapters never write to the source; the engine enforces symlink rejection,
// credential exclusion, path containment and atomic replacement.
type Adapter interface {
	Name() string
	VersionRange() (min Version, max Version)

	// Layout validates the session's native location and returns it.
	Layout(session sessions.Session) (Layout, error)
	// Collect returns every file of the package plus the names of credential
	// files it deliberately omitted.
	Collect(layout Layout) (files []SourceFile, skipped []string, err error)
	// MainKind is the kind of the one file that makes a package resumable.
	// Applying must write it last.
	MainKind() string
	// RecordInfo parses the identity fields of one JSONL record.
	RecordInfo(payload []byte) (RecordInfo, error)
	// SourceCWD picks the canonical source working directory after scanning.
	SourceCWD(scans map[string]Scan, layout Layout, sourceOS string) (string, error)
	// EncodeData renders the adapter-owned, versioned manifest extension.
	// Return nil when the Agent needs none. The engine compacts the result, so
	// implementations need not emit canonical bytes themselves.
	EncodeData(ctx context.Context, session sessions.Session, layout Layout, files []SourceFile) (json.RawMessage, error)

	// ValidateManifest checks the adapter-specific invariants of a manifest.
	ValidateManifest(m Manifest) error
	// ValidateFile checks one file's logical path and kind placement.
	ValidateFile(m Manifest, f File) error
	// FileKinds lists the kinds this adapter may emit.
	FileKinds() map[string]bool
	// ValidateData checks the adapter-owned manifest extension.
	ValidateData(raw json.RawMessage) error
	// ValidateTarget checks native identity collisions beyond the destination
	// filename. It is read-only and is repeated immediately before applying.
	ValidateTarget(m Manifest, target Target) error

	// TargetRoot is the directory under the target home that receives the
	// package. PlanRestore rejects destinations outside it.
	TargetRoot(home, targetCWD string) (string, error)
	// TargetRel maps one logical path to its target path below the home.
	TargetRel(m Manifest, logical, targetCWD string) (string, error)
	// Transforms reports whether a file is rewritten for the target cwd.
	Transforms(kind string) bool
	// Rewrite streams one transformable file to dst.
	Rewrite(ctx context.Context, dst io.Writer, src io.Reader, opts RewriteOptions) (RewriteStats, error)

	// CLI is the executable descriptor the readiness probes resolve.
	CLI() command.CLI
	// ResolveHome returns the Agent's config home, applying an explicit override.
	ResolveHome(explicit string) (string, error)
	// ProbeEnv returns base with the Agent's config-home variable set.
	ProbeEnv(base []string, home string) []string
	// VersionArgs and AuthArgs are the bounded readiness probes.
	VersionArgs() []string
	AuthArgs() []string
	// ParseVersion and ParseAuth interpret the probe output.
	ParseVersion(text string) (Version, bool)
	ParseAuth(text string) (AuthStatus, error)
}

// PackageRestorer prepares file-specific rewrites and dependency order after
// all staged objects have been verified. Simple adapters need not implement it.
type PackageRestorer interface {
	PrepareRestore(m Manifest, staged Staged, target Target) (RestorePreparation, error)
}

// VersionProbeTimer optionally overrides the readiness-probe deadline for the
// version command. An Agent whose CLI pays a large cold start (OpenCode starts
// a bundled runtime) keeps the probe bounded but larger than the default.
type VersionProbeTimer interface{ VersionProbeTimeout() time.Duration }

// AuthProbeTimer optionally overrides the readiness-probe deadline for the auth
// command. Each probe is timed independently.
type AuthProbeTimer interface{ AuthProbeTimeout() time.Duration }

// OpaquePackageAdapter is implemented by an Adapter whose native session
// state is one opaque payload instead of transcript files. The engine stores
// and stages that payload; the adapter captures it from and applies it to
// the native store.
type OpaquePackageAdapter interface {
	// ExportPackage serializes the session and uploads every object it
	// needs, returning the manifest the engine publishes. It must not modify
	// the native store. The manifest must satisfy ValidateManifest.
	ExportPackage(ctx context.Context, session sessions.Session, upload UploadFunc) (ExportResult, error)
	// RestorePackage applies the staged payload to target. The engine has
	// already validated the manifest, target OS, CLI version, auth and cwd;
	// the adapter must still verify every staged object hash it reads and
	// must not write outside target.Home.
	RestorePackage(ctx context.Context, staged Staged, target Target) error
}

// AttachmentDiscoverer is optional. An adapter implements it to recognise the
// known structured local image/audio reference shapes of its native format.
// Discovery must fail closed on any local reference shape it does not fully
// support; returning no error means every structured local reference in the
// collected transcripts is declared in the returned list.
type AttachmentDiscoverer interface {
	DiscoverAttachments(ctx context.Context, layout Layout, files []SourceFile) ([]AttachmentRefSource, error)
}

// AttachmentSourceCWD is optional. The engine calls it instead of SourceCWD
// when the v2 attachment closure was discovered for this export. The adapter
// must resolve the source cwd without applying its default-deny attachment
// audit; the declared references are supplied for verification.
type AttachmentSourceCWD interface {
	SourceCWDWithAttachments(scans map[string]Scan, layout Layout, sourceOS string, refs []AttachmentRefSource) (string, error)
}

// AttachmentRefSource is one discovered, not yet validated native reference.
// Value is the exact source string the rewrite must later match. Transcript is
// the logical path of the record's file and Record is its zero-based physical
// line index.
type AttachmentRefSource struct {
	Transcript string
	Record     int
	Pointer    string
	Value      string
	Kind       string // image or audio
}

// AttachmentRewrite is one declared reference rewrite for a single transcript.
// TargetValue is the absolute native path of the attachment on the target; it
// is empty during export-time verification where no rewrite happens.
type AttachmentRewrite struct {
	Record      int
	Pointer     string
	SourceValue string
	TargetValue string
}

// RestorePreparation is what an adapter supplies before PlanRestore computes
// target hashes.
type RestorePreparation struct {
	Options     map[string]RewriteOptions
	Order       []string // dependencies first, main transcript last
	TargetRoots []string // additional adapter-owned namespaces below the home
}

// Engine binds the explicitly selected native state implementations. The
// attachment policy is fixed at construction: an engine built with New only
// reads and writes v1 manifests and keeps the default-deny audit.
type Engine struct {
	adapters    map[string]Adapter
	attachments attachmentPolicy
}

func New(adapters ...Adapter) *Engine {
	engine, err := NewWithAttachmentPolicy(AttachmentPolicy{Disabled: true}, adapters...)
	if err != nil {
		// A disabled policy cannot fail validation.
		panic("agentstate: " + err.Error())
	}
	return engine
}

// NewWithAttachmentPolicy constructs a v2-capable engine. A zero AttachmentPolicy
// is invalid unless Disabled is set; AllowedRoots must be explicit. The returned
// engine still writes a v1 manifest whenever a package declares no attachments.
func NewWithAttachmentPolicy(policy AttachmentPolicy, adapters ...Adapter) (*Engine, error) {
	resolved, err := resolveAttachmentPolicy(policy)
	if err != nil {
		return nil, err
	}
	e := &Engine{adapters: make(map[string]Adapter, len(adapters)), attachments: resolved}
	for _, a := range adapters {
		if a == nil {
			panic("nil state adapter")
		}
		if _, ok := e.adapters[a.Name()]; ok {
			panic("duplicate state adapter")
		}
		e.adapters[a.Name()] = a
	}
	return e, nil
}

func (e *Engine) For(agent string) (Adapter, bool) { a, ok := e.adapters[agent]; return a, ok }

// AttachmentsEnabled reports whether this engine may read and write v2
// manifests. A disabled engine rejects them explicitly instead of ignoring
// their fields.
func (e *Engine) AttachmentsEnabled() bool { return e.attachments.enabled }

// AttachmentsReadOnly reports whether the engine may only read, stage, plan and
// apply v2 packages. Export is rejected before it touches a source path.
func (e *Engine) AttachmentsReadOnly() bool { return e.attachments.readOnly }

// AttachmentPolicySnapshot returns the resolved limits. Roots are canonical
// absolute paths; no implicit home root ever appears here.
func (e *Engine) AttachmentPolicySnapshot() AttachmentPolicy {
	policy := AttachmentPolicy{Disabled: !e.attachments.enabled, ReadOnly: e.attachments.readOnly}
	policy.AllowedRoots = append([]string(nil), e.attachments.roots...)
	policy.MaxCount = e.attachments.maxCount
	policy.MaxTotalBytes = e.attachments.maxTotalBytes
	policy.MaxFileBytes = e.attachments.maxFileBytes
	policy.MaxDepth = e.attachments.maxDepth
	return policy
}
