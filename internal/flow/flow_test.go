package flow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/rendoarsandi/chrome-control/internal/cdp"
	"github.com/rendoarsandi/chrome-control/internal/errs"
	"github.com/rendoarsandi/chrome-control/internal/safehttp"
)

func TestFlowSaveReplayAndDrift(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []map[string]any{
				{"name": q + "-pkg", "downloads": 42, "extra": true},
				{"name": q + "-alt", "downloads": 7, "extra": false},
			},
		})
	}))
	defer srv.Close()

	dir := t.TempDir()
	store := NewStore(dir)
	status := 200
	cand := &CapturedRequest{
		ID:     "r1",
		Method: "GET",
		URL:    srv.URL + "/api/search?q=terminal",
		Status: &status,
		RequestHeaders: map[string]string{
			"Accept":        "application/json",
			"Cookie":        "sid=secret",
			"Authorization": "Bearer ignore",
		},
		ResponseJSON: map[string]any{
			"items": []any{
				map[string]any{"name": "terminal-pkg", "downloads": float64(10)},
			},
		},
		HasJSON: true,
	}

	// Secret detection must refuse password leaks
	if _, err := store.BuildAndSave("bad", "", srv.URL, []*CapturedRequest{cand}, []string{"terminal"}, "", nil, ""); err == nil {
		t.Fatal("expected FLOW_SECRET_DETECTED error")
	}

	saved, err := store.BuildAndSave("search", "Search items", srv.URL, []*CapturedRequest{cand}, nil, "", map[string]string{"q": "terminal"}, "")
	if err != nil {
		t.Fatalf("save failed: %v", err)
	}
	if saved["url_template"] != srv.URL+"/api/search?q={{q}}" {
		t.Fatalf("unexpected url_template: %v", saved["url_template"])
	}
	if saved["had_credentials"] != true {
		t.Fatalf("expected had_credentials true")
	}

	// Reload from disk in a fresh store and replay via HTTP (explicitly allowing local httptest server).
	store2 := NewStore(dir)
	res, err := store2.Run(context.Background(), RunOptions{
		Name:           "search",
		Params:         map[string]string{"q": "go"},
		Fields:         []string{"name", "downloads"},
		Limit:          1,
		Mode:           "http",
		AllowLocalHTTP: true,
	})
	if err != nil {
		t.Fatalf("replay failed: %v", err)
	}
	if res["verified"] != true || res["count"] != 1 || res["total"] != 2 {
		t.Fatalf("unexpected replay result: %#v", res)
	}
	items := res["items"].([]any)
	first := items[0].(map[string]any)
	if first["name"] != "go-pkg" || first["extra"] != nil {
		t.Fatalf("unexpected projected item: %#v", first)
	}
}

