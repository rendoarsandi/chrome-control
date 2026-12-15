package browser_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/rendoarsandi/chrome-control/internal/errs"
)

type concurrentMockCDP struct {
	server *httptest.Server
	rtt    time.Duration

	mu               sync.Mutex
	frameCount       int
	methodCounts     map[string]int
	evalByContext    map[int]int
	frameDelays      map[int]time.Duration // contextId -> extra delay
	stampOverrides   map[int]string        // contextId -> override stamp
	destroyedCtx     map[int]bool          // contextId -> execution context destroyed
	clearedNodes     map[int]int           // contextId -> ClearNodesJS calls
	mountedAnnot     int
	unmountedAnnot   int
	failPrimaryCount int
	nextCtxID        int
	frameToCtx       map[string]int
	ctxToFrameIdx    map[int]int

	inFlight        atomic.Int64
	maxInFlight     atomic.Int64
	totalCalls      atomic.Int64
	collectDOMCalls atomic.Int64
	evalExprBytes   atomic.Int64
}

func newConcurrentMockCDP(tb testing.TB, frameCount int, rtt time.Duration) *concurrentMockCDP {
	tb.Helper()
	m := &concurrentMockCDP{
		rtt:            rtt,
		frameCount:     frameCount,
		methodCounts:   make(map[string]int),
		evalByContext:  make(map[int]int),
		frameDelays:    make(map[int]time.Duration),
		stampOverrides: make(map[int]string),
		destroyedCtx:   make(map[int]bool),
		clearedNodes:   make(map[int]int),
		nextCtxID:      100,
		frameToCtx:     make(map[string]int),
		ctxToFrameIdx:  make(map[int]int),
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

			// Handle each CDP request concurrently to simulate a multiplexed transport.
			go func() {
				cur := m.inFlight.Add(1)
				for {
					prev := m.maxInFlight.Load()
					if cur <= prev || m.maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				m.totalCalls.Add(1)
				m.mu.Lock()
				m.methodCounts[req.Method]++
				m.mu.Unlock()

				resp := m.handle(req.ID, req.SessionID, req.Method, req.Params)
				m.inFlight.Add(-1)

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

func (m *concurrentMockCDP) resetMetrics() {
	m.mu.Lock()
	m.methodCounts = make(map[string]int)
	m.evalByContext = make(map[int]int)
	m.mu.Unlock()
	m.maxInFlight.Store(0)
	m.totalCalls.Store(0)
	m.collectDOMCalls.Store(0)
	m.evalExprBytes.Store(0)
}

func (m *concurrentMockCDP) count(method string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.methodCounts[method]
}

func (m *concurrentMockCDP) handle(id int64, sessionID, method string, params map[string]any) map[string]any {
	delay := m.rtt
	if method == "Runtime.evaluate" {
		if cid, ok := params["contextId"].(float64); ok {
			m.mu.Lock()
			if extra, exists := m.frameDelays[int(cid)]; exists {
				delay += extra
			}
			m.mu.Unlock()
		}
	}
	if delay > 0 {
		time.Sleep(delay)
	}

	resp := map[string]any{"id": id}
	if sessionID != "" {
		resp["sessionId"] = sessionID
	}

	switch method {
	case "Target.getTargets":
		resp["result"] = map[string]any{
			"targetInfos": []map[string]any{
				{"targetId": "T1", "type": "page", "title": "MultiFrame", "url": "https://example.test/page"},
			},
		}
	case "Target.activateTarget", "Page.enable", "DOM.enable", "Accessibility.enable", "Page.setInterceptFileChooserDialog", "Input.dispatchMouseEvent", "Input.dispatchKeyEvent", "Input.insertText":
		resp["result"] = map[string]any{}
	case "Target.attachToTarget":
		resp["result"] = map[string]any{"sessionId": "S_T1"}
	case "Page.getFrameTree":
		children := make([]map[string]any, 0, m.frameCount-1)
		for i := 1; i < m.frameCount; i++ {
			children = append(children, map[string]any{
				"frame": map[string]any{
					"id":       fmt.Sprintf("F_%d", i),
					"parentId": "F_0",
					"url":      fmt.Sprintf("https://example.test/frame/%d", i),
					"name":     fmt.Sprintf("sub_%d", i),
				},
			})
		}
		resp["result"] = map[string]any{
			"frameTree": map[string]any{
				"frame": map[string]any{
					"id":  "F_0",
					"url": "https://example.test/page",
				},
				"childFrames": children,
			},
		}
	case "Page.createIsolatedWorld":
		frameID, _ := params["frameId"].(string)
		m.mu.Lock()
		m.nextCtxID++
		cid := m.nextCtxID
		m.frameToCtx[frameID] = cid
		var fidx int
		_, _ = fmt.Sscanf(frameID, "F_%d", &fidx)
		m.ctxToFrameIdx[cid] = fidx
		m.mu.Unlock()
		resp["result"] = map[string]any{"executionContextId": cid}
	case "Accessibility.getFullAXTree":
		resp["result"] = map[string]any{
			"nodes": []map[string]any{
				{"nodeId": "1", "role": map[string]any{"value": "RootWebArea"}, "name": map[string]any{"value": "MultiFrame"}, "childIds": []string{"2"}},
				{"nodeId": "2", "role": map[string]any{"value": "button"}, "name": map[string]any{"value": "Action"}},
			},
		}
	case "Page.captureScreenshot":
		resp["result"] = map[string]any{"data": base64.StdEncoding.EncodeToString([]byte("FAKEJPEG"))}
	case "Page.getLayoutMetrics":
		resp["result"] = map[string]any{
			"cssContentSize":    map[string]any{"x": 0, "y": 0, "width": 400, "height": 800},
			"contentSize":       map[string]any{"width": 400, "height": 800},
			"cssVisualViewport": map[string]any{"pageX": 0, "pageY": 0, "clientWidth": 400, "clientHeight": 800},
		}
	case "Runtime.evaluate":
		expr, _ := params["expression"].(string)
		m.evalExprBytes.Add(int64(len(expr)))
		cid := 0
		if f, ok := params["contextId"].(float64); ok {
			cid = int(f)
		}
		m.mu.Lock()
		m.evalByContext[cid]++
		fidx := m.ctxToFrameIdx[cid]
		destroyed := m.destroyedCtx[cid]
		overrideStamp, hasOverride := m.stampOverrides[cid]
		failPrimary := m.failPrimaryCount > 0 && fidx == 0 && strings.Contains(expr, "tracker.nodes = nodes")
		if failPrimary {
			m.failPrimaryCount--
		}
		m.mu.Unlock()

		if destroyed || failPrimary {
			resp["error"] = map[string]any{"code": -32000, "message": "Cannot find context with specified id"}
			return resp
		}

		if strings.Contains(expr, "document.readyState") {
			resp["result"] = map[string]any{"result": map[string]any{"type": "string", "value": "complete"}}
			return resp
		}
		if strings.Contains(expr, "data-chrome-control-som") {
			m.mu.Lock()
			if strings.Contains(expr, "badge.textContent") {
				m.mountedAnnot++
				m.mu.Unlock()
				resp["result"] = map[string]any{"result": map[string]any{"type": "number", "value": 2}}
				return resp
			}
			m.unmountedAnnot++
			m.mu.Unlock()
			resp["result"] = map[string]any{"result": map[string]any{"type": "undefined"}}
			return resp
		}
		if strings.Contains(expr, "tracker.nodes = null") {
			m.mu.Lock()
			m.clearedNodes[cid]++
			m.mu.Unlock()
			resp["result"] = map[string]any{"result": map[string]any{"type": "undefined"}}
			return resp
		}
		if strings.Contains(expr, "n && n.isConnected ? n : null") {
			resp["result"] = map[string]any{"result": map[string]any{"type": "object", "objectId": fmt.Sprintf("OBJ_NODE_%d", fidx)}}
			return resp
		}
		if strings.Contains(expr, "tracker.stamp(tracker.nodes)") {
			stamp := fmt.Sprintf("stamp_%d", fidx)
			if hasOverride {
				stamp = overrideStamp
			}
			resp["result"] = map[string]any{"result": map[string]any{"type": "string", "value": stamp}}
			return resp
		}
		if strings.Contains(expr, "chrome-control.observation") {
			m.collectDOMCalls.Add(1)
			data := map[string]any{
				"stamp":              fmt.Sprintf("stamp_%d", fidx),
				"title":              "MultiFrame",
				"text":               fmt.Sprintf("Frame %d body text content.", fidx),
				"text_truncated":     false,
				"elements_truncated": false,
				"elements": []map[string]any{
					{"index": 0, "tag": "button", "role": "button", "name": fmt.Sprintf("Btn %d-0", fidx), "disabled": false, "in_viewport": true},
					{"index": 1, "tag": "input", "role": "textbox", "name": fmt.Sprintf("Input %d-1", fidx), "disabled": false, "in_viewport": true, "value": ""},
				},
			}
			resp["result"] = map[string]any{"result": map[string]any{"type": "object", "value": data}}
			return resp
		}
		resp["result"] = map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{"ok": true}}}
	case "Runtime.callFunctionOn":
		fn, _ := params["functionDeclaration"].(string)
		if strings.Contains(fn, "checkStabilityMs") {
			resp["result"] = map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{
				"ok": true, "x": 100.0, "y": 200.0, "left": 80.0, "top": 180.0, "width": 40.0, "height": 40.0,
			}}}
			return resp
		}
		if strings.Contains(fn, "clientLeft") {
			resp["result"] = map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{"ok": true, "ox": 0.0, "oy": 0.0}}}
			return resp
		}
		resp["result"] = map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{"ok": true}}}
	default:
		resp["result"] = map[string]any{}
	}
	return resp
}

