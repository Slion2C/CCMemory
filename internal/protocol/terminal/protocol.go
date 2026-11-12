package terminal

import (
	"encoding/json"
	"time"
)

// The worker/service terminal wire protocol lives here as the single Go source
// of frame discriminators, payload shapes, bounds and the replay caveat.
//
// docs/m1.0/local-terminal-protocol.md documents it; web/src/protocol.ts mirrors the
// same names and values for the browser. Keep both sides in sync when a frame
// or constant changes.
const (
	// FrameMode carries the launch-wide writability plus the per-browser writer
	// lease. It is sent on attach and after every mode change.
	FrameMode = "mode"
	// FrameSize reports the PTY size that is actually in effect.
	FrameSize = "size"
	// FrameInput carries base64-encoded keyboard/paste bytes as text. Raw binary
	// frames carry the same bytes and take precedence.
	FrameInput = "input"
	// FrameReplay is the marker that precedes the raw replay bytes.
	FrameReplay = "replay"
	// FrameDemand is a Hub-to-Runner control frame. It tells the Runner whether a
	// browser is currently watching, so terminal output only crosses the network
	// while somebody is actually looking. A Runner that never receives it keeps
	// the historical always-streaming behaviour.
	FrameDemand = "demand"
)

const (
	// ReplayLimit is the rolling output buffer every browser terminal can
	// replay. It is a raw byte window, not a screen snapshot.
	ReplayLimit = 1 << 20
	// RemoteReplayLimit bounds the Hub-side buffer for a relayed Runner terminal.
	// The Hub is a relay, not an archive: it keeps at most this much, only while a
	// browser is watching, and drops it when the last viewer leaves.
	RemoteReplayLimit = 256 << 10
	// WriteTimeout bounds a write to a browser or Worker channel.
	WriteTimeout = 5 * time.Second
	// ReplayNotice is the replay caveat the UI and docs must state: the browser
	// receives the most recent raw output, not the whole screen.
	ReplayNotice = "重连后补显最近 1 MiB 输出；这只是最近输出的重放，不是完整屏幕快照。"

	// InputChunkBytes is the browser-side chunk size. The web client never sends
	// a larger keyboard/paste frame; web/src/protocol.ts mirrors this value.
	InputChunkBytes = 16 << 10
	// MaxClientFrame bounds browser-to-service frames: four documented chunks.
	// A large paste is split by the client instead of tripping this limit.
	MaxClientFrame = 4 * InputChunkBytes
	// MaxServerFrame leaves room for a full 1 MiB replay plus control frames.
	MaxServerFrame = 2 << 20

	// Browser-requested PTY sizes are clamped to these bounds. Clamping (rather
	// than silently dropping an out-of-range request) keeps the browser's fit
	// and the shared PTY consistent.
	MinCols = 20
	MaxCols = 400
	MinRows = 5
	MaxRows = 200
)