func TestFlowCaptureFilteringEvictionAndCandidates(t *testing.T) {
	fc := &FlowCapture{
		requests: make(map[string]*CapturedRequest),
		secrets:  make(map[string]bool),
	}

	mustEvent := func(payload any) cdp.Event {
		t.Helper()
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal event: %v", err)
		}
		return cdp.Event{Params: raw}
	}

	// Non-XHR/Fetch and telemetry requests must be filtered out.
	fc.onRequestWillBeSent(mustEvent(map[string]any{
		"requestId": "doc-1",
		"type":      "Document",
		"request": map[string]any{
			"url":    "https://app.example.com/index.html",
			"method": "GET",
		},
	}))
	fc.onRequestWillBeSent(mustEvent(map[string]any{
		"requestId": "tel-1",
		"type":      "Fetch",
		"request": map[string]any{
			"url":    "https://app.example.com/analytics/event",
			"method": "POST",
		},
	}))
	if len(fc.requests) != 0 {
		t.Fatalf("expected filtered requests to be ignored, got %d", len(fc.requests))
	}

	// Capture MaxCapturedRequests + 3 XHR/Fetch requests to exercise eviction.
	total := MaxCapturedRequests + 3
	for i := 1; i <= total; i++ {
		reqType := "Fetch"
		method := "get"
		reqURL := fmt.Sprintf("https://api.example.com/v1/items?page=%d", i)
		reqObj := map[string]any{
			"url":     reqURL,
			"method":  method,
			"headers": map[string]any{"Accept": "application/json"},
		}
		if i == total-1 {
			reqType = "XHR"
			reqObj["method"] = "post"
			reqObj["postData"] = `{"q":"go"}`
		}
		if i == total {
			// Third-party host should be excluded by Candidates.
			reqObj["url"] = "https://other.vendor.net/v1/items"
		}
		fc.onRequestWillBeSent(mustEvent(map[string]any{
			"requestId": fmt.Sprintf("req-%d", i),
			"type":      reqType,
			"request":   reqObj,
		}))
		fc.onResponseReceived(mustEvent(map[string]any{
			"requestId": fmt.Sprintf("req-%d", i),
			"response": map[string]any{
				"status":   200,
				"mimeType": "application/json",
			},
		}))
	}

	if len(fc.orderedIDs) != MaxCapturedRequests || len(fc.requests) != MaxCapturedRequests {
		t.Fatalf("expected %d retained requests after eviction, got ordered=%d map=%d",
			MaxCapturedRequests, len(fc.orderedIDs), len(fc.requests))
	}
	for i := 1; i <= 3; i++ {
		if _, ok := fc.requests[fmt.Sprintf("req-%d", i)]; ok {
			t.Fatalf("expected oldest request req-%d to be evicted", i)
		}
	}

	// Mark two retained requests (one first-party, one third-party) as having JSON;
	// leave the rest with HasJSON=false to confirm incomplete entries are excluded.
	firstPartyID := fmt.Sprintf("req-%d", total-1)
	thirdPartyID := fmt.Sprintf("req-%d", total)

	firstParty := fc.requests[firstPartyID]
	if firstParty == nil {
		t.Fatalf("expected %s to be retained", firstPartyID)
	}
	if firstParty.Method != "POST" || firstParty.RequestBody == nil || *firstParty.RequestBody != `{"q":"go"}` {
		t.Fatalf("unexpected captured request metadata: %#v", firstParty)
	}
	if firstParty.Status == nil || *firstParty.Status != 200 || firstParty.MimeType != "application/json" {
		t.Fatalf("unexpected response metadata: status=%v mime=%q", firstParty.Status, firstParty.MimeType)
	}
	firstParty.ResponseJSON = map[string]any{"items": []any{map[string]any{"id": float64(1)}}}
	firstParty.HasJSON = true

	thirdParty := fc.requests[thirdPartyID]
	thirdParty.ResponseJSON = map[string]any{"items": []any{}}
	thirdParty.HasJSON = true

	cands := fc.Candidates("https://app.example.com/search")
	if len(cands) != 1 {
		t.Fatalf("expected exactly 1 first-party JSON candidate, got %d", len(cands))
	}
	if cands[0].RequestID != firstPartyID || cands[0].URL != fmt.Sprintf("https://api.example.com/v1/items?page=%d", total-1) {
		t.Fatalf("unexpected candidate: %#v", cands[0])
	}
}

