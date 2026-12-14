package browser_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rendoarsandi/chrome-control/internal/browser"
	"github.com/rendoarsandi/chrome-control/internal/config"
	"github.com/rendoarsandi/chrome-control/internal/errs"
)

type pushDiscoveryMockCDP struct {
	server *httptest.Server

	mu                       sync.Mutex
	conn                     *websocket.Conn
	writeMu                  *sync.Mutex
	targets                  []map[string]any
	methodCounts             map[string]int
	rejectSetDiscoverTargets bool
	spawnPopupOnKey          bool
	nextCtxID                int
}

func newPushDiscoveryMockCDP(t *testing.T, rejectDiscover bool) *pushDiscoveryMockCDP {
	t.Helper()
	m := &pushDiscoveryMockCDP{
		targets: []map[string]any{
			{"targetId": "T1", "type": "page", "title": "Main", "url": "https://example.test/main"},
		},
		methodCounts:             make(map[string]int),
		rejectSetDiscoverTargets: rejectDiscover,
		nextCtxID:                100,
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

			m.mu.Lock()
			m.methodCounts[req.Method]++
			m.mu.Unlock()

			resp := m.handle(conn, &writeMu, req.ID, req.SessionID, req.Method, req.Params)
			writeMu.Lock()
			_ = conn.WriteJSON(resp)
			writeMu.Unlock()
		}
	})

	m.server = httptest.NewServer(mux)
	t.Cleanup(m.server.Close)
	return m
}

func (m *pushDiscoveryMockCDP) count(method string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.methodCounts[method]
}

func (m *pushDiscoveryMockCDP) resetCounts() {
	m.mu.Lock()
	m.methodCounts = make(map[string]int)
	m.mu.Unlock()
}

func (m *pushDiscoveryMockCDP) sendEvent(sessionID, method string, params map[string]any) {
	m.mu.Lock()
	conn := m.conn
	wmu := m.writeMu
	m.mu.Unlock()
	if conn == nil || wmu == nil {
		return
	}
	ev := map[string]any{"method": method, "params": params}
	if sessionID != "" {
		ev["sessionId"] = sessionID
	}
	wmu.Lock()
	_ = conn.WriteJSON(ev)
	wmu.Unlock()
}

