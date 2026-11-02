package sessions

// WarningKind is the stable, machine-readable category of a non-fatal problem
// found in a native transcript.
//
// Scanning and history share this vocabulary: the catalog, the history reader
// and the web API all classify the same way, so a user sees the same wording
// for the same condition no matter which surface discovered it. The concrete
// strings are part of the API (see the warningDetails field) and must not be
// renamed casually.
type WarningKind string

const (
	// Corrupt marks malformed JSON or a record whose shape cannot be
	// interpreted at all.
	Corrupt WarningKind = "corrupt"
	// Truncated marks a newline-terminated record whose JSON was cut short,
	// typically by a native writer that died mid-append. An unterminated final
	// line is treated as an in-progress write and is intentionally silent.
	Truncated WarningKind = "truncated"
	// Unsupported marks a syntactically valid record, event or content block
	// that this release does not know how to display. It is kept separate from
	// Corrupt so users can tell "newer Agent format" from "broken file".
	Unsupported WarningKind = "unsupported"
	// Oversized marks a single record larger than the read window. It is
	// skipped so paging always makes progress.
	Oversized WarningKind = "oversized"
	// InvalidID marks a transcript whose native session ID is not a UUID. Such
	// a session cannot be resumed or addressed stably, so it is not listed.
	InvalidID WarningKind = "invalid_id"
	// UnsupportedAgent marks a configured native home whose Agent has no
	// adapter in this release.
	UnsupportedAgent WarningKind = "unsupported_agent"
)

// Warning is one non-fatal problem discovered in native data. Detail is the
// stable Chinese message users read; Subject identifies what triggered an
// Unsupported warning (a record type, event type or content block) so
// aggregation can list distinct subjects once instead of repeating the full
// sentence per line. Limit carries the window size for Oversized.
type Warning struct {
	Kind    WarningKind
	Detail  string
	Subject string
	Limit   string
}

func (w Warning) String() string { return w.Detail }

// WarningDetail is the machine-readable form exposed through the HTTP API. The
// message mirrors the human-facing warning string.
type WarningDetail struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
}