func newBenchController(tb testing.TB, mock *concurrentMockCDP) (*browser.BrowserController, string) {
	return newBenchControllerWithFormat(tb, mock, "json")
}

func newBenchControllerWithFormat(tb testing.TB, mock *concurrentMockCDP, snapshotFormat string) (*browser.BrowserController, string) {
	tb.Helper()
	cfg := config.Config{
		Endpoint:       mock.server.URL,
		ActionTimeout:  5000,
		RequestTimeout: 10000,
		SnapshotFormat: snapshotFormat,
	}
	ctrl := browser.NewController(cfg, browser.Options{})
	tb.Cleanup(func() { ctrl.Disconnect() })

	ctx := context.Background()
	if _, err := ctrl.Connect(ctx); err != nil {
		tb.Fatalf("connect failed: %v", err)
	}
	tabs, err := ctrl.Tabs(ctx)
	if err != nil || len(tabs) == 0 {
		tb.Fatalf("tabs failed: %v %#v", err, tabs)
	}
	tabID := tabs[0].TabID
	if _, err := ctrl.SelectTab(ctx, tabID); err != nil {
		tb.Fatalf("select tab failed: %v", err)
	}
	return ctrl, tabID
}

func TestSingleRTTParallelSnapshot10FramesWarm(t *testing.T) {
	mock := newConcurrentMockCDP(t, 10, 20*time.Millisecond)
	ctrl, tabID := newBenchController(t, mock)
	ctx := context.Background()

	// Warm up isolated worlds with an initial snapshot.
	if _, err := ctrl.Snapshot(ctx, browser.SnapshotOptions{TabID: tabID, Format: "json"}); err != nil {
		t.Fatalf("warmup snapshot failed: %v", err)
	}

	mock.resetMetrics()
	start := time.Now()
	snap, err := ctrl.Snapshot(ctx, browser.SnapshotOptions{TabID: tabID, Format: "json"})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("warm snapshot failed: %v", err)
	}

	t.Logf("10-frame warm Snapshot: elapsed=%v totalCalls=%d maxInFlight=%d evalCalls=%d",
		elapsed, mock.totalCalls.Load(), mock.maxInFlight.Load(), mock.count("Runtime.evaluate"))

	if elapsed >= 250*time.Millisecond {
		t.Fatalf("expected 10-frame warm Snapshot < 250ms, got %v", elapsed)
	}
	if got := mock.totalCalls.Load(); got > 15 {
		t.Fatalf("expected <= 15 total CDP calls, got %d", got)
	}
	if got := mock.count("Runtime.evaluate"); got != 10 {
		t.Fatalf("expected exactly 10 Runtime.evaluate calls (1 per warm frame), got %d", got)
	}
	if got := mock.count("Runtime.callFunctionOn"); got != 0 {
		t.Fatalf("expected 0 Runtime.callFunctionOn calls during DOM collection, got %d", got)
	}
	if got := mock.count("Runtime.releaseObject"); got != 0 {
		t.Fatalf("expected 0 Runtime.releaseObject calls during DOM collection, got %d", got)
	}
	if got := mock.count("Runtime.enable"); got != 0 {
		t.Fatalf("expected 0 Runtime.enable calls, got %d", got)
	}
	if got := mock.maxInFlight.Load(); got <= 1 || got > 8 {
		t.Fatalf("expected 1 < max_in_flight <= 8, got %d", got)
	}

	// Verify deterministic frame_0..frame_9 ordering and e1..e20 sequential refs.
	frames, _ := snap["frames"].([]map[string]any)
	if len(frames) != 10 {
		t.Fatalf("expected 10 frames, got %d", len(frames))
	}
	for i, f := range frames {
		want := fmt.Sprintf("frame_%d", i)
		if f["frame_id"] != want {
			t.Fatalf("frame[%d] frame_id = %v, want %s", i, f["frame_id"], want)
		}
	}
	elements, _ := snap["elements"].([]map[string]any)
	if len(elements) != 20 {
		t.Fatalf("expected 20 elements, got %d", len(elements))
	}
	snapID, _ := snap["snapshot_id"].(string)
	for i, el := range elements {
		wantRef := fmt.Sprintf("%s:e%d", snapID, i+1)
		if el["ref"] != wantRef {
			t.Fatalf("element[%d] ref = %v, want %s", i, el["ref"], wantRef)
		}
		wantFrame := fmt.Sprintf("frame_%d", i/2)
		if el["frame_id"] != wantFrame {
			t.Fatalf("element[%d] frame_id = %v, want %s", i, el["frame_id"], wantFrame)
		}
	}

	// Verify MaxElements and MaxText budget enforcement and truncation flags across frames.
	budgetSnap, err := ctrl.Snapshot(ctx, browser.SnapshotOptions{
		TabID:       tabID,
		Format:      "json",
		MaxElements: 5,
		MaxText:     40,
	})
	if err != nil {
		t.Fatalf("budget snapshot failed: %v", err)
	}
	budgetEls, _ := budgetSnap["elements"].([]map[string]any)
	if len(budgetEls) != 5 {
		t.Fatalf("expected 5 elements with MaxElements=5, got %d", len(budgetEls))
	}
	budgetFrames, _ := budgetSnap["frames"].([]map[string]any)
	totalTextLen := 0
	sawElTrunc := false
	sawTextTrunc := false
	for _, f := range budgetFrames {
		if txt, ok := f["text"].(string); ok {
			totalTextLen += len(txt)
		}
		if f["elements_truncated"] == true {
			sawElTrunc = true
		}
		if f["text_truncated"] == true {
			sawTextTrunc = true
		}
	}
	if totalTextLen > 40 {
		t.Fatalf("expected total text length <= 40, got %d", totalTextLen)
	}
	if !sawElTrunc || !sawTextTrunc {
		t.Fatalf("expected both elements_truncated and text_truncated flags, got el=%v text=%v", sawElTrunc, sawTextTrunc)
	}
}

