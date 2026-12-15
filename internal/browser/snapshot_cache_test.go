package browser

import (
	"context"
	"testing"

	"github.com/rendoarsandi/chrome-control/internal/config"
)

func TestCurrentSnapshotForPageJSONFallbackWhenFullRecordMissing(t *testing.T) {
	ps := &PageState{
		TabID:       "tab_T1",
		TargetID:    "T1",
		SessionID:   "S_T1",
		mainFrameID: "F_0",
		url:         "https://example.test/page",
	}

	ctrl := NewController(config.Config{SnapshotFormat: "json"}, Options{})
	compactSnap := map[string]any{
		"tab_id":        "tab_T1",
		"snapshot_id":   "snapshot_test_1",
		"url":           "https://example.test/page",
		"format":        "compact",
		"element_count": 0,
		"elements_text": "",
	}

	// Case 1: missing entry in lastSnapshotByTab -> must return nil, nil.
	ctrl.mu.Lock()
	ctrl.lastSnapshot = compactSnap
	ctrl.snapshotFilterKey = defaultSnapshotKey
	ctrl.snapshotFrames = nil
	ctrl.mu.Unlock()

	got, err := ctrl.CurrentSnapshotForPage(context.Background(), ps, "tab_T1")
	if err != nil || got != nil {
		t.Fatalf("expected nil, nil when lastSnapshotByTab is missing, got (%#v, %v)", got, err)
	}

	// Case 2: mismatched snapshot_id in lastSnapshotByTab -> must return nil, nil.
	ctrl.mu.Lock()
	ctrl.lastSnapshotByTab["tab_T1"] = map[string]any{
		"tab_id":      "tab_T1",
		"snapshot_id": "snapshot_test_older",
		"elements":    []map[string]any{},
	}
	ctrl.mu.Unlock()

	got, err = ctrl.CurrentSnapshotForPage(context.Background(), ps, "tab_T1")
	if err != nil || got != nil {
		t.Fatalf("expected nil, nil when lastSnapshotByTab snapshot_id mismatches, got (%#v, %v)", got, err)
	}

	// Case 3: matching snapshot_id in lastSnapshotByTab -> returns full record.
	fullSnap := map[string]any{
		"tab_id":      "tab_T1",
		"snapshot_id": "snapshot_test_1",
		"elements":    []map[string]any{{"ref": "snapshot_test_1:e1"}},
	}
	ctrl.mu.Lock()
	ctrl.lastSnapshotByTab["tab_T1"] = fullSnap
	ctrl.mu.Unlock()

	got, err = ctrl.CurrentSnapshotForPage(context.Background(), ps, "tab_T1")
	if err != nil || got == nil {
		t.Fatalf("expected full record hit when snapshot_id matches, got (%#v, %v)", got, err)
	}
	if got["snapshot_id"] != "snapshot_test_1" || got["elements"] == nil || got["format"] == "compact" {
		t.Fatalf("expected full JSON record, got %#v", got)
	}
}
