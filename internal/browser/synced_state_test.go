package browser_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rendoarsandi/chrome-control/internal/browser"
	"github.com/rendoarsandi/chrome-control/internal/config"
)

type syncedMockCDP struct {
	server *httptest.Server
	rtt    time.Duration

	mu                       sync.Mutex
	conn                     *websocket.Conn
	writeMu                  *sync.Mutex
	targets                  []map[string]any
	nextTargetID             int
	nextCtxID                int
	methodCounts             map[string]int
	rejectSetDiscoverTargets bool
	discoverTargets          bool
}

func newSyncedMockCDP(t *testing.T, rtt time.Duration) *syncedMockCDP {
	t.Helper()
	m := &syncedMockCDP{
		rtt: rtt,
		targets: []map[string]any{
			{"targetId": "T1", "type": "page", "title": "Main", "url": "https://example.test/page"},
		},
		nextTargetID: 1,
		nextCtxID:    100,
		methodCounts: make(map[string]int),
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
				m.mu.Lock()
				m.methodCounts[req.Method]++
				m.mu.Unlock()

				resp := m.handle(conn, &writeMu, req.ID, req.SessionID, req.Method, req.Params)

				writeMu.Lock()
				_ = conn.WriteJSON(resp)
				writeMu.Unlock()
			}()
		}
	})

	m.server = httptest.NewServer(mux)
	t.Cleanup(m.server.Close)
	return m
}

func (m *syncedMockCDP) resetCounts() {
	m.mu.Lock()
	m.methodCounts = make(map[string]int)
	m.mu.Unlock()
}

func (m *syncedMockCDP) count(method string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.methodCounts[method]
}

func (m *syncedMockCDP) handle(conn *websocket.Conn, writeMu *sync.Mutex, id int64, sessionID, method string, params map[string]any) map[string]any {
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
		if !reject {
			m.discoverTargets = true
		}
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
	case "Target.createTarget":
		targetURL, _ := params["url"].(string)
		if targetURL == "" {
			targetURL = "about:blank"
		}
		m.mu.Lock()
		m.nextTargetID++
		tid := fmt.Sprintf("T%d", m.nextTargetID)
		info := map[string]any{
			"targetId": tid,
			"type":     "page",
			"title":    "NewTab",
			"url":      targetURL,
		}
		m.targets = append(m.targets, info)
		push := m.discoverTargets
		m.mu.Unlock()
		if push {
			writeMu.Lock()
			_ = conn.WriteJSON(map[string]any{
				"method": "Target.targetCreated",
				"params": map[string]any{"targetInfo": info},
			})
			writeMu.Unlock()
		}
		resp["result"] = map[string]any{"targetId": tid}
	case "Target.attachToTarget":
		tid, _ := params["targetId"].(string)
		resp["result"] = map[string]any{"sessionId": "S_" + tid}
	case "Target.activateTarget",
		"Page.enable",
		"Page.bringToFront",
		"DOM.enable",
		"Accessibility.enable",
		"Network.enable",
		"Runtime.enable",
		"Runtime.releaseObject",
		"Page.setInterceptFileChooserDialog",
		"Input.dispatchMouseEvent",
		"Input.dispatchKeyEvent",
		"Input.insertText":
		resp["result"] = map[string]any{}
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
		if strings.Contains(expr, "n && n.isConnected ? n : null") {
			resp["result"] = map[string]any{"result": map[string]any{"type": "object", "objectId": "OBJ_NODE_0"}}
			return resp
		}
		if strings.Contains(expr, "chrome-control.observation") {
			data := map[string]any{
				"stamp":              "stamp_0",
				"title":              "Main",
				"text":               "Body text.",
				"text_truncated":     false,
				"elements_truncated": false,
				"elements": []map[string]any{
					{"index": 0, "tag": "button", "role": "button", "name": "Submit", "disabled": false, "in_viewport": true},
				},
			}
			resp["result"] = map[string]any{"result": map[string]any{"type": "object", "value": data}}
			return resp
		}
		resp["result"] = map[string]any{"result": map[string]any{"type": "number", "value": 42}}
	case "Runtime.callFunctionOn":
		fn, _ := params["functionDeclaration"].(string)
		if strings.Contains(fn, "checkStabilityMs") {
			resp["result"] = map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{
				"ok": true, "x": 100.0, "y": 200.0, "left": 80.0, "top": 180.0, "width": 40.0, "height": 40.0,
			}}}
			return resp
		}
		resp["result"] = map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{"ok": true}}}
	default:
		resp["result"] = map[string]any{}
	}
	return resp
}