func TestSingleRTTParallelSnapshot25FramesCold(t *testing.T) {
	mock := newConcurrentMockCDP(t, 25, 20*time.Millisecond)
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
		t.Fatalf("connect failed: %v", err)
	}
	tabs, err := ctrl.Tabs(ctx)
	if err != nil || len(tabs) == 0 {
		t.Fatalf("tabs failed: %v %#v", err, tabs)
	}
	tabID := tabs[0].TabID

	mock.resetMetrics()
	start := time.Now()
	snap, err := ctrl.Snapshot(ctx, browser.SnapshotOptions{TabID: tabID, Format: "json"})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("25-frame cold snapshot failed: %v", err)
	}

	t.Logf("25-frame cold Snapshot: elapsed=%v totalCalls=%d createIsolatedWorld=%d maxInFlight=%d",
		elapsed, mock.totalCalls.Load(), mock.count("Page.createIsolatedWorld"), mock.maxInFlight.Load())

	if got := mock.count("Page.createIsolatedWorld"); got != 25 {
		t.Fatalf("expected 25 Page.createIsolatedWorld calls on cold 25-frame snapshot, got %d", got)
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("expected 25-frame cold Snapshot < 500ms, got %v", elapsed)
	}
	if got := mock.maxInFlight.Load(); got <= 1 || got > 8 {
		t.Fatalf("expected 1 < max_in_flight <= 8, got %d", got)
	}
	frames, _ := snap["frames"].([]map[string]any)
	if len(frames) != 25 {
		t.Fatalf("expected 25 frames, got %d", len(frames))
	}
}

