package agentstate

import (
	"context"
	"encoding/json"
	"io"
	"time"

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

type RestorePreparation struct {
	Options     map[string]RewriteOptions
	Order       []string // dependencies first, main transcript last
	TargetRoots []string // additional adapter-owned namespaces below the home
}

// Engine binds the explicitly selected native state implementations.
type Engine struct{ adapters map[string]Adapter }

func New(adapters ...Adapter) *Engine {
	e := &Engine{adapters: make(map[string]Adapter, len(adapters))}
	for _, a := range adapters {
		if a == nil {
			panic("nil state adapter")
		}
		if _, ok := e.adapters[a.Name()]; ok {
			panic("duplicate state adapter")
		}
		e.adapters[a.Name()] = a
	}
	return e
}

func (e *Engine) For(agent string) (Adapter, bool) { a, ok := e.adapters[agent]; return a, ok }
