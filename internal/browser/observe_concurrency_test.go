package browser_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rendoarsandi/chrome-control/internal/browser"
	"github.com/rendoarsandi/chrome-control/internal/config"
)

type observeMockCDP struct {
	server *httptest.Server
	rtt    time.Duration

	inFlight    atomic.Int64
	maxInFlight atomic.Int64

	mu                       sync.Mutex
	conn                     *websocket.Conn
	writeMu                  *sync.Mutex
	targets                  []map[string]any
	nextCtxID                int
	methodCounts             map[string]int
	callOrder                []string
	failSnapshot             bool
	failScreenshot           bool
	rejectSetDiscoverTargets bool
	snapshotTitle            string
	snapshotText             string
	snapshotElName           string
}

func newObserveMockCDP(tb testing.TB, rtt time.Duration) *observeMockCDP {
	tb.Helper()
	m := &observeMockCDP{
		rtt: rtt,
		targets: []map[string]any{
			{"targetId": "T1", "type": "page", "title": "Main", "url": "https://example.test/page"},
		},
		nextCtxID:                100,
		methodCounts:             make(map[string]int),
		rejectSetDiscoverTargets: true,
		snapshotTitle:            "Main",
		snapshotText:             "Body text.",
		snapshotElName:           "Submit",
	}

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	mux := http.NewServeMux()
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
		wsURL := "ws://" + r.Host + "/devtools/browser/mock"
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Browser":              "Chrome/130.0.0.0",
			"webSocketDebuggerUrl": wsURL,
		})
	})
	mux.HandleFunc("/devtools/browser/mock", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		var writeMu sync.Mutex
		m.mu.Lock()
		m.conn = conn
		m.writeMu = &writeMu
		m.mu.Unlock()

		for {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var req struct {
				ID        int64          `json:"id"`
				SessionID string         `json:"sessionId"`
				Method    string         `json:"method"`
				Params    map[string]any `json:"params"`
			}
			if err := json.Unmarshal(msg, &req); err != nil {
				continue
			}

			go func() {
				cur := m.inFlight.Add(1)
				for {
					prev := m.maxInFlight.Load()
					if cur <= prev || m.maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				defer m.inFlight.Add(-1)

				m.mu.Lock()
				m.methodCounts[req.Method]++
				m.callOrder = append(m.callOrder, req.Method)
				m.mu.Unlock()

				resp := m.handle(req.ID, req.SessionID, req.Method, req.Params)

				writeMu.Lock()
				_ = conn.WriteJSON(resp)
				writeMu.Unlock()
			}()
		}
	})

	m.server = httptest.NewServer(mux)
	tb.Cleanup(m.server.Close)
	return m
}

func (m *observeMockCDP) sendEvent(sessionID, method string, params map[string]any) {
	m.mu.Lock()
	conn := m.conn
	wmu := m.writeMu
	m.mu.Unlock()
	if conn == nil || wmu == nil {
		return
	}
	wmu.Lock()
	defer wmu.Unlock()
	ev := map[string]any{"method": method, "params": params}
	if sessionID != "" {
		ev["sessionId"] = sessionID
	}
	_ = conn.WriteJSON(ev)
}

func (m *observeMockCDP) resetMetrics() {
	m.maxInFlight.Store(0)
	m.mu.Lock()
	m.methodCounts = make(map[string]int)
	m.callOrder = nil
	m.mu.Unlock()
}

func (m *observeMockCDP) count(method string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.methodCounts[method]
}