func TestARIATreeConcurrentAndEnableOnce(t *testing.T) {
	mock := newConcurrentMockCDP(t, 8, 20*time.Millisecond)
	ctrl, tabID := newBenchController(t, mock)
	ctx := context.Background()

	// Warm up isolated worlds.
	if _, err := ctrl.Snapshot(ctx, browser.SnapshotOptions{TabID: tabID, Format: "json"}); err != nil {
		t.Fatalf("warmup snapshot failed: %v", err)
	}

	mock.resetMetrics()
	snap1, err := ctrl.Snapshot(ctx, browser.SnapshotOptions{TabID: tabID, Mode: "both", Format: "json"})
	if err != nil {
		t.Fatalf("mode=both snapshot 1 failed: %v", err)
	}
	if snap1["aria_tree"] == nil || snap1["aria_tree"] == "" {
		t.Fatalf("expected aria_tree in mode=both snapshot")
	}
	if got := mock.count("Accessibility.enable"); got != 1 {
		t.Fatalf("expected Accessibility.enable called once on first mode=both, got %d", got)
	}

	snap2, err := ctrl.Snapshot(ctx, browser.SnapshotOptions{TabID: tabID, Mode: "both", Format: "json"})
	if err != nil {
		t.Fatalf("mode=both snapshot 2 failed: %v", err)
	}
	if snap2["aria_tree"] == nil || snap2["aria_tree"] == "" {
		t.Fatalf("expected aria_tree in second mode=both snapshot")
	}
	if got := mock.count("Accessibility.enable"); got != 1 {
		t.Fatalf("expected Accessibility.enable still called only once across repeated mode=both snapshots, got %d", got)
	}
}

func TestCurrentSnapshot25FramesParallelAndCancelOnMismatch(t *testing.T) {
	mock := newConcurrentMockCDP(t, 25, 20*time.Millisecond)
	ctrl, tabID := newBenchController(t, mock)
	ctx := context.Background()

	// Populate cache with defaultSnapshotKey options (Format: "json").
	snap, err := ctrl.Snapshot(ctx, browser.SnapshotOptions{TabID: tabID, Format: "json"})
	if err != nil {
		t.Fatalf("initial snapshot failed: %v", err)
	}
	ps, id, err := ctrl.Page(ctx, tabID, false)
	if err != nil {
		t.Fatalf("resolve page failed: %v", err)
	}

	mock.resetMetrics()
	start := time.Now()
	cached, err := ctrl.CurrentSnapshotForPage(ctx, ps, id)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("CurrentSnapshotForPage failed: %v", err)
	}
	if cached == nil || cached["snapshot_id"] != snap["snapshot_id"] {
		t.Fatalf("expected CurrentSnapshotForPage cache hit")
	}
	t.Logf("25-frame CurrentSnapshotForPage hit: elapsed=%v totalCalls=%d maxInFlight=%d",
		elapsed, mock.totalCalls.Load(), mock.maxInFlight.Load())
	if elapsed >= 250*time.Millisecond {
		t.Fatalf("expected 25-frame CurrentSnapshotForPage < 250ms, got %v", elapsed)
	}
	if got := mock.maxInFlight.Load(); got <= 1 || got > 8 {
		t.Fatalf("expected 1 < max_in_flight <= 8, got %d", got)
	}

	// Now force a mismatch on frame 0 and make later frames slow; CurrentSnapshotForPage should cancel quickly.
	mock.mu.Lock()
	f0Ctx := mock.frameToCtx["F_0"]
	mock.stampOverrides[f0Ctx] = "mutated_stamp"
	for i := 8; i < 25; i++ {
		if cid := mock.frameToCtx[fmt.Sprintf("F_%d", i)]; cid > 0 {
			mock.frameDelays[cid] = 400 * time.Millisecond
		}
	}
	mock.mu.Unlock()

	mock.resetMetrics()
	cancelStart := time.Now()
	cachedAfter, err := ctrl.CurrentSnapshotForPage(ctx, ps, id)
	cancelElapsed := time.Since(cancelStart)
	if err != nil {
		t.Fatalf("CurrentSnapshotForPage after mutation returned error: %v", err)
	}
	if cachedAfter != nil {
		t.Fatalf("expected nil cache on stamp mismatch")
	}
	t.Logf("25-frame CurrentSnapshotForPage mismatch cancel: elapsed=%v evalCalls=%d",
		cancelElapsed, mock.count("Runtime.evaluate"))
	if cancelElapsed >= 200*time.Millisecond {
		t.Fatalf("expected early cancellation < 200ms, got %v", cancelElapsed)
	}
	if got := mock.count("Runtime.evaluate"); got >= 25 {
		t.Fatalf("expected remaining frame checks to be canceled before reaching 25, got %d", got)
	}
}

