// Package agents isolates the native transcript formats of the supported
// Agents from the catalog and web layers.
//
// Every adapter only ever opens native files for reading. It never writes,
// renames or touches the modification time of a transcript.
package agents

import (
	"fmt"
	"sort"
	"strings"
)

// WarningKind classifies a non-fatal problem found while reading native data.
// Keeping the kind explicit is what lets user-facing warnings distinguish a
// valid-but-unsupported record from genuinely corrupt data.
type WarningKind string

const (
	// Unsupported marks a valid native record or content block that this
	// release cannot interpret (for example a newly introduced event type).
	Unsupported WarningKind = "unsupported"
	// Corrupt marks data that cannot be parsed at all (malformed JSON or a
	// structurally broken record).
	Corrupt WarningKind = "corrupt"
)

// Warning is one non-fatal problem discovered in a native transcript.
type Warning struct {
	Kind   WarningKind
	Detail string
}

func (w Warning) String() string { return w.Detail }

// Info is the Agent-neutral identity the catalog needs from one transcript.
type Info struct {
	ID    string
	CWD   string
	Title string
	// Excluded marks a sub-agent conversation that must never be listed.
	Excluded bool
}

// Message is one displayable turn decoded from a native record. History
// paging and rendering build on this shape.
type Message struct {
	Role string `json:"role"`
	Text string `json:"text"`
	Time string `json:"time,omitempty"`
}

// Adapter is the seam between one native transcript format and the catalog.
//
// The catalog owns traversal (including the no-symlink guarantee); adapters
// own everything format-specific: which files are transcripts, where identity
// and titles live, how records decode, and how a session is resumed.
type Adapter interface {
	// Name is the stable Agent identifier used by the API and session keys.
	Name() string
	// RootDir returns the directory below the native home that holds
	// transcripts.
	RootDir(home string) string
	// Match reports whether rel, a slash-separated path below RootDir, is a
	// native session transcript.
	Match(rel string) bool
	// Titles returns optional native display names keyed by native session ID.
	Titles(home string) map[string]string
	// Inspect derives the shared identity from one transcript, reading only a
	// bounded prefix. size is the current file size.
	Inspect(path string, size int64) (Info, []Warning, error)
	// Decode converts one native JSONL record into displayable messages.
	Decode(line []byte) ([]Message, []Warning)
	// ResumeArgs returns the native CLI arguments that resume a session by ID.
	// A new session (empty ID) needs no resume arguments.
	ResumeArgs(id string) []string
}

// registry maps the public Agent identifier to its adapter. Adding an Agent is
// a single entry here; the catalog and UI never branch on the format.
var registry = map[string]Adapter{
	"codex":  codexAdapter{},
	"claude": claudeAdapter{},
}

// For returns the adapter for an Agent identifier.
func For(agent string) (Adapter, bool) {
	a, ok := registry[agent]
	return a, ok
}

// recording collects non-fatal record problems while an adapter inspects one
// transcript, so warnings are aggregated instead of repeated per record.
type recording struct {
	corruptFirst int
	corruptCount int
	unsupported  map[string]int // record type -> first 1-based line
}

func newRecording() *recording {
	return &recording{unsupported: map[string]int{}}
}

func (r *recording) corrupt(line int) {
	r.corruptCount++
	if r.corruptFirst == 0 {
		r.corruptFirst = line
	}
}

func (r *recording) unknown(typ string, line int) {
	if _, seen := r.unsupported[typ]; !seen {
		r.unsupported[typ] = line
	}
}

// warnings renders the aggregated problems, Unsupported before Corrupt. The
// Chinese wording is what users read in the scan-warning panel.
func (r *recording) warnings() []Warning {
	out := []Warning{}
	if len(r.unsupported) > 0 {
		types := make([]string, 0, len(r.unsupported))
		first := 0
		for typ, line := range r.unsupported {
			types = append(types, typ)
			if first == 0 || line < first {
				first = line
			}
		}
		sort.Strings(types)
		out = append(out, Warning{
			Kind: Unsupported,
			Detail: fmt.Sprintf("第 %d 行起出现暂不支持的记录类型（%s），已跳过",
				first, strings.Join(types, "、")),
		})
	}
	if r.corruptCount > 0 {
		out = append(out, Warning{
			Kind:   Corrupt,
			Detail: fmt.Sprintf("第 %d 行的记录已损坏，无法解析（共 %d 条），已跳过", r.corruptFirst, r.corruptCount),
		})
	}
	return out
}
