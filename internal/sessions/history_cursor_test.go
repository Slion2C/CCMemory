package sessions

import (
	"encoding/json"
	"testing"
)

func TestHistoryCursorDecodesLegacyBareOffset(t *testing.T) {
	var cursors map[string]HistoryCursor
	if err := json.Unmarshal([]byte(`{"legacy":42,"current":{"offset":7,"fileHeadHash":"abc","syncedRecords":3}}`), &cursors); err != nil {
		t.Fatal(err)
	}
	if got := cursors["legacy"]; got != (HistoryCursor{Offset: 42}) {
		t.Fatalf("legacy cursor = %+v", got)
	}
	if got := cursors["current"]; got != (HistoryCursor{Offset: 7, FileHeadHash: "abc", SyncedRecords: 3}) {
		t.Fatalf("current cursor = %+v", got)
	}
	var bad HistoryCursor
	if err := json.Unmarshal([]byte(`"x"`), &bad); err == nil {
		t.Fatal("expected error for invalid cursor")
	}
}
