package sessions

import kernel "agentrepo/internal/kernel"

type WarningKind = kernel.WarningKind
type Warning = kernel.Warning
type WarningDetail = kernel.WarningDetail

const (
	Corrupt          = kernel.Corrupt
	Truncated        = kernel.Truncated
	Unsupported      = kernel.Unsupported
	Oversized        = kernel.Oversized
	InvalidID        = kernel.InvalidID
	UnsupportedAgent = kernel.UnsupportedAgent
)