func TestSlowSubframeTimeoutDoesNotBlockHealthyFrames(t *testing.T) {
	mock := newConcurrentMockCDP(t, 6, 10*time.Millisecond)
	ctrl, tabID := newBenchController(t, mock)
	ctx := context.Background()

	// Warm up so frameToCtx is populated.
	if _, err := ctrl.Snapshot(ctx, browser.SnapshotOptions{TabID: tabID, Format: "json"}); err != nil {
		t.Fatalf("warmup failed: %v", err)
	}

	// Stall frame_2 beyond the 1500ms subframe timeout.
	mock.mu.Lock()
	f2Ctx := mock.frameToCtx["F_2"]
	mock.frameDelays[f2Ctx] = 2000 * time.Millisecond
	mock.mu.Unlock()

	start := time.Now()
	snap, err := ctrl.Snapshot(ctx, browser.SnapshotOptions{TabID: tabID, Format: "json"})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("snapshot with slow subframe failed: %v", err)
	}

	// Healthy frames (0,1,3,4,5) should all be present despite frame_2 timing out.
	frames, _ := snap["frames"].([]map[string]any)
	if len(frames) != 5 {
		t.Fatalf("expected 5 healthy frames, got %d", len(frames))
	}
	warnings, _ := snap["warnings"].([]map[string]any)
	foundTimeout := false
	for _, w := range warnings {
		if w["frame_id"] == "frame_2" && w["code"] == "FRAME_TIMEOUT" {
			foundTimeout = true
		}
	}
	if !foundTimeout {
		t.Fatalf("expected FRAME_TIMEOUT warning for frame_2, got %#v", warnings)
	}
	if elapsed > 2200*time.Millisecond {
		t.Fatalf("expected snapshot to finish shortly after 1500ms subframe timeout, got %v", elapsed)
	}
}

func TestResolveRefAnnotationsStaleAfterNavigationAndClearRefs(t *testing.T) {
	mock := newConcurrentMockCDP(t, 4, 10*time.Millisecond)
	ctrl, tabID := newBenchController(t, mock)
	ctx := context.Background()

	snap, err := ctrl.Snapshot(ctx, browser.SnapshotOptions{TabID: tabID, Format: "json"})
	if err != nil {
		t.Fatalf("snapshot failed: %v", err)
	}
	elements, _ := snap["elements"].([]map[string]any)
	if len(elements) == 0 {
		t.Fatalf("expected elements")
	}
	ref0, _ := elements[0]["ref"].(string)
	refSub, _ := elements[2]["ref"].(string) // frame_1 element

	ps, _, err := ctrl.Page(ctx, tabID, false)
	if err != nil {
		t.Fatalf("Page failed: %v", err)
	}

	// ResolveRef works for main frame and subframe refs.
	objID, frameID, err := ctrl.ResolveRef(ctx, ref0, ps)
	if err != nil || objID == "" || frameID != "F_0" {
		t.Fatalf("ResolveRef(ref0) = (%q, %q, %v), want non-empty objID on F_0", objID, frameID, err)
	}
	objIDSub, frameIDSub, err := ctrl.ResolveRef(ctx, refSub, ps)
	if err != nil || objIDSub == "" || frameIDSub != "F_1" {
		t.Fatalf("ResolveRef(refSub) = (%q, %q, %v), want non-empty objID on F_1", objIDSub, frameIDSub, err)
	}

	// Annotated screenshot mounts and unmounts annotations without using NodesObjectID.
	_, meta, err := ctrl.Screenshot(ctx, browser.ScreenshotOptions{TabID: tabID, Annotate: true})
	if err != nil {
		t.Fatalf("annotated screenshot failed: %v", err)
	}
	if meta["annotated"] != true {
		t.Fatalf("expected annotated=true in screenshot meta, got %#v", meta)
	}
	mock.mu.Lock()
	mounted := mock.mountedAnnot
	unmounted := mock.unmountedAnnot
	mock.mu.Unlock()
	if mounted == 0 || unmounted == 0 {
		t.Fatalf("expected annotations mounted and unmounted, got mounted=%d unmounted=%d", mounted, unmounted)
	}

	// Simulate navigation destroying frame_1's isolated execution context -> STALE_REF.
	mock.mu.Lock()
	f1Ctx := mock.frameToCtx["F_1"]
	mock.destroyedCtx[f1Ctx] = true
	mock.mu.Unlock()

	_, _, err = ctrl.ResolveRef(ctx, refSub, ps)
	var ce *errs.ControlError
	if !errors.As(err, &ce) || ce.Code != "STALE_REF" {
		t.Fatalf("expected STALE_REF after context destroyed, got %v", err)
	}

	// ClearRefs invalidates remaining refs and asynchronously clears tracker.nodes.
	ctrl.ClearRefs()
	_, _, err = ctrl.ResolveRef(ctx, ref0, ps)
	if !errors.As(err, &ce) || ce.Code != "STALE_REF" {
		t.Fatalf("expected STALE_REF after ClearRefs, got %v", err)
	}

	// Give async ClearNodesJS goroutines a brief moment to complete.
	time.Sleep(80 * time.Millisecond)
	mock.mu.Lock()
	f0Ctx := mock.frameToCtx["F_0"]
	cleared := mock.clearedNodes[f0Ctx]
	mock.mu.Unlock()
	if cleared == 0 {
		t.Fatalf("expected ClearRefs to evaluate ClearNodesJS on frame_0 context")
	}
}