func TestFlowPathContainment(t *testing.T) {
	base := t.TempDir()
	flowDir := filepath.Join(base, "flows")
	outsideDir := filepath.Join(base, "outside")
	if err := os.MkdirAll(flowDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}

	victimTxt := filepath.Join(outsideDir, "victim-delete.txt")
	if err := os.WriteFile(victimTxt, []byte("keep-me"), 0o644); err != nil {
		t.Fatal(err)
	}
	victimJSON := filepath.Join(outsideDir, "outside.json")
	if err := os.WriteFile(victimJSON, []byte(`{"version":1,"name":"out","url_template":"https://example.com"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	nonJSONInside := filepath.Join(flowDir, "notes.txt")
	if err := os.WriteFile(nonJSONInside, []byte("keep-inside"), 0o644); err != nil {
		t.Fatal(err)
	}
	escapeLink := filepath.Join(flowDir, "escape.json")
	if err := os.Symlink(victimJSON, escapeLink); err != nil {
		t.Fatal(err)
	}

	// 1. Unset CHROME_FLOW_DIR rejects all explicit paths.
	memStore := NewStore("")
	for _, fn := range []func() error{
		func() error { _, err := memStore.Remove("canary", victimTxt); return err },
		func() error { _, err := memStore.List("", victimJSON); return err },
		func() error { _, err := memStore.Run(context.Background(), RunOptions{Path: victimJSON}); return err },
	} {
		err := fn()
		var ce *errs.ControlError
		if !errors.As(err, &ce) || ce.Code != "FLOW_PATH_FORBIDDEN" {
			t.Fatalf("expected FLOW_PATH_FORBIDDEN when CHROME_FLOW_DIR unset, got %#v", err)
		}
	}

	// 2. Configured CHROME_FLOW_DIR rejects outside paths, non-.json paths, and escaping symlinks.
	store := NewStore(flowDir)
	for _, p := range []string{victimTxt, victimJSON, escapeLink} {
		if _, err := store.Remove("canary", p); err == nil {
			t.Fatalf("expected Remove(%q) to fail", p)
		}
		if _, err := store.List("", p); err == nil {
			t.Fatalf("expected List(%q) to fail", p)
		}
		if _, err := store.Run(context.Background(), RunOptions{Path: p}); err == nil {
			t.Fatalf("expected Run(%q) to fail", p)
		}
	}
	if _, err := store.Remove("canary", nonJSONInside); err == nil {
		t.Fatalf("expected Remove on non-.json inside flowDir to fail")
	}

	// Verify all canary files remain intact.
	for _, p := range []string{victimTxt, victimJSON, nonJSONInside} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("file %q should still exist: %v", p, err)
		}
	}

	// 3. Valid .json flow inside CHROME_FLOW_DIR can be saved, listed, and deleted.
	status := 200
	cand := &CapturedRequest{
		ID:           "r1",
		Method:       "GET",
		URL:          "https://example.com/api/items",
		Status:       &status,
		ResponseJSON: map[string]any{"items": []any{map[string]any{"id": float64(1)}}},
		HasJSON:      true,
	}
	validPath := filepath.Join(flowDir, "valid.json")
	if _, err := store.BuildAndSave("valid", "Valid flow", "https://example.com", []*CapturedRequest{cand}, nil, "", nil, validPath); err != nil {
		t.Fatalf("expected valid save inside CHROME_FLOW_DIR to succeed, got %v", err)
	}
	if _, err := store.List("", validPath); err != nil {
		t.Fatalf("expected valid list inside CHROME_FLOW_DIR to succeed, got %v", err)
	}
	if _, err := store.Remove("valid", validPath); err != nil {
		t.Fatalf("expected valid delete inside CHROME_FLOW_DIR to succeed, got %v", err)
	}
	if _, err := os.Stat(validPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected valid flow file to be deleted, stat err=%v", err)
	}
}

func TestFlowRunBlocksSSRFByDefault(t *testing.T) {
	var internalHits atomic.Int32
	var redirectHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal-probe":
			internalHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"secret":"leaked"}`))
		case "/redirect-probe":
			redirectHits.Add(1)
			http.Redirect(w, r, "/internal-probe", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	store := NewStore(dir)
	status := 200
	saveFlow := func(name, path string) {
		t.Helper()
		cand := &CapturedRequest{
			ID:           "r-" + name,
			Method:       "GET",
			URL:          srv.URL + path,
			Status:       &status,
			ResponseJSON: map[string]any{"secret": "leaked"},
			HasJSON:      true,
		}
		if _, err := store.BuildAndSave(name, "probe", srv.URL, []*CapturedRequest{cand}, nil, "", nil, ""); err != nil {
			t.Fatalf("save %s failed: %v", name, err)
		}
	}
	saveFlow("direct-probe", "/internal-probe")
	saveFlow("redirect-probe", "/redirect-probe")

	for _, name := range []string{"direct-probe", "redirect-probe"} {
		t.Run(name, func(t *testing.T) {
			_, err := store.Run(context.Background(), RunOptions{
				Name: name,
				Mode: "http",
			})
			if err == nil {
				t.Fatalf("expected %s to be blocked by SSRF filter", name)
			}
			var ce *errs.ControlError
			if !errors.As(err, &ce) || ce.Code != safehttp.ErrCodeTargetBlocked {
				t.Fatalf("expected ControlError %s, got %v", safehttp.ErrCodeTargetBlocked, err)
			}
		})
	}
	if internalHits.Load() != 0 || redirectHits.Load() != 0 {
		t.Fatalf("expected 0 hits on loopback server, got internal=%d redirect=%d", internalHits.Load(), redirectHits.Load())
	}
}
