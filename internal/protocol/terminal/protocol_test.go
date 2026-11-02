package terminal

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestProtocolFramesAreTypedAndSingleSourced pins the wire contract shared with
// web/src/protocol.ts: one discriminator set, one replay caveat, one set of
// bounds. The bridge, the service proxy and the worker all build frames here.
func TestProtocolFramesAreTypedAndSingleSourced(t *testing.T) {
	if MaxClientFrame != 4*InputChunkBytes {
		t.Fatalf("MaxClientFrame = %d, want 4 x InputChunkBytes", MaxClientFrame)
	}
	if !strings.Contains(ReplayNotice, "1 MiB") || !strings.Contains(ReplayNotice, "不是完整屏幕快照") {
		t.Fatalf("replay caveat changed without a docs/test update: %q", ReplayNotice)
	}

	mode := EncodeModeFrame(false, false)
	var modePayload ModeFrame
	if err := json.Unmarshal(mode, &modePayload); err != nil {
		t.Fatalf("mode frame is not JSON: %v", err)
	}
	if modePayload.Type != FrameMode || modePayload.Writable || modePayload.Writer || modePayload.Reason == "" {
		t.Fatalf("mode frame = %s", mode)
	}
	if ControlType(mode) != FrameMode || ModeAllowsWriting(mode) {
		t.Fatal("typed mode frame is not readable by the shared helpers")
	}

	writer := EncodeModeFrame(true, true)
	if !ModeAllowsWriting(writer) || !RequestedWritable(writer) {
		t.Fatalf("writable mode frame is not readable: %s", writer)
	}

	size := EncodeSizeFrame(120, 40)
	var sizePayload SizeFrame
	if err := json.Unmarshal(size, &sizePayload); err != nil {
		t.Fatalf("size frame is not JSON: %v", err)
	}
	if sizePayload.Type != FrameSize || sizePayload.Cols != 120 || sizePayload.Rows != 40 {
		t.Fatalf("size frame = %s", size)
	}

	replay := EncodeReplayFrame(42, 7)
	var replayPayload ReplayFrame
	if err := json.Unmarshal(replay, &replayPayload); err != nil {
		t.Fatalf("replay frame is not JSON: %v", err)
	}
	if replayPayload.Type != FrameReplay || replayPayload.Bytes != 42 ||
		replayPayload.Dropped != 7 || replayPayload.Limit != ReplayLimit ||
		replayPayload.Notice != ReplayNotice {
		t.Fatalf("replay frame = %s", replay)
	}

	// Unknown discriminators are ignored, never mis-decoded as a known frame.
	if ControlType([]byte(`{"type":"future"}`)) != "future" {
		t.Fatal("unknown control type was not reported verbatim")
	}
	if ControlType([]byte(`not json`)) != "" {
		t.Fatal("malformed control frame was accepted")
	}
	if ModeAllowsWriting([]byte(`{"type":"future","writable":true,"writer":true}`)) {
		t.Fatal("unknown frame granted write access")
	}
}

func TestClampSizeUsesProtocolBounds(t *testing.T) {
	cases := []struct {
		cols, rows, wantCols, wantRows int
	}{
		{1, 1, MinCols, MinRows},
		{100, 40, 100, 40},
		{10000, 10000, MaxCols, MaxRows},
	}
	for _, c := range cases {
		cols, rows := ClampSize(c.cols, c.rows)
		if cols != c.wantCols || rows != c.wantRows {
			t.Fatalf("clampSize(%d,%d) = %d,%d want %d,%d",
				c.cols, c.rows, cols, rows, c.wantCols, c.wantRows)
		}
	}
}