func TestPrimaryFrameRetryOnContextDestroyed(t *testing.T) {
	mock := newConcurrentMockCDP(t, 4, 10*time.Millisecond)
	ctrl, tabID := newBenchController(t, mock)
	ctx := context.Background()

	// Fail twice so both evalInFrameContext's inner retry and snapshotPage's outer retry are exercised.
	mock.mu.Lock()
	mock.failPrimaryCount = 2
	mock.mu.Unlock()

	snap, err := ctrl.Snapshot(ctx, browser.SnapshotOptions{TabID: tabID, Format: "json"})
	if err != nil {
		t.Fatalf("expected primary-frame retry to succeed, got %v", err)
	}
	frames, _ := snap["frames"].([]map[string]any)
	if len(frames) != 4 {
		t.Fatalf("expected 4 frames after retry, got %d", len(frames))
	}
}

func TestSnapshotCanceledContextReturnsError(t *testing.T) {
	mock := newConcurrentMockCDP(t, 6, 10*time.Millisecond)
	ctrl, tabID := newBenchController(t, mock)

	// Warm up page state so SnapshotForPage can run directly with a pre-canceled context.
	ps, id, err := ctrl.Page(context.Background(), tabID, false)
	if err != nil {
		t.Fatalf("Page failed: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	snap, err := ctrl.SnapshotForPage(canceledCtx, ps, id, browser.SnapshotOptions{TabID: id, Format: "json"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for pre-canceled snapshot, got snap=%v err=%v", snap, err)
	}
}

func TestActionWithObservationEliminatesRedundantGetTargets(t *testing.T) {
	mock := newConcurrentMockCDP(t, 10, 20*time.Millisecond)
	ctrl, tabID := newBenchController(t, mock)
	ctx := context.Background()

	// Warm up snapshot and get a valid ref.
	snap, err := ctrl.Snapshot(ctx, browser.SnapshotOptions{TabID: tabID, Format: "json"})
	if err != nil {
		t.Fatalf("initial snapshot failed: %v", err)
	}
	elements, _ := snap["elements"].([]map[string]any)
	ref, _ := elements[0]["ref"].(string)

	mock.resetMetrics()
	start := time.Now()
	res, err := ctrl.Action(ctx, "click", browser.ActionArgs{TabID: tabID, Ref: ref})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("click action failed: %v", err)
	}
	if res["snapshot"] == nil {
		t.Fatalf("expected snapshot in action result")
	}

	getTargets := mock.count("Target.getTargets")
	t.Logf("10-frame click+Observe: elapsed=%v Target.getTargets=%d totalCalls=%d",
		elapsed, getTargets, mock.totalCalls.Load())
	if getTargets > 2 {
		t.Fatalf("expected at most 2 Target.getTargets calls during Action+Observe, got %d", getTargets)
	}
	// Baseline was 1,097.6ms; keep generous headroom against CI/ARM64 jitter.
	if elapsed >= 700*time.Millisecond {
		t.Fatalf("expected 10-frame click+Observe < 700ms (vs 1097.6ms baseline), got %v", elapsed)
	}
}