func (m *observeMockCDP) handle(id int64, sessionID, method string, params map[string]any) map[string]any {
	if m.rtt > 0 {
		time.Sleep(m.rtt)
	}
	resp := map[string]any{"id": id}
	if sessionID != "" {
		resp["sessionId"] = sessionID
	}

	switch method {
	case "Target.setDiscoverTargets":
		m.mu.Lock()
		reject := m.rejectSetDiscoverTargets
		m.mu.Unlock()
		if reject {
			resp["error"] = map[string]any{"code": -32601, "message": "'Target.setDiscoverTargets' wasn't found"}
			return resp
		}
		resp["result"] = map[string]any{}
	case "Target.getTargets":
		m.mu.Lock()
		infos := make([]map[string]any, len(m.targets))
		copy(infos, m.targets)
		m.mu.Unlock()
		resp["result"] = map[string]any{"targetInfos": infos}
	case "Target.attachToTarget":
		tid, _ := params["targetId"].(string)
		resp["result"] = map[string]any{"sessionId": "S_" + tid}
	case "Page.getFrameTree":
		resp["result"] = map[string]any{
			"frameTree": map[string]any{
				"frame": map[string]any{
					"id":  "F_0",
					"url": "https://example.test/page",
				},
				"childFrames": []map[string]any{},
			},
		}
	case "Page.createIsolatedWorld":
		m.mu.Lock()
		m.nextCtxID++
		cid := m.nextCtxID
		m.mu.Unlock()
		resp["result"] = map[string]any{"executionContextId": cid}
	case "Page.captureScreenshot":
		m.mu.Lock()
		fail := m.failScreenshot
		m.mu.Unlock()
		if fail {
			resp["error"] = map[string]any{"code": -32000, "message": "Unable to capture screenshot"}
			return resp
		}
		resp["result"] = map[string]any{"data": base64.StdEncoding.EncodeToString([]byte("FAKEJPEG"))}
	case "Runtime.evaluate":
		expr, _ := params["expression"].(string)
		if strings.Contains(expr, "document.readyState") {
			resp["result"] = map[string]any{"result": map[string]any{"type": "string", "value": "complete"}}
			return resp
		}
		if strings.Contains(expr, "tracker.nodes = null") {
			resp["result"] = map[string]any{"result": map[string]any{"type": "undefined"}}
			return resp
		}
		if strings.Contains(expr, "chrome-control.observation") {
			m.mu.Lock()
			fail := m.failSnapshot
			title := m.snapshotTitle
			text := m.snapshotText
			elName := m.snapshotElName
			m.mu.Unlock()
			if fail {
				resp["error"] = map[string]any{"code": -32000, "message": "Snapshot evaluation failed"}
				return resp
			}
			data := map[string]any{
				"stamp":              "stamp_0",
				"title":              title,
				"text":               text,
				"text_truncated":     false,
				"elements_truncated": false,
				"elements": []map[string]any{
					{"index": 0, "tag": "button", "role": "button", "name": elName, "disabled": false, "in_viewport": true},
				},
			}
			resp["result"] = map[string]any{"result": map[string]any{"type": "object", "value": data}}
			return resp
		}
		resp["result"] = map[string]any{"result": map[string]any{"type": "number", "value": 1}}
	default:
		resp["result"] = map[string]any{}
	}
	return resp
}

func setupObserveController(tb testing.TB, mock *observeMockCDP) (*browser.BrowserController, *browser.PageState, string) {
	tb.Helper()
	cfg := config.Config{
		Endpoint:       mock.server.URL,
		ActionTimeout:  5000,
		RequestTimeout: 10000,
		SnapshotFormat: "compact",
	}
	ctrl := browser.NewController(cfg, browser.Options{})
	tb.Cleanup(ctrl.Disconnect)

	ctx := context.Background()
	ps, tabID, err := ctrl.Page(ctx, "", false)
	if err != nil {
		tb.Fatalf("ctrl.Page: %v", err)
	}
	if _, err := ctrl.SnapshotForPage(ctx, ps, tabID, browser.SnapshotOptions{TabID: tabID}); err != nil {
		tb.Fatalf("initial snapshot: %v", err)
	}
	return ctrl, ps, tabID
}

