package native

import "agentrepo/internal/model"

// The canonical definitions live in internal/model. These aliases keep the
// native readers and their tests on the shared domain vocabulary while the
// packages are migrated; new code should use model directly.
type Warning = model.Warning
type WarningKind = model.WarningKind
type WarningDetail = model.WarningDetail
type Message = model.Message

const (
	Corrupt          = model.Corrupt
	Truncated        = model.Truncated
	Unsupported      = model.Unsupported
	Oversized        = model.Oversized
	InvalidID        = model.InvalidID
	UnsupportedAgent = model.UnsupportedAgent
)