func BenchmarkCompactSnapshotCacheReuse(b *testing.B) {
	for _, frames := range []int{1, 4, 16} {
		b.Run(fmt.Sprintf("frames=%d", frames), func(b *testing.B) {
			mock := newConcurrentMockCDP(b, frames, 0)
			ctrl, tabID := newBenchControllerWithFormat(b, mock, "compact")
			ctx := context.Background()
			ps, id, err := ctrl.Page(ctx, tabID, false)
			if err != nil {
				b.Fatalf("Page failed: %v", err)
			}
			// Warm isolated worlds.
			if _, err := ctrl.SnapshotForPage(ctx, ps, id, browser.SnapshotOptions{TabID: id}); err != nil {
				b.Fatalf("warmup snapshot failed: %v", err)
			}

			mock.resetMetrics()
			var hits, misses int64
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := ctrl.SnapshotForPage(ctx, ps, id, browser.SnapshotOptions{TabID: id}); err != nil {
					b.Fatalf("SnapshotForPage failed: %v", err)
				}
				cached, err := ctrl.CurrentSnapshotForPage(ctx, ps, id)
				if err != nil {
					b.Fatalf("CurrentSnapshotForPage failed: %v", err)
				}
				if cached != nil {
					hits++
				} else {
					misses++
					if _, err := ctrl.SnapshotForPage(ctx, ps, id, browser.SnapshotOptions{TabID: id}); err != nil {
						b.Fatalf("fallback SnapshotForPage failed: %v", err)
					}
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(mock.collectDOMCalls.Load())/float64(b.N), "collectDOM/op")
			b.ReportMetric(float64(mock.evalExprBytes.Load())/float64(b.N), "evalBytes/op")
			b.ReportMetric(float64(hits)/float64(b.N), "hits/op")
			b.ReportMetric(float64(misses)/float64(b.N), "misses/op")
		})
	}
}