// ModeFrame is the worker's authoritative answer for one browser: the
// launch-wide mode, whether this particular client holds the single-writer
// lease, the per-writer holder token (sent only to the current writer so its
// companion chat view can prove it shares the same browser lease), and why not
// when it does not.
type ModeFrame struct {
	Type     string `json:"type"`
	Writable bool   `json:"writable"`
	Writer   bool   `json:"writer"`
	Holder   string `json:"holder,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

// SizeFrame reports the size applied to the shared PTY.
type SizeFrame struct {
	Type string `json:"type"`
	Cols int    `json:"cols"`
	Rows int    `json:"rows"`
}

// InputFrame is the text fallback for browser input; Data is base64.
type InputFrame struct {
	Type string `json:"type"`
	Data string `json:"data"`
}

// ReplayFrame describes the raw replay bytes that follow it.
type ReplayFrame struct {
	Type    string `json:"type"`
	Limit   int    `json:"limit"`
	Bytes   int    `json:"bytes"`
	Dropped int64  `json:"dropped"`
	Notice  string `json:"notice"`
}

// RelayReadyFrame is the Hub's answer to a Runner's relay claim. Demand reports
// that this Hub will send demand frames, so the Runner may gate output; Active is
// the subscription state at the moment the relay attached. A Hub that does not
// set Demand is an older peer, and the Runner keeps streaming as before.
type RelayReadyFrame struct {
	Type   string `json:"type"`
	Demand bool   `json:"demand,omitempty"`
	Active bool   `json:"active,omitempty"`
}

// DemandFrame notifies the Runner that a browser started (Active) or stopped
// watching. It carries no content.
type DemandFrame struct {
	Type   string `json:"type"`
	Active bool   `json:"active"`
}

// EncodeRelayReady builds the first frame the Hub sends on a relay socket.
func EncodeRelayReady(demand, active bool) []byte {
	return Encode(RelayReadyFrame{Type: "ready", Demand: demand, Active: active})
}

// EncodeDemandFrame builds one subscription update for the Runner.
func EncodeDemandFrame(active bool) []byte {
	return Encode(DemandFrame{Type: FrameDemand, Active: active})
}

// RelayReady reads a ready frame. ok is false when the payload is another frame,
// which keeps an unknown peer on the legacy always-streaming path.
func RelayReady(data []byte) (frame RelayReadyFrame, ok bool) {
	if json.Unmarshal(data, &frame) != nil || frame.Type != "ready" {
		return RelayReadyFrame{}, false
	}
	return frame, true
}

// DemandActive reads a demand frame.
func DemandActive(data []byte) (active bool, ok bool) {
	var frame DemandFrame
	if json.Unmarshal(data, &frame) != nil || frame.Type != FrameDemand {
		return false, false
	}
	return frame.Active, true
}

// controlEnvelope decodes only the discriminator so unknown frames can be
// ignored without interpreting their payload.
type controlEnvelope struct {
	Type string `json:"type"`
}

// ControlType reports the discriminator of a control frame, or "" when the
// payload is not a JSON object with a type.
func ControlType(data []byte) string {
	var envelope controlEnvelope
	if json.Unmarshal(data, &envelope) != nil {
		return ""
	}
	return envelope.Type
}

// ModeAllowsWriting reads the worker's authoritative per-browser mode frame.
func ModeAllowsWriting(data []byte) bool {
	var message ModeFrame
	if json.Unmarshal(data, &message) != nil || message.Type != FrameMode {
		return false
	}
	return message.Writable && message.Writer
}

// RequestedWritable reads a browser's mode request.
func RequestedWritable(data []byte) bool {
	var message ModeFrame
	if json.Unmarshal(data, &message) != nil || message.Type != FrameMode {
		return false
	}
	return message.Writable
}

// Encode marshals one protocol frame. Control frames are tiny structs, so a
// marshal error can only mean a programmer error; an empty object keeps the
// stream well-formed instead of panicking inside the PTY fan-out path.
func Encode(frame any) []byte {
	data, err := json.Marshal(frame)
	if err != nil {
		return []byte(`{}`)
	}
	return data
}

// modeReason explains, for one browser, why it can or cannot type right now.
func modeReason(writable, writer bool) string {
	switch {
	case writable && writer:
		return ""
	case writable:
		return "另一个窗口正在输入；关闭该窗口或将其切回只读后，本窗口才能输入"
	default:
		return "网页终端当前为只读模式；开启“网页输入”后才能输入"
	}
}

// EncodeModeFrame builds the worker's authoritative answer for one browser.
func EncodeModeFrame(writable, writer bool) []byte {
	return EncodeModeFrameWithHolder(writable, writer, "")
}

// EncodeModeFrameWithHolder includes the writer's lease token when writer is true.
func EncodeModeFrameWithHolder(writable, writer bool, holder string) []byte {
	if !writable || !writer {
		holder = ""
	}
	return Encode(ModeFrame{
		Type:     FrameMode,
		Writable: writable,
		Writer:   writer,
		Holder:   holder,
		Reason:   modeReason(writable, writer),
	})
}

// sizeFrame reports the applied PTY size.
func EncodeSizeFrame(cols, rows int) []byte {
	return Encode(SizeFrame{Type: FrameSize, Cols: cols, Rows: rows})
}

// replayFrame describes the replay window that follows.
func EncodeReplayFrame(bytes int, dropped int64) []byte {
	return Encode(ReplayFrame{
		Type:    FrameReplay,
		Limit:   ReplayLimit,
		Bytes:   bytes,
		Dropped: dropped,
		Notice:  ReplayNotice,
	})
}

func ClampSize(cols, rows int) (int, int) {
	return min(max(cols, MinCols), MaxCols), min(max(rows, MinRows), MaxRows)
}