func TestObserveConcurrentRTT(t *testing.T) {
	for _, rtt := range []time.Duration{20 * time.Millisecond, 50 * time.Millisecond} {
		t.Run(rtt.String(), func(t *testing.T) {
			mock := newObserveMockCDP(t, rtt)
			ctrl, ps, tabID := setupObserveController(t, mock)
			ctx := context.Background()
			beforeTabIDs := map[string]bool{tabID: true}

			// 1. Observe without screenshot: SyncPages + snapshotPage concurrently -> maxInFlight >= 2.
			mock.resetMetrics()
			res, err := ctrl.Observe(ctx, ps, tabID, map[string]any{"action": "press", "executed": true}, nil, true, true, browser.ObserveMeta{
				BeforeTabIDs: beforeTabIDs,
				HasDownloads: true,
			})
			if err != nil {
				t.Fatalf("Observe without screenshot failed: %v", err)
			}
			if res["snapshot"] == nil {
				t.Fatalf("expected snapshot in Observe result")
			}
			if _, ok := browser.TakeObservedScreenshot(res); ok {
				t.Fatalf("did not expect pre-captured screenshot when IncludeScreenshot=false")
			}
			if got := mock.maxInFlight.Load(); got < 2 {
				t.Fatalf("Observe(rtt=%v) maxInFlight = %d, want >= 2", rtt, got)
			}

			// 2. Observe with non-annotated screenshot: SyncPages + snapshotPage + screenshotForPage concurrently -> maxInFlight >= 3.
			mock.resetMetrics()
			res, err = ctrl.Observe(ctx, ps, tabID, map[string]any{"action": "press", "executed": true}, nil, true, true, browser.ObserveMeta{
				BeforeTabIDs:      beforeTabIDs,
				HasDownloads:      true,
				IncludeScreenshot: true,
			})
			if err != nil {
				t.Fatalf("Observe with screenshot failed: %v", err)
			}
			if got := mock.maxInFlight.Load(); got < 3 {
				t.Fatalf("Observe+Screenshot(rtt=%v) maxInFlight = %d, want >= 3", rtt, got)
			}
			shot, ok := browser.TakeObservedScreenshot(res)
			if !ok || shot == nil {
				t.Fatalf("expected pre-captured screenshot from Observe")
			}
			if shot.Err != nil {
				t.Fatalf("unexpected screenshot error: %v", shot.Err)
			}
			if shot.Data == "" {
				t.Fatalf("expected non-empty screenshot data")
			}
			// TakeObservedScreenshot must have removed the internal key.
			if _, exists := res[browser.ObservedScreenshotKey]; exists {
				t.Fatalf("internal key %q was not removed by TakeObservedScreenshot", browser.ObservedScreenshotKey)
			}
		})
	}
}

func TestObserveNewTabsAndDiffSnapshots(t *testing.T) {
	mock := newObserveMockCDP(t, 10*time.Millisecond)
	ctrl, ps, tabID := setupObserveController(t, mock)
	ctx := context.Background()

	// Capture an initial full snapshot as prevSnapshot.
	prevFull, err := ctrl.SnapshotForPage(ctx, ps, tabID, browser.SnapshotOptions{TabID: tabID, Format: "json"})
	if err != nil {
		t.Fatalf("prevFull snapshot: %v", err)
	}

	// Simulate a popup tab opening and a DOM change on the current tab.
	mock.mu.Lock()
	mock.targets = append(mock.targets, map[string]any{
		"targetId": "T2",
		"type":     "page",
		"title":    "Popup",
		"url":      "https://example.test/popup",
	})
	mock.snapshotTitle = "Updated Title"
	mock.snapshotText = "Updated body text."
	mock.snapshotElName = "Confirm"
	mock.mu.Unlock()

	res, err := ctrl.Observe(ctx, ps, tabID, map[string]any{"action": "click", "executed": true}, nil, true, true, browser.ObserveMeta{
		BeforeTabIDs: map[string]bool{tabID: true},
		PrevSnapshot: prevFull,
	})
	if err != nil {
		t.Fatalf("Observe failed: %v", err)
	}

	newTabs, ok := res["new_tabs"].([]map[string]any)
	if !ok || len(newTabs) != 1 {
		t.Fatalf("expected 1 new_tabs entry, got %#v", res["new_tabs"])
	}
	if newTabs[0]["tab_id"] != "tab_T2" || newTabs[0]["title"] != "Popup" {
		t.Fatalf("unexpected new_tabs[0]: %#v", newTabs[0])
	}
	if res["new_tabs_hint"] == nil {
		t.Fatalf("expected new_tabs_hint when popup opened")
	}
	if res["changes"] == nil {
		t.Fatalf("expected changes diff summary when DOM changed")
	}
}

