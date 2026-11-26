package livesync

import (
	"time"

	"agentrepo/internal/sessions/lineage"
)

// ChannelStatus is the durable diagnostic state of one live channel. It is not
// an upload cursor: SourceOffset is the observed source size, HasMore means
// unacknowledged bytes, never Hub page pagination.
type ChannelStatus struct {
	Pending         string     `json:"pending"`
	LastAck         *time.Time `json:"lastAck,omitempty"`
	AckOffset       int64      `json:"ackOffset"`
	SourceOffset    int64      `json:"sourceOffset"`
	Generation      int64      `json:"generation"`
	GenerationKnown bool       `json:"generationKnown"`
	BaselineID      string     `json:"baselineId,omitempty"`
	HasMore         bool       `json:"hasMore"`
	Error           string     `json:"error,omitempty"`
	// ErrorOrigin names the channel that owns Error when this row mirrors another
	// channel's blocking failure. Empty means the error belongs to this channel.
	// It is local-only: DiagnosticChannel never forwards it.
	ErrorOrigin string `json:"errorOrigin,omitempty"`
}

// ErrorOriginCanonical marks a delta row error that was mirrored from canonical
// history blocking delta planning. Only such an error may clear when canonical
// recovers, without a delta ACK.
const ErrorOriginCanonical = "canonical"

// Status is the versioned diagnostic document for one lineage.
type Status struct {
	Version    int           `json:"version"`
	Lineage    string        `json:"lineage"`
	Projection ChannelStatus `json:"projection"`
	Delta      ChannelStatus `json:"delta"`
	// Canonical carries the local canonical-history state. It is persisted for
	// operators and for the delta row's provenance; the live-status/v1 wire report
	// still exposes only projection and delta, so old Hubs stay compatible.
	Canonical ChannelStatus `json:"canonical,omitempty"`
}

// DiagnosticChannel projects a channel's local status onto the wire. classify
// maps a raw error text to a fixed code; unknown text must map to "unknown",
// never to a native path or command line.
func DiagnosticChannel(c ChannelStatus, classify func(string) string) lineage.LiveChannelDiagnostic {
	code := "none"
	if c.Error != "" {
		code = classify(c.Error)
	}
	return lineage.LiveChannelDiagnostic{
		Pending: c.Pending, SourceOffset: c.SourceOffset, AckOffset: c.AckOffset,
		Generation: c.Generation, GenerationKnown: c.GenerationKnown,
		BaselineID: c.BaselineID, LastAckObservedAt: c.LastAck, ErrorCode: code,
	}
}

// DowngradeQuotaCode turns the quota code into the generic fixed code for a Hub
// that did not advertise quota status. Every other field is unchanged.
func DowngradeQuotaCode(c lineage.LiveChannelDiagnostic) lineage.LiveChannelDiagnostic {
	if c.ErrorCode == "quota" {
		c.ErrorCode = "unknown"
	}
	return c
}