func TestCurrentSnapshotForPageFormatNormalizationAndMisses(t *testing.T) {
	t.Run("compact_default_hits_compact_and_json", func(t *testing.T) {
		mock := newConcurrentMockCDP(t, 3, 0)
		ctrl, tabID := newBenchControllerWithFormat(t, mock, "compact")
		ctx := context.Background()
		ps, id, err := ctrl.Page(ctx, tabID, false)
		if err != nil {
			t.Fatalf("Page failed: %v", err)
		}

		compactSnap, err := ctrl.SnapshotForPage(ctx, ps, id, browser.SnapshotOptions{TabID: id})
		if err != nil {
			t.Fatalf("compact snapshot failed: %v", err)
		}
		if compactSnap["format"] != "compact" {
			t.Fatalf("expected compact snapshot, got %#v", compactSnap)
		}
		cached, err := ctrl.CurrentSnapshotForPage(ctx, ps, id)
		if err != nil || cached == nil {
			t.Fatalf("expected cache hit for compact snapshot, got cached=%v err=%v", cached, err)
		}
		if cached["snapshot_id"] != compactSnap["snapshot_id"] || cached["format"] != "compact" || cached["elements_text"] == nil {
			t.Fatalf("unexpected cached compact snapshot: %#v", cached)
		}
		if _, hasEls := cached["elements"]; hasEls {
			t.Fatalf("expected no elements array in compact cache hit")
		}

		jsonSnap, err := ctrl.SnapshotForPage(ctx, ps, id, browser.SnapshotOptions{TabID: id, Format: "json"})
		if err != nil {
			t.Fatalf("json snapshot failed: %v", err)
		}
		cachedFromJSON, err := ctrl.CurrentSnapshotForPage(ctx, ps, id)
		if err != nil || cachedFromJSON == nil {
			t.Fatalf("expected cache hit for json snapshot under compact default, got cached=%v err=%v", cachedFromJSON, err)
		}
		if cachedFromJSON["snapshot_id"] != jsonSnap["snapshot_id"] || cachedFromJSON["format"] != "compact" || cachedFromJSON["elements_text"] == nil {
			t.Fatalf("expected normalized compact cache hit, got %#v", cachedFromJSON)
		}
		if _, hasEls := cachedFromJSON["elements"]; hasEls {
			t.Fatalf("expected no elements array in normalized compact cache hit")
		}
	})

	t.Run("empty_config_format_treated_as_compact", func(t *testing.T) {
		mock := newConcurrentMockCDP(t, 2, 0)
		ctrl, tabID := newBenchControllerWithFormat(t, mock, "")
		ctx := context.Background()
		ps, id, err := ctrl.Page(ctx, tabID, false)
		if err != nil {
			t.Fatalf("Page failed: %v", err)
		}

		snap, err := ctrl.SnapshotForPage(ctx, ps, id, browser.SnapshotOptions{TabID: id})
		if err != nil {
			t.Fatalf("default snapshot failed: %v", err)
		}
		cached, err := ctrl.CurrentSnapshotForPage(ctx, ps, id)
		if err != nil || cached == nil {
			t.Fatalf("expected cache hit with empty SnapshotFormat, got cached=%v err=%v", cached, err)
		}
		if cached["snapshot_id"] != snap["snapshot_id"] || cached["format"] != "compact" {
			t.Fatalf("expected compact cache hit with empty SnapshotFormat, got %#v", cached)
		}

		jsonSnap, err := ctrl.SnapshotForPage(ctx, ps, id, browser.SnapshotOptions{TabID: id, Format: "json"})
		if err != nil {
			t.Fatalf("json snapshot failed: %v", err)
		}
		cachedFromJSON, err := ctrl.CurrentSnapshotForPage(ctx, ps, id)
		if err != nil || cachedFromJSON == nil {
			t.Fatalf("expected cache hit for json snapshot with empty SnapshotFormat, got cached=%v err=%v", cachedFromJSON, err)
		}
		if cachedFromJSON["snapshot_id"] != jsonSnap["snapshot_id"] || cachedFromJSON["format"] != "compact" {
			t.Fatalf("expected compact-normalized cache hit with empty SnapshotFormat, got %#v", cachedFromJSON)
		}
	})

	t.Run("json_default_hits_json_and_expands_compact", func(t *testing.T) {
		mock := newConcurrentMockCDP(t, 3, 0)
		ctrl, tabID := newBenchControllerWithFormat(t, mock, "json")
		ctx := context.Background()
		ps, id, err := ctrl.Page(ctx, tabID, false)
		if err != nil {
			t.Fatalf("Page failed: %v", err)
		}

		jsonSnap, err := ctrl.SnapshotForPage(ctx, ps, id, browser.SnapshotOptions{TabID: id})
		if err != nil {
			t.Fatalf("json snapshot failed: %v", err)
		}
		cachedJSON, err := ctrl.CurrentSnapshotForPage(ctx, ps, id)
		if err != nil || cachedJSON == nil {
			t.Fatalf("expected cache hit for json snapshot, got cached=%v err=%v", cachedJSON, err)
		}
		if cachedJSON["snapshot_id"] != jsonSnap["snapshot_id"] || cachedJSON["elements"] == nil || cachedJSON["format"] == "compact" {
			t.Fatalf("expected full json cache hit, got %#v", cachedJSON)
		}

		compactSnap, err := ctrl.SnapshotForPage(ctx, ps, id, browser.SnapshotOptions{TabID: id, Format: "compact"})
		if err != nil {
			t.Fatalf("compact snapshot failed: %v", err)
		}
		if compactSnap["format"] != "compact" {
			t.Fatalf("expected compact snapshot, got %#v", compactSnap)
		}
		expanded, err := ctrl.CurrentSnapshotForPage(ctx, ps, id)
		if err != nil || expanded == nil {
			t.Fatalf("expected cache hit expanding compact snapshot in json mode, got cached=%v err=%v", expanded, err)
		}
		if expanded["snapshot_id"] != compactSnap["snapshot_id"] {
			t.Fatalf("expanded snapshot_id = %v, want %v", expanded["snapshot_id"], compactSnap["snapshot_id"])
		}
		if expanded["format"] == "compact" {
			t.Fatalf("expected expanded json snapshot without format=compact, got %#v", expanded)
		}
		els, _ := expanded["elements"].([]map[string]any)
		if len(els) != 6 {
			t.Fatalf("expected 6 expanded elements across 3 frames, got %d (%#v)", len(els), expanded["elements"])
		}
	})

	t.Run("filtered_snapshots_and_stamp_change_still_miss", func(t *testing.T) {
		mock := newConcurrentMockCDP(t, 2, 0)
		ctrl, tabID := newBenchControllerWithFormat(t, mock, "compact")
		ctx := context.Background()
		ps, id, err := ctrl.Page(ctx, tabID, false)
		if err != nil {
			t.Fatalf("Page failed: %v", err)
		}

		filteredCases := []struct {
			name string
			opts browser.SnapshotOptions
		}{
			{name: "viewport_only", opts: browser.SnapshotOptions{TabID: id, ViewportOnly: true}},
			{name: "scope", opts: browser.SnapshotOptions{TabID: id, Scope: "main"}},
			{name: "filter", opts: browser.SnapshotOptions{TabID: id, Filter: "interactive"}},
			{name: "roles", opts: browser.SnapshotOptions{TabID: id, Roles: []string{"button"}}},
			{name: "include_bbox", opts: browser.SnapshotOptions{TabID: id, IncludeBBox: true}},
			{name: "frame_id", opts: browser.SnapshotOptions{TabID: id, FrameID: "frame_0"}},
		}
		for _, tc := range filteredCases {
			if _, err := ctrl.SnapshotForPage(ctx, ps, id, tc.opts); err != nil {
				t.Fatalf("%s snapshot failed: %v", tc.name, err)
			}
			cached, err := ctrl.CurrentSnapshotForPage(ctx, ps, id)
			if err != nil {
				t.Fatalf("%s CurrentSnapshotForPage error: %v", tc.name, err)
			}
			if cached != nil {
				t.Fatalf("%s expected cache miss for filtered snapshot, got %#v", tc.name, cached)
			}
		}

		// Unfiltered compact snapshot should hit, then miss after DOM stamp changes.
		if _, err := ctrl.SnapshotForPage(ctx, ps, id, browser.SnapshotOptions{TabID: id}); err != nil {
			t.Fatalf("unfiltered snapshot failed: %v", err)
		}
		if cached, err := ctrl.CurrentSnapshotForPage(ctx, ps, id); err != nil || cached == nil {
			t.Fatalf("expected cache hit before stamp change, got cached=%v err=%v", cached, err)
		}
		mock.mu.Lock()
		f0Ctx := mock.frameToCtx["F_0"]
		mock.stampOverrides[f0Ctx] = "changed_stamp"
		mock.mu.Unlock()
		if cached, err := ctrl.CurrentSnapshotForPage(ctx, ps, id); err != nil || cached != nil {
			t.Fatalf("expected cache miss after stamp change, got cached=%v err=%v", cached, err)
		}
	})
}