func TestObserveObservationErrorDiscardsScreenshot(t *testing.T) {
	mock := newObserveMockCDP(t, 10*time.Millisecond)
	ctrl, ps, tabID := setupObserveController(t, mock)
	ctx := context.Background()

	mock.mu.Lock()
	mock.failSnapshot = true
	mock.mu.Unlock()

	res, err := ctrl.Observe(ctx, ps, tabID, map[string]any{"action": "press", "executed": true}, nil, true, true, browser.ObserveMeta{
		BeforeTabIDs:      map[string]bool{tabID: true},
		IncludeScreenshot: true,
	})
	if err != nil {
		t.Fatalf("Observe returned unexpected error: %v", err)
	}
	if res["observation_error"] == nil {
		t.Fatalf("expected observation_error when snapshot fails")
	}
	if _, ok := browser.TakeObservedScreenshot(res); ok {
		t.Fatalf("expected pre-captured screenshot to be discarded on observation_error")
	}
}

func TestObserveScreenshotErrorPropagation(t *testing.T) {
	mock := newObserveMockCDP(t, 10*time.Millisecond)
	ctrl, ps, tabID := setupObserveController(t, mock)
	ctx := context.Background()

	mock.mu.Lock()
	mock.failScreenshot = true
	mock.mu.Unlock()

	res, err := ctrl.Observe(ctx, ps, tabID, map[string]any{"action": "press", "executed": true}, nil, true, true, browser.ObserveMeta{
		BeforeTabIDs:      map[string]bool{tabID: true},
		IncludeScreenshot: true,
	})
	if err != nil {
		t.Fatalf("Observe returned unexpected error: %v", err)
	}
	if res["snapshot"] == nil {
		t.Fatalf("expected snapshot to succeed despite screenshot error")
	}
	shot, ok := browser.TakeObservedScreenshot(res)
	if !ok || shot == nil {
		t.Fatalf("expected ObservedScreenshot carrying screenshot error")
	}
	if shot.Err == nil {
		t.Fatalf("expected non-nil shot.Err when Page.captureScreenshot fails")
	}
}

func TestObserveDialogOpenSkipsScreenshot(t *testing.T) {
	mock := newObserveMockCDP(t, 10*time.Millisecond)
	ctrl, ps, tabID := setupObserveController(t, mock)
	ctx := context.Background()

	// Trigger a JS dialog event on the page session.
	mock.sendEvent(ps.SessionID, "Page.javascriptDialogOpening", map[string]any{
		"type":    "alert",
		"message": "Hello dialog",
	})

	// Wait briefly for the event to be processed by the controller.
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		snap, err := ctrl.SnapshotForPage(ctx, ps, tabID, browser.SnapshotOptions{TabID: tabID})
		if err == nil && snap["dialog"] != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mock.resetMetrics()
	res, err := ctrl.Observe(ctx, ps, tabID, map[string]any{"action": "click", "executed": true}, nil, true, true, browser.ObserveMeta{
		BeforeTabIDs:      map[string]bool{tabID: true},
		IncludeScreenshot: true,
	})
	if err != nil {
		t.Fatalf("Observe with dialog failed: %v", err)
	}
	snap, _ := res["snapshot"].(map[string]any)
	if snap == nil || snap["dialog"] == nil {
		t.Fatalf("expected dialog snapshot, got %#v", res["snapshot"])
	}
	if mock.count("Page.captureScreenshot") != 0 {
		t.Fatalf("expected 0 Page.captureScreenshot calls when dialog is open, got %d", mock.count("Page.captureScreenshot"))
	}
	if _, ok := browser.TakeObservedScreenshot(res); ok {
		t.Fatalf("expected no pre-captured screenshot when dialog is open")
	}
}