func newSyncedBenchController(t *testing.T, mock *syncedMockCDP) (*browser.BrowserController, string) {
	t.Helper()
	cfg := config.Config{
		Endpoint:       mock.server.URL,
		ActionTimeout:  5000,
		RequestTimeout: 10000,
		SnapshotFormat: "json",
	}
	ctrl := browser.NewController(cfg, browser.Options{})
	t.Cleanup(func() { ctrl.Disconnect() })

	ctx := context.Background()
	if _, err := ctrl.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	tabs, err := ctrl.Tabs(ctx)
	if err != nil {
		t.Fatalf("Tabs: %v", err)
	}
	tabID := tabs[0].TabID
	if _, err := ctrl.SelectTab(ctx, tabID); err != nil {
		t.Fatalf("SelectTab warmup: %v", err)
	}
	return ctrl, tabID
}

// TestSyncedPageStateRPCCounts verifies exact Target.getTargets and Target.activateTarget
// counts across all audited browser flows in both push-discovery mode (0 steady-state
// Target.getTargets calls) and fallback polling mode.
func TestSyncedPageStateRPCCounts(t *testing.T) {
	ctx := context.Background()

	modes := []struct {
		name           string
		rejectDiscover bool
		wantSingle     int
		wantActionObs  int
		wantNewTab     int
	}{
		{name: "push_discovery", rejectDiscover: false, wantSingle: 0, wantActionObs: 0, wantNewTab: 0},
		{name: "fallback_polling", rejectDiscover: true, wantSingle: 1, wantActionObs: 2, wantNewTab: 1},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			newMock := func(t *testing.T) *syncedMockCDP {
				m := newSyncedMockCDP(t, 0)
				m.rejectSetDiscoverTargets = mode.rejectDiscover
				return m
			}

			t.Run("SelectTab", func(t *testing.T) {
				mock := newMock(t)
				ctrl, tabID := newSyncedBenchController(t, mock)
				mock.resetCounts()

				snap, err := ctrl.SelectTab(ctx, tabID)
				if err != nil {
					t.Fatalf("SelectTab: %v", err)
				}
				if snap["tab_id"] != tabID {
					t.Fatalf("expected tab_id=%s, got %#v", tabID, snap["tab_id"])
				}
				if got := mock.count("Target.getTargets"); got != mode.wantSingle {
					t.Fatalf("SelectTab Target.getTargets = %d, want %d", got, mode.wantSingle)
				}
				if got := mock.count("Target.activateTarget"); got != 1 {
					t.Fatalf("SelectTab Target.activateTarget = %d, want 1", got)
				}
			})

			t.Run("NewTab", func(t *testing.T) {
				mock := newMock(t)
				ctrl, _ := newSyncedBenchController(t, mock)
				mock.resetCounts()

				snap, err := ctrl.NewTab(ctx, "about:blank")
				if err != nil {
					t.Fatalf("NewTab: %v", err)
				}
				if snap["tab_id"] == "" {
					t.Fatalf("expected non-empty tab_id in snapshot: %#v", snap)
				}
				if got := mock.count("Target.getTargets"); got != mode.wantNewTab {
					t.Fatalf("NewTab Target.getTargets = %d, want %d", got, mode.wantNewTab)
				}
				if got := mock.count("Target.activateTarget"); got != 1 {
					t.Fatalf("NewTab Target.activateTarget = %d, want 1", got)
				}
			})

			t.Run("EvaluateWithSnapshot", func(t *testing.T) {
				mock := newMock(t)
				ctrl, tabID := newSyncedBenchController(t, mock)
				mock.resetCounts()

				out, err := ctrl.Evaluate(ctx, tabID, "", "42", true)
				if err != nil {
					t.Fatalf("Evaluate: %v", err)
				}
				if out["snapshot"] == nil {
					t.Fatalf("expected snapshot in Evaluate output: %#v", out)
				}
				if got := mock.count("Target.getTargets"); got != mode.wantSingle {
					t.Fatalf("Evaluate Target.getTargets = %d, want %d", got, mode.wantSingle)
				}
				if got := mock.count("Target.activateTarget"); got != 0 {
					t.Fatalf("Evaluate Target.activateTarget = %d, want 0", got)
				}
			})

			t.Run("EventsForPageAndEnsureRuntimeEnabledForPage", func(t *testing.T) {
				mock := newMock(t)
				ctrl, tabID := newSyncedBenchController(t, mock)
				mock.resetCounts()

				ps, id, err := ctrl.Page(ctx, tabID, false)
				if err != nil {
					t.Fatalf("Page: %v", err)
				}
				eid, stream, newlyStarted, err := ctrl.EventsForPage(ctx, ps, id)
				if err != nil {
					t.Fatalf("EventsForPage: %v", err)
				}
				if eid != tabID || stream == nil || !newlyStarted {
					t.Fatalf("unexpected EventsForPage result: id=%q stream=%v newlyStarted=%v", eid, stream != nil, newlyStarted)
				}
				if err := ctrl.EnsureRuntimeEnabledForPage(ctx, ps); err != nil {
					t.Fatalf("EnsureRuntimeEnabledForPage: %v", err)
				}
				if got := mock.count("Target.getTargets"); got != mode.wantSingle {
					t.Fatalf("EventsForPage+EnsureRuntimeEnabledForPage Target.getTargets = %d, want %d", got, mode.wantSingle)
				}
				if got := mock.count("Target.activateTarget"); got != 0 {
					t.Fatalf("EventsForPage+EnsureRuntimeEnabledForPage Target.activateTarget = %d, want 0", got)
				}
				if got := mock.count("Runtime.enable"); got != 1 {
					t.Fatalf("Runtime.enable = %d, want 1", got)
				}
			})

			t.Run("WaitForLoadStateNetworkIdle", func(t *testing.T) {
				mock := newMock(t)
				ctrl, tabID := newSyncedBenchController(t, mock)
				mock.resetCounts()

				res, err := ctrl.WaitForLoadState(ctx, tabID, "networkidle")
				if err != nil {
					t.Fatalf("WaitForLoadState: %v", err)
				}
				if res["loaded"] != true {
					t.Fatalf("expected loaded=true, got %#v", res)
				}
				if got := mock.count("Target.getTargets"); got != mode.wantSingle {
					t.Fatalf("WaitForLoadState(networkidle) Target.getTargets = %d, want %d", got, mode.wantSingle)
				}
				if got := mock.count("Target.activateTarget"); got != 0 {
					t.Fatalf("WaitForLoadState(networkidle) Target.activateTarget = %d, want 0", got)
				}
			})

			t.Run("WaitForNetworkIdle", func(t *testing.T) {
				mock := newMock(t)
				ctrl, tabID := newSyncedBenchController(t, mock)
				ps, id, err := ctrl.Page(ctx, tabID, false)
				if err != nil {
					t.Fatalf("Page: %v", err)
				}
				mock.resetCounts()

				res, err := ctrl.WaitFor(ctx, ps, &browser.WaitCondition{
					NetworkIdle: true,
					IdleMS:      100,
					TimeoutMS:   2000,
				}, id)
				if err != nil {
					t.Fatalf("WaitFor: %v", err)
				}
				if res["matched"] != true {
					t.Fatalf("expected matched=true, got %#v", res)
				}
				if got := mock.count("Target.getTargets"); got != 0 {
					t.Fatalf("WaitFor(network_idle) Target.getTargets = %d, want 0", got)
				}
			})

			t.Run("ActionAndScreenshotFromSynced", func(t *testing.T) {
				mock := newMock(t)
				ctrl, tabID := newSyncedBenchController(t, mock)
				mock.resetCounts()

				if _, err := ctrl.Action(ctx, "press", browser.ActionArgs{
					TabID: tabID,
					Key:   "Enter",
				}); err != nil {
					t.Fatalf("Action: %v", err)
				}
				data, _, err := ctrl.ScreenshotFromSynced(ctx, browser.ScreenshotOptions{TabID: tabID})
				if err != nil {
					t.Fatalf("ScreenshotFromSynced: %v", err)
				}
				if data == "" {
					t.Fatalf("expected non-empty screenshot data")
				}
				if got := mock.count("Target.getTargets"); got != mode.wantActionObs {
					t.Fatalf("Action+ScreenshotFromSynced Target.getTargets = %d, want %d", got, mode.wantActionObs)
				}
				if got := mock.count("Target.activateTarget"); got != 0 {
					t.Fatalf("Action+ScreenshotFromSynced Target.activateTarget = %d, want 0", got)
				}
			})

			t.Run("BatchAndScreenshotFromSynced", func(t *testing.T) {
				mock := newMock(t)
				ctrl, tabID := newSyncedBenchController(t, mock)
				mock.resetCounts()

				if _, err := ctrl.Batch(ctx, tabID, []browser.PlannedAction{
					{Action: "press", Key: "Enter"},
				}, nil, true); err != nil {
					t.Fatalf("Batch: %v", err)
				}
				data, _, err := ctrl.ScreenshotFromSynced(ctx, browser.ScreenshotOptions{TabID: tabID})
				if err != nil {
					t.Fatalf("ScreenshotFromSynced: %v", err)
				}
				if data == "" {
					t.Fatalf("expected non-empty screenshot data")
				}
				if got := mock.count("Target.getTargets"); got != mode.wantActionObs {
					t.Fatalf("Batch+ScreenshotFromSynced Target.getTargets = %d, want %d", got, mode.wantActionObs)
				}
			})
		})
	}
}

