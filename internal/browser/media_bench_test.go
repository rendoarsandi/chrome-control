package browser_test

import (
	"context"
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

type mediaMockCDP struct {
	server *httptest.Server
	rtt    time.Duration

	mu                    sync.Mutex
	frameCount            int
	mediaPerFrame         map[int]int           // frameIdx -> count of media elements (default 1 if not set)
	frameDelays           map[int]time.Duration // frameIdx -> extra delay
	frameErrors           map[int]string        // frameIdx -> error message
	disappearOnFetch      bool                  // if true, FindFrameMediaElementAtJS returns null
	methodCounts          map[string]int
	callFunctionOnDecls   []string
	releasedObjectIDs     []string
	allocatedRemoteObjIDs []string
	phase1RemoteObjCount  int
	nextCtxID             int
	frameToCtx            map[string]int
	ctxToFrameIdx         map[int]int

	inFlight    atomic.Int64
	maxInFlight atomic.Int64
	totalCalls  atomic.Int64
}

func newMediaMockCDP(tb testing.TB, frameCount int, rtt time.Duration) *mediaMockCDP {
	tb.Helper()
	m := &mediaMockCDP{
		rtt:           rtt,
		frameCount:    frameCount,
		mediaPerFrame: make(map[int]int),
		frameDelays:   make(map[int]time.Duration),
		frameErrors:   make(map[int]string),
		methodCounts:  make(map[string]int),
		nextCtxID:     200,
		frameToCtx:    make(map[string]int),
		ctxToFrameIdx: make(map[int]int),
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

func (m *mediaMockCDP) resetMetrics() {
	m.mu.Lock()
	m.methodCounts = make(map[string]int)
	m.callFunctionOnDecls = nil
	m.releasedObjectIDs = nil
	m.allocatedRemoteObjIDs = nil
	m.phase1RemoteObjCount = 0
	m.mu.Unlock()
	m.maxInFlight.Store(0)
	m.totalCalls.Store(0)
}

func (m *mediaMockCDP) count(method string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.methodCounts[method]
}

func (m *mediaMockCDP) mediaCountForFrame(fidx int) int {
	if c, ok := m.mediaPerFrame[fidx]; ok {
		return c
	}
	return 1
}

func (m *mediaMockCDP) handle(id int64, sessionID, method string, params map[string]any) map[string]any {
	delay := m.rtt
	if method == "Runtime.evaluate" {
		if cid, ok := params["contextId"].(float64); ok {
			m.mu.Lock()
			fidx := m.ctxToFrameIdx[int(cid)]
			if extra, exists := m.frameDelays[fidx]; exists {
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
				{"targetId": "T1", "type": "page", "title": "MediaPage", "url": "https://example.test/media"},
			},
		}
	case "Target.activateTarget", "Page.enable", "DOM.enable", "Page.setInterceptFileChooserDialog":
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
					"url": "https://example.test/media",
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
	case "Runtime.evaluate":
		expr, _ := params["expression"].(string)
		returnByValue, _ := params["returnByValue"].(bool)
		cid := 0
		if f, ok := params["contextId"].(float64); ok {
			cid = int(f)
		}
		m.mu.Lock()
		fidx := m.ctxToFrameIdx[cid]
		ferrMsg := m.frameErrors[fidx]
		cnt := m.mediaCountForFrame(fidx)
		disappear := m.disappearOnFetch
		m.mu.Unlock()

		if ferrMsg != "" {
			resp["error"] = map[string]any{"code": -32000, "message": ferrMsg}
			return resp
		}

		// CollectFrameMediaJS
		if strings.Contains(expr, "element.textTracks") {
			items := make([]map[string]any, 0, cnt)
			for i := 0; i < cnt; i++ {
				items = append(items, map[string]any{
					"index":         i,
					"tag":           "video",
					"src":           fmt.Sprintf("https://cdn.example.test/f%d_v%d.mp4", fidx, i),
					"paused":        true,
					"muted":         false,
					"ended":         false,
					"playback_rate": 1.0,
					"ready_state":   4,
				})
			}
			resp["result"] = map[string]any{"result": map[string]any{"type": "object", "value": items}}
			return resp
		}

		// CountFrameMediaElementsJS
		if strings.Contains(expr, "new Set(candidates).size") {
			if !returnByValue {
				m.mu.Lock()
				m.phase1RemoteObjCount++
				m.mu.Unlock()
			}
			resp["result"] = map[string]any{"result": map[string]any{"type": "number", "value": cnt}}
			return resp
		}

		// FindFrameMediaElementAtJS
		if strings.Contains(expr, "list[index] : null") {
			if disappear || cnt <= 0 {
				resp["result"] = map[string]any{"result": map[string]any{"type": "object", "subtype": "null", "value": nil}}
				return resp
			}
			objID := fmt.Sprintf("MEDIA_ELEM_F%d", fidx)
			m.mu.Lock()
			m.allocatedRemoteObjIDs = append(m.allocatedRemoteObjIDs, objID)
			m.mu.Unlock()
			resp["result"] = map[string]any{"result": map[string]any{"type": "object", "objectId": objID}}
			return resp
		}

		// Legacy media element list helper (kept for before-benchmark comparison)
		if strings.Contains(expr, "Array.from(new Set(candidates))") {
			objID := fmt.Sprintf("MEDIA_LIST_F%d", fidx)
			m.mu.Lock()
			m.allocatedRemoteObjIDs = append(m.allocatedRemoteObjIDs, objID)
			m.phase1RemoteObjCount++
			m.mu.Unlock()
			resp["result"] = map[string]any{"result": map[string]any{"type": "object", "objectId": objID}}
			return resp
		}

		resp["result"] = map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{"ok": true}}}
	case "Runtime.callFunctionOn":
		fn, _ := params["functionDeclaration"].(string)
		objID, _ := params["objectId"].(string)
		m.mu.Lock()
		m.callFunctionOnDecls = append(m.callFunctionOnDecls, fn)
		m.mu.Unlock()

		// Legacy this.length
		if strings.Contains(fn, "this.length") {
			var fidx int
			_, _ = fmt.Sscanf(objID, "MEDIA_LIST_F%d", &fidx)
			m.mu.Lock()
			cnt := m.mediaCountForFrame(fidx)
			m.mu.Unlock()
			resp["result"] = map[string]any{"result": map[string]any{"type": "number", "value": cnt}}
			return resp
		}
		// Legacy this[i]
		if strings.Contains(fn, "this[i]") {
			var fidx int
			_, _ = fmt.Sscanf(objID, "MEDIA_LIST_F%d", &fidx)
			itemObjID := fmt.Sprintf("MEDIA_ELEM_F%d", fidx)
			m.mu.Lock()
			m.allocatedRemoteObjIDs = append(m.allocatedRemoteObjIDs, itemObjID)
			m.mu.Unlock()
			resp["result"] = map[string]any{"result": map[string]any{"type": "object", "objectId": itemObjID}}
			return resp
		}
		// ControlElementMediaJS
		if strings.Contains(fn, "controlAction") {
			resp["result"] = map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{
				"tag":           "video",
				"src":           "https://cdn.example.test/controlled.mp4",
				"current_time":  0.0,
				"duration":      120.0,
				"paused":        false,
				"muted":         false,
				"ended":         false,
				"playback_rate": 1.0,
			}}}
			return resp
		}
		resp["result"] = map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{"ok": true}}}
	case "Runtime.releaseObject":
		objID, _ := params["objectId"].(string)
		m.mu.Lock()
		m.releasedObjectIDs = append(m.releasedObjectIDs, objID)
		m.mu.Unlock()
		resp["result"] = map[string]any{}
	default:
		resp["result"] = map[string]any{}
	}
	return resp
}