func TestObserveClosedTabPreservesNewTabsAndClearsStaleSnapshot(t *testing.T) {
	mock := newObserveMockCDP(t, 10*time.Millisecond)
	ctrl, ps, tabID := setupObserveController(t, mock)
	ctx := context.Background()

	// Action closed tab T1 and opened tab T2.
	mock.mu.Lock()
	mock.targets = []map[string]any{
		{"targetId": "T2", "type": "page", "title": "Replacement", "url": "https://example.test/new"},
	}
	mock.mu.Unlock()

	res, err := ctrl.Observe(ctx, ps, tabID, map[string]any{"action": "click", "executed": true}, nil, true, true, browser.ObserveMeta{
		BeforeTabIDs: map[string]bool{tabID: true},
	})
	if err != nil {
		t.Fatalf("Observe failed: %v", err)
	}

	// new_tabs reporting must be preserved even though tabID was closed.
	newTabs, ok := res["new_tabs"].([]map[string]any)
	if !ok || len(newTabs) != 1 || newTabs[0]["tab_id"] != "tab_T2" {
		t.Fatalf("expected new_tabs=[tab_T2], got %#v", res["new_tabs"])
	}

	// CurrentSnapshotForPage must not return a stale snapshot for the closed tab.
	cached, err := ctrl.CurrentSnapshotForPage(ctx, ps, tabID)
	if err != nil {
		t.Fatalf("CurrentSnapshotForPage error: %v", err)
	}
	if cached != nil {
		t.Fatalf("expected no stale cached snapshot for closed tab %s, got %#v", tabID, cached)
	}
}

func BenchmarkObserveWaterfall_20msRTT(b *testing.B) {
	mock := newObserveMockCDP(b, 20*time.Millisecond)
	ctrl, ps, tabID := setupObserveController(b, mock)
	ctx := context.Background()
	beforeTabIDs := map[string]bool{tabID: true}

	mock.resetMetrics()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := ctrl.Observe(ctx, ps, tabID, map[string]any{"action": "press", "executed": true}, nil, true, true, browser.ObserveMeta{
			BeforeTabIDs: beforeTabIDs,
			HasDownloads: true,
		})
		if err != nil {
			b.Fatalf("Observe: %v", err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(mock.maxInFlight.Load()), "maxInFlight")
}

func BenchmarkObserveWithScreenshotWaterfall_20msRTT(b *testing.B) {
	mock := newObserveMockCDP(b, 20*time.Millisecond)
	ctrl, ps, tabID := setupObserveController(b, mock)
	ctx := context.Background()
	beforeTabIDs := map[string]bool{tabID: true}

	mock.resetMetrics()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := ctrl.Observe(ctx, ps, tabID, map[string]any{"action": "press", "executed": true}, nil, true, true, browser.ObserveMeta{
			BeforeTabIDs:      beforeTabIDs,
			HasDownloads:      true,
			IncludeScreenshot: true,
		})
		if err != nil {
			b.Fatalf("Observe: %v", err)
		}
		if shot, ok := browser.TakeObservedScreenshot(res); ok {
			if shot.Err != nil {
				b.Fatalf("ObservedScreenshot: %v", shot.Err)
			}
		} else if _, _, err := ctrl.ScreenshotFromSynced(ctx, browser.ScreenshotOptions{TabID: tabID}); err != nil {
			b.Fatalf("ScreenshotFromSynced: %v", err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(mock.maxInFlight.Load()), "maxInFlight")
}
