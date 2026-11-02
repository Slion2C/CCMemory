package transcript

import (
	"fmt"

	sessions "agentrepo/internal/sessions"
)

// recording collects non-fatal record problems while an adapter inspects one
// transcript, so warnings are aggregated per kind instead of repeated per
// record. It is a thin wrapper over the shared Aggregator.
type recording struct {
	agg *sessions.Aggregator
}

func NewRecording() *recording {
	return &recording{agg: sessions.NewAggregator()}
}

func (r *recording) Corrupt(line int) {
	r.agg.Add(sessions.NewCorruptWarning(), line)
}

func (r *recording) Truncated(line int) {
	r.agg.Add(sessions.NewTruncatedWarning(), line)
}

// problem classifies a JSON parse error as a torn write or real corruption.
func (r *recording) Problem(err error, line int) {
	if sessions.JsonProblemKind(err) == sessions.Truncated {
		r.Truncated(line)
		return
	}
	r.Corrupt(line)
}

func (r *recording) Unknown(typ string, line int) {
	r.agg.Add(sessions.NewUnsupportedWarning(fmt.Sprintf("记录类型 %q", typ)), line)
}

func (r *recording) Oversized(limit string) {
	r.agg.Add(sessions.NewOversizedWarning(limit), 0)
}

// warnings renders the aggregated problems for the scan-warning panel.
func (r *recording) Warnings() []sessions.Warning {
	return r.agg.Summaries(func(line int) string { return fmt.Sprintf("第 %d 行", line) })
}