func newMediaBenchController(tb testing.TB, mock *mediaMockCDP) (*browser.BrowserController, string) {
	tb.Helper()
	cfg := config.Config{
		Endpoint:       mock.server.URL,
		ActionTimeout:  5000,
		RequestTimeout: 10000,
		SnapshotFormat: "json",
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

func TestMediaInspectParallelWorkersAndOrdering(t *testing.T) {
	mock := newMediaMockCDP(t, 12, 10*time.Millisecond)
	// Give frames distinct item counts so global index and frame_id ordering are thoroughly checked.
	mock.mediaPerFrame[0] = 2
	mock.mediaPerFrame[3] = 0
	mock.mediaPerFrame[5] = 3
	mock.mediaPerFrame[11] = 2

	ctrl, tabID := newMediaBenchController(t, mock)
	ctx := context.Background()

	// Warm up isolated worlds.
	if _, err := ctrl.Media(ctx, browser.MediaArgs{TabID: tabID, Operation: "inspect"}); err != nil {
		t.Fatalf("warmup inspect failed: %v", err)
	}

	// Inject errors on two non-adjacent child frames to verify warnings ordering.
	mock.mu.Lock()
	mock.frameErrors[2] = "frame 2 eval error"
	mock.frameErrors[9] = "frame 9 eval error"
	mock.mu.Unlock()

	mock.resetMetrics()
	start := time.Now()
	res, err := ctrl.Media(ctx, browser.MediaArgs{TabID: tabID, Operation: "inspect"})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("warm inspect failed: %v", err)
	}

	t.Logf("12-frame warm Media inspect: elapsed=%v totalCalls=%d maxInFlight=%d evalCalls=%d",
		elapsed, mock.totalCalls.Load(), mock.maxInFlight.Load(), mock.count("Runtime.evaluate"))

	if got := mock.maxInFlight.Load(); got <= 1 || got > 8 {
		t.Fatalf("expected 1 < max_in_flight <= 8, got %d", got)
	}
	if elapsed > 80*time.Millisecond {
		t.Fatalf("expected 12-frame warm inspect <= 80ms (target <= 45ms), got %v", elapsed)
	}

	items, _ := res["media"].([]map[string]any)
	// Expected items: f0(2) + f1(1) + f2(err) + f3(0) + f4(1) + f5(3) + f6(1) + f7(1) + f8(1) + f9(err) + f10(1) + f11(2) = 13
	if len(items) != 13 {
		t.Fatalf("expected 13 media items, got %d", len(items))
	}
	expectedFrameIDs := []string{
		"frame_0", "frame_0",
		"frame_1",
		"frame_4",
		"frame_5", "frame_5", "frame_5",
		"frame_6",
		"frame_7",
		"frame_8",
		"frame_10",
		"frame_11", "frame_11",
	}
	for i, item := range items {
		if item["index"] != i {
			t.Fatalf("item[%d] index = %v, want %d", i, item["index"], i)
		}
		if item["frame_id"] != expectedFrameIDs[i] {
			t.Fatalf("item[%d] frame_id = %v, want %s", i, item["frame_id"], expectedFrameIDs[i])
		}
	}

	warnings, _ := res["warnings"].([]map[string]any)
	if len(warnings) != 2 {
		t.Fatalf("expected 2 warnings, got %#v", warnings)
	}
	if warnings[0]["frame_id"] != "frame_2" || warnings[1]["frame_id"] != "frame_9" {
		t.Fatalf("expected warnings in frame order [frame_2, frame_9], got %#v", warnings)
	}
}

func TestMediaIndexControlCountThenFetch(t *testing.T) {
	mock := newMediaMockCDP(t, 12, 10*time.Millisecond)
	// Put media only in the last frame (frame_11) so all 12 frames are scanned.
	for i := 0; i < 11; i++ {
		mock.mediaPerFrame[i] = 0
	}
	mock.mediaPerFrame[11] = 2

	ctrl, tabID := newMediaBenchController(t, mock)
	ctx := context.Background()

	// Warm up isolated worlds.
	if _, err := ctrl.Media(ctx, browser.MediaArgs{TabID: tabID, Operation: "inspect"}); err != nil {
		t.Fatalf("warmup inspect failed: %v", err)
	}

	mock.resetMetrics()
	start := time.Now()
	res, err := ctrl.Media(ctx, browser.MediaArgs{
		TabID:         tabID,
		Operation:     "control",
		Index:         1, // 2nd element in frame_11
		ControlAction: "play",
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("index control failed: %v", err)
	}
	if res["executed"] != true {
		t.Fatalf("expected executed=true, got %#v", res)
	}

	totalCalls := mock.totalCalls.Load()
	maxInFlight := mock.maxInFlight.Load()
	t.Logf("12-frame warm index control: elapsed=%v totalCalls=%d maxInFlight=%d callFnOn=%d releaseObj=%d",
		elapsed, totalCalls, maxInFlight, mock.count("Runtime.callFunctionOn"), mock.count("Runtime.releaseObject"))

	if totalCalls > 16 {
		t.Fatalf("expected <= 16 total CDP calls on 12 frames, got %d", totalCalls)
	}
	if maxInFlight <= 1 || maxInFlight > 8 {
		t.Fatalf("expected 1 < max_in_flight <= 8, got %d", maxInFlight)
	}
	if elapsed > 100*time.Millisecond {
		t.Fatalf("expected 12-frame index control <= 100ms (target <= 60ms), got %v", elapsed)
	}

	// c.releaseObject dispatches Runtime.releaseObject asynchronously; wait briefly for it to complete.
	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		mock.mu.Lock()
		n := len(mock.releasedObjectIDs)
		mock.mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	mock.mu.Lock()
	decls := append([]string(nil), mock.callFunctionOnDecls...)
	allocated := append([]string(nil), mock.allocatedRemoteObjIDs...)
	released := append([]string(nil), mock.releasedObjectIDs...)
	phase1Objs := mock.phase1RemoteObjCount
	mock.mu.Unlock()

	for _, fn := range decls {
		if strings.Contains(fn, "this.length") || strings.Contains(fn, "this[i]") {
			t.Fatalf("unexpected Runtime.callFunctionOn for array traversal: %s", fn)
		}
	}
	if phase1Objs != 0 {
		t.Fatalf("expected 0 RemoteObject handles allocated in Phase 1, got %d", phase1Objs)
	}
	if len(allocated) != 1 || allocated[0] != "MEDIA_ELEM_F11" {
		t.Fatalf("expected exactly 1 winning element allocated (MEDIA_ELEM_F11), got %#v", allocated)
	}
	if len(released) != 1 || released[0] != "MEDIA_ELEM_F11" {
		t.Fatalf("expected exactly 1 Runtime.releaseObject for winning element (MEDIA_ELEM_F11), got %#v", released)
	}
}

func TestMediaIndexElementDisappearsBetweenPhases(t *testing.T) {
	mock := newMediaMockCDP(t, 6, 5*time.Millisecond)
	mock.disappearOnFetch = true

	ctrl, tabID := newMediaBenchController(t, mock)
	ctx := context.Background()

	// Warm up.
	if _, err := ctrl.Media(ctx, browser.MediaArgs{TabID: tabID, Operation: "inspect"}); err != nil {
		t.Fatalf("warmup inspect failed: %v", err)
	}

	mock.resetMetrics()
	_, err := ctrl.Media(ctx, browser.MediaArgs{
		TabID:         tabID,
		Operation:     "control",
		Index:         0,
		ControlAction: "play",
	})
	var ce *errs.ControlError
	if !errors.As(err, &ce) || ce.Code != "MEDIA_NOT_FOUND" {
		t.Fatalf("expected MEDIA_NOT_FOUND when element disappears between phases, got %v", err)
	}
	if got := mock.count("Runtime.releaseObject"); got != 0 {
		t.Fatalf("expected 0 Runtime.releaseObject calls when no handle was returned, got %d", got)
	}
}

func TestMediaStalledChildIframeTimeout(t *testing.T) {
	mock := newMediaMockCDP(t, 6, 10*time.Millisecond)
	ctrl, tabID := newMediaBenchController(t, mock)
	ctx := context.Background()

	// Warm up isolated worlds.
	if _, err := ctrl.Media(ctx, browser.MediaArgs{TabID: tabID, Operation: "inspect"}); err != nil {
		t.Fatalf("warmup inspect failed: %v", err)
	}

	// Stall TWO child iframes beyond the 1500ms child timeout.
	// Sequentially this would take >= 3000ms; in parallel it finishes near 1500ms.
	mock.mu.Lock()
	mock.frameDelays[2] = 2200 * time.Millisecond
	mock.frameDelays[4] = 2200 * time.Millisecond
	mock.mu.Unlock()

	// 1) Inspect should finish near 1500ms and return healthy frames + 2 warnings.
	startInspect := time.Now()
	inspectRes, err := ctrl.Media(ctx, browser.MediaArgs{TabID: tabID, Operation: "inspect"})
	elapsedInspect := time.Since(startInspect)
	if err != nil {
		t.Fatalf("inspect with stalled child iframes failed: %v", err)
	}
	t.Logf("6-frame inspect with 2 stalled children: elapsed=%v", elapsedInspect)
	if elapsedInspect > 2200*time.Millisecond {
		t.Fatalf("expected inspect to finish near 1500ms child timeout, got %v", elapsedInspect)
	}
	items, _ := inspectRes["media"].([]map[string]any)
	if len(items) != 4 {
		t.Fatalf("expected 4 healthy media items, got %d", len(items))
	}
	warnings, _ := inspectRes["warnings"].([]map[string]any)
	if len(warnings) != 2 || warnings[0]["frame_id"] != "frame_2" || warnings[1]["frame_id"] != "frame_4" {
		t.Fatalf("expected warnings for [frame_2, frame_4], got %#v", warnings)
	}

	// 2) Index lookup for control should also finish near 1500ms and succeed on healthy frame_5 (index 3).
	mock.resetMetrics()
	startCtrl := time.Now()
	ctrlRes, err := ctrl.Media(ctx, browser.MediaArgs{
		TabID:         tabID,
		Operation:     "control",
		Index:         3, // frame_0(0), frame_1(1), frame_3(2), frame_5(3)
		ControlAction: "pause",
	})
	elapsedCtrl := time.Since(startCtrl)
	if err != nil {
		t.Fatalf("control with stalled child iframes failed: %v", err)
	}
	mock.mu.Lock()
	allocatedCtrl := append([]string(nil), mock.allocatedRemoteObjIDs...)
	mock.mu.Unlock()
	t.Logf("6-frame index control with 2 stalled children: elapsed=%v allocated=%v", elapsedCtrl, allocatedCtrl)
	if elapsedCtrl < 1400*time.Millisecond || elapsedCtrl > 2200*time.Millisecond {
		t.Fatalf("expected index control to finish near 1500ms child timeout, got %v", elapsedCtrl)
	}
	if len(allocatedCtrl) != 1 || allocatedCtrl[0] != "MEDIA_ELEM_F5" {
		t.Fatalf("expected index 3 to resolve to healthy MEDIA_ELEM_F5, got %v", allocatedCtrl)
	}
	if ctrlRes["executed"] != true {
		t.Fatalf("expected executed=true, got %#v", ctrlRes)
	}
}

func TestMediaInspectMainFrameFailureCancelsWorkers(t *testing.T) {
	mock := newMediaMockCDP(t, 12, 10*time.Millisecond)
	ctrl, tabID := newMediaBenchController(t, mock)
	ctx := context.Background()

	// Warm up isolated worlds.
	if _, err := ctrl.Media(ctx, browser.MediaArgs{TabID: tabID, Operation: "inspect"}); err != nil {
		t.Fatalf("warmup inspect failed: %v", err)
	}

	mock.mu.Lock()
	mock.frameErrors[0] = "main frame crashed"
	for i := 8; i < 12; i++ {
		mock.frameDelays[i] = 500 * time.Millisecond
	}
	mock.mu.Unlock()

	mock.resetMetrics()
	start := time.Now()
	_, err := ctrl.Media(ctx, browser.MediaArgs{TabID: tabID, Operation: "inspect"})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("expected error when main frame fails")
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("expected early cancellation when frame_0 fails, got %v", elapsed)
	}
}

func BenchmarkMediaInspect12Frames(b *testing.B) {
	mock := newMediaMockCDP(b, 12, 10*time.Millisecond)
	ctrl, tabID := newMediaBenchController(b, mock)
	ctx := context.Background()

	// Warm up isolated worlds.
	if _, err := ctrl.Media(ctx, browser.MediaArgs{TabID: tabID, Operation: "inspect"}); err != nil {
		b.Fatalf("warmup failed: %v", err)
	}

	b.ResetTimer()
	var totalCalls int64
	for i := 0; i < b.N; i++ {
		mock.resetMetrics()
		if _, err := ctrl.Media(ctx, browser.MediaArgs{TabID: tabID, Operation: "inspect"}); err != nil {
			b.Fatalf("inspect failed: %v", err)
		}
		totalCalls += mock.totalCalls.Load()
	}
	b.StopTimer()
	if b.N > 0 {
		b.ReportMetric(float64(totalCalls)/float64(b.N), "rpcs/op")
	}
}

func BenchmarkMediaIndexControl12Frames(b *testing.B) {
	mock := newMediaMockCDP(b, 12, 10*time.Millisecond)
	for i := 0; i < 11; i++ {
		mock.mediaPerFrame[i] = 0
	}
	mock.mediaPerFrame[11] = 1
	ctrl, tabID := newMediaBenchController(b, mock)
	ctx := context.Background()

	// Warm up isolated worlds.
	if _, err := ctrl.Media(ctx, browser.MediaArgs{TabID: tabID, Operation: "inspect"}); err != nil {
		b.Fatalf("warmup failed: %v", err)
	}

	b.ResetTimer()
	var totalCalls int64
	for i := 0; i < b.N; i++ {
		mock.resetMetrics()
		if _, err := ctrl.Media(ctx, browser.MediaArgs{
			TabID:         tabID,
			Operation:     "control",
			Index:         0,
			ControlAction: "play",
		}); err != nil {
			b.Fatalf("control failed: %v", err)
		}
		totalCalls += mock.totalCalls.Load()
	}
	b.StopTimer()
	if b.N > 0 {
		b.ReportMetric(float64(totalCalls)/float64(b.N), "rpcs/op")
	}
}