func (m *pushDiscoveryMockCDP) handle(conn *websocket.Conn, writeMu *sync.Mutex, id int64, sessionID, method string, params map[string]any) map[string]any {
	resp := map[string]any{"id": id}
	if sessionID != "" {
		resp["sessionId"] = sessionID
	}

	switch method {
	case "Target.setDiscoverTargets":
		m.mu.Lock()
		reject := m.rejectSetDiscoverTargets
		infos := make([]map[string]any, len(m.targets))
		copy(infos, m.targets)
		m.mu.Unlock()
		if reject {
			resp["error"] = map[string]any{"code": -32601, "message": "'Target.setDiscoverTargets' wasn't found"}
			return resp
		}
		for _, info := range infos {
			writeMu.Lock()
			_ = conn.WriteJSON(map[string]any{
				"method": "Target.targetCreated",
				"params": map[string]any{"targetInfo": info},
			})
			writeMu.Unlock()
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
	case "Input.dispatchKeyEvent":
		m.mu.Lock()
		spawn := m.spawnPopupOnKey && params["type"] == "keyUp"
		if spawn {
			m.spawnPopupOnKey = false
			popup := map[string]any{"targetId": "T_POPUP", "type": "page", "title": "Popup Tab", "url": "https://example.test/popup"}
			m.targets = append(m.targets, popup)
			m.mu.Unlock()
			writeMu.Lock()
			_ = conn.WriteJSON(map[string]any{
				"method": "Target.targetCreated",
				"params": map[string]any{"targetInfo": popup},
			})
			writeMu.Unlock()
		} else {
			m.mu.Unlock()
		}
		resp["result"] = map[string]any{}
	case "Page.getFrameTree":
		resp["result"] = map[string]any{
			"frameTree": map[string]any{
				"frame": map[string]any{
					"id":  "F_0",
					"url": "https://example.test/main",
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
		if strings.Contains(expr, "tracker.stamp(tracker.nodes)") {
			resp["result"] = map[string]any{"result": map[string]any{"type": "string", "value": "stamp_0"}}
			return resp
		}
		if strings.Contains(expr, "chrome-control.observation") {
			data := map[string]any{
				"stamp":              "stamp_0",
				"title":              "Main",
				"text":               "Hello",
				"text_truncated":     false,
				"elements_truncated": false,
				"elements": []map[string]any{
					{"index": 0, "tag": "button", "role": "button", "name": "OK", "disabled": false, "in_viewport": true},
				},
			}
			resp["result"] = map[string]any{"result": map[string]any{"type": "object", "value": data}}
			return resp
		}
		resp["result"] = map[string]any{"result": map[string]any{"type": "number", "value": 42}}
	default:
		resp["result"] = map[string]any{}
	}
	return resp
}

func newPushTestController(t *testing.T, mock *pushDiscoveryMockCDP) *browser.BrowserController {
	t.Helper()
	cfg := config.Config{
		Endpoint:       mock.server.URL,
		ActionTimeout:  5000,
		RequestTimeout: 10000,
		SnapshotFormat: "json",
	}
	ctrl := browser.NewController(cfg, browser.Options{})
	t.Cleanup(ctrl.Disconnect)
	return ctrl
}

func TestPushTargetDiscoveryConnectAndLazyAttach(t *testing.T) {
	mock := newPushDiscoveryMockCDP(t, false)
	ctrl := newPushTestController(t, mock)
	ctx := context.Background()

	if _, err := ctrl.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if !ctrl.TargetDiscoveryActive() {
		t.Fatalf("expected TargetDiscoveryActive() == true after Connect")
	}
	if got := mock.count("Target.setDiscoverTargets"); got != 1 {
		t.Fatalf("Target.setDiscoverTargets = %d, want 1", got)
	}
	if got := mock.count("Target.getTargets"); got != 0 {
		t.Fatalf("Target.getTargets after Connect = %d, want 0", got)
	}
	if got := ctrl.SelectedTab(); got != "tab_T1" {
		t.Fatalf("single-tab auto-selection = %q, want tab_T1", got)
	}

	// Push non-page targets and invalid URLs (must be filtered out) plus a valid background tab.
	mock.sendEvent("", "Target.targetCreated", map[string]any{
		"targetInfo": map[string]any{"targetId": "SW1", "type": "service_worker", "title": "SW", "url": "https://example.test/sw.js"},
	})
	mock.sendEvent("", "Target.targetCreated", map[string]any{
		"targetInfo": map[string]any{"targetId": "EMPTY", "type": "page", "title": "", "url": ""},
	})
	mock.sendEvent("", "Target.targetCreated", map[string]any{
		"targetInfo": map[string]any{"targetId": "COLON", "type": "page", "title": "", "url": ":"},
	})
	mock.sendEvent("", "Target.targetCreated", map[string]any{
		"targetInfo": map[string]any{"targetId": "T2", "type": "page", "title": "BG", "url": "https://example.test/bg"},
	})
	// Wait for T2 to be processed via Page lookup with 0 Target.getTargets.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		mock.resetCounts()
		if _, id, err := ctrl.Page(ctx, "tab_T2", false); err == nil && id == "tab_T2" && mock.count("Target.getTargets") == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Push another background tab T3 and verify lazy attachment: 0 Target.attachToTarget calls.
	mock.resetCounts()
	mock.sendEvent("", "Target.targetCreated", map[string]any{
		"targetInfo": map[string]any{"targetId": "T3", "type": "page", "title": "Lazy", "url": "https://example.test/lazy"},
	})
	time.Sleep(50 * time.Millisecond)
	if got := mock.count("Target.attachToTarget"); got != 0 {
		t.Fatalf("background Target.targetCreated must not eagerly attach: got %d attach calls", got)
	}

	// Calling Connect again on an already-connected client must not re-invoke Target.setDiscoverTargets.
	if _, err := ctrl.Connect(ctx); err != nil {
		t.Fatalf("second Connect: %v", err)
	}
	if got := mock.count("Target.setDiscoverTargets"); got != 0 {
		t.Fatalf("second Connect called Target.setDiscoverTargets %d times, want 0", got)
	}
}

func TestPushTargetDiscoveryPopupAndExternalClose(t *testing.T) {
	mock := newPushDiscoveryMockCDP(t, false)
	ctrl := newPushTestController(t, mock)
	ctx := context.Background()

	ps, tabID, err := ctrl.Page(ctx, "", false)
	if err != nil {
		t.Fatalf("Page: %v", err)
	}
	if tabID != "tab_T1" {
		t.Fatalf("tabID = %q, want tab_T1", tabID)
	}
	// Start event stream & flow capture on tab_T1 to verify cleanup on external close under -race.
	if _, _, _, err := ctrl.EventsForPage(ctx, ps, tabID); err != nil {
		t.Fatalf("EventsForPage: %v", err)
	}
	if _, err := ctrl.Flow(ctx, browser.FlowArgs{TabID: tabID, Operation: "capture"}); err != nil {
		t.Fatalf("Flow capture: %v", err)
	}

	// 1. Action with snapshot=false spawns popup via Target.targetCreated -> Observe reports new_tabs with 0 Target.getTargets.
	mock.mu.Lock()
	mock.spawnPopupOnKey = true
	mock.mu.Unlock()
	mock.resetCounts()

	noSnap := false
	res, err := ctrl.Action(ctx, "press", browser.ActionArgs{
		TabID:    tabID,
		Key:      "Enter",
		Snapshot: &noSnap,
	})
	if err != nil {
		t.Fatalf("Action(snapshot=false): %v", err)
	}
	if got := mock.count("Target.getTargets"); got != 0 {
		t.Fatalf("Action+Observe(snapshot=false) Target.getTargets = %d, want 0", got)
	}
	newTabs, ok := res["new_tabs"].([]map[string]any)
	if !ok || len(newTabs) != 1 || newTabs[0]["tab_id"] != "tab_T_POPUP" {
		t.Fatalf("expected new_tabs=[tab_T_POPUP], got %#v", res["new_tabs"])
	}

	// 2. Batch with snapshot=true spawns popup via Target.targetCreated -> Observe reports new_tabs with 0 Target.getTargets.
	mock.sendEvent("", "Target.targetDestroyed", map[string]any{"targetId": "T_POPUP"})
	time.Sleep(30 * time.Millisecond)
	mock.mu.Lock()
	mock.targets = mock.targets[:1]
	mock.spawnPopupOnKey = true
	mock.mu.Unlock()
	mock.resetCounts()

	batchRes, err := ctrl.Batch(ctx, tabID, []browser.PlannedAction{
		{Action: "press", Key: "Enter"},
	}, nil, true)
	if err != nil {
		t.Fatalf("Batch(snapshot=true): %v", err)
	}
	if got := mock.count("Target.getTargets"); got != 0 {
		t.Fatalf("Batch+Observe(snapshot=true) Target.getTargets = %d, want 0", got)
	}
	batchNewTabs, ok := batchRes["new_tabs"].([]map[string]any)
	if !ok || len(batchNewTabs) != 1 || batchNewTabs[0]["tab_id"] != "tab_T_POPUP" {
		t.Fatalf("expected batch new_tabs=[tab_T_POPUP], got %#v", batchRes["new_tabs"])
	}

	// 3. Target.targetInfoChanged updates title/URL and Target.targetDestroyed cleans up closed tab + stale snapshot.
	mock.sendEvent("", "Target.targetInfoChanged", map[string]any{
		"targetInfo": map[string]any{"targetId": "T1", "type": "page", "title": "Updated Main", "url": "https://example.test/updated"},
	})
	mock.sendEvent("", "Target.targetDestroyed", map[string]any{"targetId": "T1"})

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		cached, _ := ctrl.CurrentSnapshotForPage(ctx, ps, tabID)
		if cached == nil && ctrl.SelectedTab() == "tab_T_POPUP" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if cached, _ := ctrl.CurrentSnapshotForPage(ctx, ps, tabID); cached != nil {
		t.Fatalf("expected stale snapshot for destroyed tab_T1 to be cleared, got %#v", cached)
	}
	if got := ctrl.SelectedTab(); got != "tab_T_POPUP" {
		t.Fatalf("expected single remaining tab tab_T_POPUP auto-selected, got %q", got)
	}
}

func TestPushTargetDiscoveryMissingTabTriggersSingleSyncPoll(t *testing.T) {
	mock := newPushDiscoveryMockCDP(t, false)
	ctrl := newPushTestController(t, mock)
	ctx := context.Background()

	if _, err := ctrl.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	mock.resetCounts()

	_, _, err := ctrl.Page(ctx, "tab_MISSING", false)
	if err == nil {
		t.Fatalf("expected TAB_SELECTION_REQUIRED error for missing tab")
	}
	var ce *errs.ControlError
	if !errors.As(err, &ce) || ce.Code != "TAB_SELECTION_REQUIRED" {
		t.Fatalf("expected TAB_SELECTION_REQUIRED, got %v", err)
	}
	if got := mock.count("Target.getTargets"); got != 1 {
		t.Fatalf("missing tabID Page() Target.getTargets = %d, want 1", got)
	}
}

func TestPushTargetDiscoveryDisconnectResetsAndFallbackWorks(t *testing.T) {
	// 1. Disconnect resets TargetDiscoveryActive.
	mock := newPushDiscoveryMockCDP(t, false)
	ctrl := newPushTestController(t, mock)
	ctx := context.Background()

	if _, err := ctrl.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if !ctrl.TargetDiscoveryActive() {
		t.Fatalf("expected TargetDiscoveryActive() == true")
	}
	ctrl.Disconnect()
	if ctrl.TargetDiscoveryActive() {
		t.Fatalf("expected TargetDiscoveryActive() == false after Disconnect")
	}

	// 2. Fallback when Target.setDiscoverTargets is rejected.
	fbMock := newPushDiscoveryMockCDP(t, true)
	fbCtrl := newPushTestController(t, fbMock)
	if _, err := fbCtrl.Connect(ctx); err != nil {
		t.Fatalf("fallback Connect: %v", err)
	}
	if fbCtrl.TargetDiscoveryActive() {
		t.Fatalf("expected TargetDiscoveryActive() == false when Target.setDiscoverTargets fails")
	}
	fbMock.resetCounts()
	if _, tabID, err := fbCtrl.Page(ctx, "", false); err != nil || tabID != "tab_T1" {
		t.Fatalf("fallback Page: tabID=%q err=%v", tabID, err)
	}
	if got := fbMock.count("Target.getTargets"); got != 1 {
		t.Fatalf("fallback Page Target.getTargets = %d, want 1", got)
	}
}

func TestPushTargetDiscoveryConcurrentEventsNoRace(t *testing.T) {
	mock := newPushDiscoveryMockCDP(t, false)
	ctrl := newPushTestController(t, mock)
	ctx := context.Background()

	if _, _, err := ctrl.Page(ctx, "", false); err != nil {
		t.Fatalf("initial Page: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			tid := "BG_1"
			mock.sendEvent("", "Target.targetCreated", map[string]any{
				"targetInfo": map[string]any{"targetId": tid, "type": "page", "title": "BG", "url": "https://example.test/bg"},
			})
			mock.sendEvent("", "Target.targetInfoChanged", map[string]any{
				"targetInfo": map[string]any{"targetId": tid, "type": "page", "title": "BG2", "url": "https://example.test/bg2"},
			})
			mock.sendEvent("", "Target.targetDestroyed", map[string]any{"targetId": tid})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			if _, _, err := ctrl.Page(ctx, "tab_T1", false); err != nil {
				t.Errorf("concurrent Page(tab_T1): %v", err)
				return
			}
		}
	}()
	wg.Wait()
}

func TestSyncPagesClearsLastSnapshotAndPreservesSingleTabSelection(t *testing.T) {
	mock := newPushDiscoveryMockCDP(t, true)
	mock.mu.Lock()
	mock.targets = []map[string]any{
		{"targetId": "T1", "type": "page", "title": "Main", "url": "https://example.test/main"},
		{"targetId": "T2", "type": "page", "title": "Secondary", "url": "https://example.test/secondary"},
	}
	mock.mu.Unlock()

	ctrl := newPushTestController(t, mock)
	ctx := context.Background()

	ps, tabID, err := ctrl.Page(ctx, "tab_T1", false)
	if err != nil {
		t.Fatalf("Page(tab_T1): %v", err)
	}
	if tabID != "tab_T1" {
		t.Fatalf("tabID = %q, want tab_T1", tabID)
	}
	if _, _, _, err := ctrl.EventsForPage(ctx, ps, tabID); err != nil {
		t.Fatalf("EventsForPage: %v", err)
	}
	if _, err := ctrl.Flow(ctx, browser.FlowArgs{TabID: tabID, Operation: "capture"}); err != nil {
		t.Fatalf("Flow capture: %v", err)
	}
	if _, err := ctrl.Snapshot(ctx, browser.SnapshotOptions{TabID: tabID}); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if cached, err := ctrl.CurrentSnapshotForPage(ctx, ps, tabID); err != nil || cached == nil {
		t.Fatalf("expected cached snapshot before SyncPages, got cached=%v err=%v", cached, err)
	}

	// Remove T1 on the browser side without push events, then reconcile via SyncPages.
	mock.mu.Lock()
	mock.targets = []map[string]any{
		{"targetId": "T2", "type": "page", "title": "Secondary Updated", "url": "https://example.test/secondary-updated"},
	}
	mock.mu.Unlock()

	targets, err := ctrl.SyncPages(ctx)
	if err != nil {
		t.Fatalf("SyncPages: %v", err)
	}
	if len(targets) != 1 || targets[0].TargetID != "T2" {
		t.Fatalf("expected only T2 after SyncPages, got %#v", targets)
	}
	if cached, err := ctrl.CurrentSnapshotForPage(ctx, ps, tabID); err != nil || cached != nil {
		t.Fatalf("expected stale snapshot for removed tab_T1 to be cleared by SyncPages, got cached=%#v err=%v", cached, err)
	}
	if got := ctrl.SelectedTab(); got != "tab_T2" {
		t.Fatalf("expected single remaining tab tab_T2 auto-selected, got %q", got)
	}
}