func TestSyncedPageState20msRTTBenchmark(t *testing.T) {
	const rtt = 20 * time.Millisecond
	ctx := context.Background()

	type flowResult struct {
		name           string
		getTargets     int
		activateTarget int
		wantGetTargets int
		wantActivate   int
		elapsed        time.Duration
	}

	modes := []struct {
		name           string
		rejectDiscover bool
		wantSingle     int
		wantActionObs  int
		wantNewTab     int
	}{
		{name: "push_discovery", rejectDiscover: false, wantSingle: 0, wantActionObs: 0, wantNewTab: 0},
		{name: "fallback_polling", rejectDiscover: true, wantSingle: 1, wantActionObs: 2, wantNewTab: 1},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			newMock := func(t *testing.T) *syncedMockCDP {
				m := newSyncedMockCDP(t, rtt)
				m.rejectSetDiscoverTargets = mode.rejectDiscover
				return m
			}
			var results []flowResult

			// 1. SelectTab
			{
				mock := newMock(t)
				ctrl, tabID := newSyncedBenchController(t, mock)
				mock.resetCounts()
				start := time.Now()
				if _, err := ctrl.SelectTab(ctx, tabID); err != nil {
					t.Fatalf("SelectTab: %v", err)
				}
				results = append(results, flowResult{
					name:           "SelectTab",
					getTargets:     mock.count("Target.getTargets"),
					activateTarget: mock.count("Target.activateTarget"),
					wantGetTargets: mode.wantSingle,
					wantActivate:   1,
					elapsed:        time.Since(start),
				})
			}

			// 2. NewTab
			{
				mock := newMock(t)
				ctrl, _ := newSyncedBenchController(t, mock)
				mock.resetCounts()
				start := time.Now()
				if _, err := ctrl.NewTab(ctx, "about:blank"); err != nil {
					t.Fatalf("NewTab: %v", err)
				}
				results = append(results, flowResult{
					name:           "NewTab",
					getTargets:     mock.count("Target.getTargets"),
					activateTarget: mock.count("Target.activateTarget"),
					wantGetTargets: mode.wantNewTab,
					wantActivate:   1,
					elapsed:        time.Since(start),
				})
			}

			// 3. Evaluate with snapshot
			{
				mock := newMock(t)
				ctrl, tabID := newSyncedBenchController(t, mock)
				mock.resetCounts()
				start := time.Now()
				if _, err := ctrl.Evaluate(ctx, tabID, "", "42", true); err != nil {
					t.Fatalf("Evaluate: %v", err)
				}
				results = append(results, flowResult{
					name:           "Evaluate(snapshot=true)",
					getTargets:     mock.count("Target.getTargets"),
					activateTarget: mock.count("Target.activateTarget"),
					wantGetTargets: mode.wantSingle,
					wantActivate:   0,
					elapsed:        time.Since(start),
				})
			}

			// 4. Console messages (Page + EventsForPage + EnsureRuntimeEnabledForPage)
			{
				mock := newMock(t)
				ctrl, tabID := newSyncedBenchController(t, mock)
				mock.resetCounts()
				start := time.Now()
				ps, id, err := ctrl.Page(ctx, tabID, false)
				if err != nil {
					t.Fatalf("Page: %v", err)
				}
				if _, _, _, err := ctrl.EventsForPage(ctx, ps, id); err != nil {
					t.Fatalf("EventsForPage: %v", err)
				}
				if err := ctrl.EnsureRuntimeEnabledForPage(ctx, ps); err != nil {
					t.Fatalf("EnsureRuntimeEnabledForPage: %v", err)
				}
				results = append(results, flowResult{
					name:           "ConsoleMessages(Events+Runtime)",
					getTargets:     mock.count("Target.getTargets"),
					activateTarget: mock.count("Target.activateTarget"),
					wantGetTargets: mode.wantSingle,
					wantActivate:   0,
					elapsed:        time.Since(start),
				})
			}

			// 5. WaitForLoadState("networkidle")
			{
				mock := newMock(t)
				ctrl, tabID := newSyncedBenchController(t, mock)
				if _, _, _, err := ctrl.Events(ctx, tabID); err != nil {
					t.Fatalf("Events warmup: %v", err)
				}
				time.Sleep(550 * time.Millisecond)
				mock.resetCounts()
				start := time.Now()
				if _, err := ctrl.WaitForLoadState(ctx, tabID, "networkidle"); err != nil {
					t.Fatalf("WaitForLoadState: %v", err)
				}
				results = append(results, flowResult{
					name:           "WaitForLoadState(networkidle)",
					getTargets:     mock.count("Target.getTargets"),
					activateTarget: mock.count("Target.activateTarget"),
					wantGetTargets: mode.wantSingle,
					wantActivate:   0,
					elapsed:        time.Since(start),
				})
			}

			// 6. Action + ScreenshotFromSynced (observedResult pattern)
			{
				mock := newMock(t)
				ctrl, tabID := newSyncedBenchController(t, mock)
				mock.resetCounts()
				start := time.Now()
				if _, err := ctrl.Action(ctx, "press", browser.ActionArgs{
					TabID: tabID,
					Key:   "Enter",
				}); err != nil {
					t.Fatalf("Action: %v", err)
				}
				if _, _, err := ctrl.ScreenshotFromSynced(ctx, browser.ScreenshotOptions{TabID: tabID}); err != nil {
					t.Fatalf("ScreenshotFromSynced: %v", err)
				}
				results = append(results, flowResult{
					name:           "Action+Screenshot",
					getTargets:     mock.count("Target.getTargets"),
					activateTarget: mock.count("Target.activateTarget"),
					wantGetTargets: mode.wantActionObs,
					wantActivate:   0,
					elapsed:        time.Since(start),
				})
			}

			for _, r := range results {
				t.Logf("[%s] %-34s getTargets=%d activateTarget=%d elapsed=%v", mode.name, r.name, r.getTargets, r.activateTarget, r.elapsed.Round(time.Millisecond))
				if r.getTargets != r.wantGetTargets {
					t.Errorf("%s: Target.getTargets = %d, want %d", r.name, r.getTargets, r.wantGetTargets)
				}
				if r.activateTarget != r.wantActivate {
					t.Errorf("%s: Target.activateTarget = %d, want %d", r.name, r.activateTarget, r.wantActivate)
				}
			}
		})
	}
}
