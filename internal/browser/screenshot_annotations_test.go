package browser

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rendoarsandi/chrome-control/internal/config"
)

type annotMockCDP struct {
	server *httptest.Server
	rtt    time.Duration

	mu                          sync.Mutex
	frameCount                  int
	nextCtxID                   int
	frameToCtx                  map[string]int
	ctxToFrameIdx               map[int]int
	methodCounts                map[string]int
	mountedCtxs                 map[int]int
	unmountedCtxs               map[int]int
	frameMountDelays            map[int]time.Duration
	failCapture                 bool
	captureSeen                 bool
	mountedBeforeCapture        int
	unmountStartedBeforeCapture int
	onMountDone                 func(ctxID int, totalMounted int)

	evalInFlight       atomic.Int64
	maxEvalInFlight    atomic.Int64
	mountInFlight      atomic.Int64
	maxMountInFlight   atomic.Int64
	unmountInFlight    atomic.Int64
	maxUnmountInFlight atomic.Int64
}

func recordPeak(cur int64, peak *atomic.Int64) {
	for {
		prev := peak.Load()
		if cur <= prev || peak.CompareAndSwap(prev, cur) {
			return
		}
	}
}

func newAnnotMockCDP(t *testing.T, frameCount int, rtt time.Duration) *annotMockCDP {
	t.Helper()
	m := &annotMockCDP{
		rtt:              rtt,
		frameCount:       frameCount,
		nextCtxID:        100,
		frameToCtx:       make(map[string]int),
		ctxToFrameIdx:    make(map[int]int),
		methodCounts:     make(map[string]int),
		mountedCtxs:      make(map[int]int),
		unmountedCtxs:    make(map[int]int),
		frameMountDelays: make(map[int]time.Duration),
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
				m.mu.Lock()
				m.methodCounts[req.Method]++
				m.mu.Unlock()

				resp := m.handle(req.ID, req.SessionID, req.Method, req.Params)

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

func (m *annotMockCDP) resetMetrics() {
	m.mu.Lock()
	m.methodCounts = make(map[string]int)
	m.mountedCtxs = make(map[int]int)
	m.unmountedCtxs = make(map[int]int)
	m.captureSeen = false
	m.mountedBeforeCapture = 0
	m.unmountStartedBeforeCapture = 0
	m.mu.Unlock()
	m.evalInFlight.Store(0)
	m.maxEvalInFlight.Store(0)
	m.mountInFlight.Store(0)
	m.maxMountInFlight.Store(0)
	m.unmountInFlight.Store(0)
	m.maxUnmountInFlight.Store(0)
}

func (m *annotMockCDP) count(method string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.methodCounts[method]
}

func (m *annotMockCDP) handle(id int64, sessionID, method string, params map[string]any) map[string]any {
	resp := map[string]any{"id": id}
	if sessionID != "" {
		resp["sessionId"] = sessionID
	}

	if method == "Runtime.evaluate" {
		recordPeak(m.evalInFlight.Add(1), &m.maxEvalInFlight)
		defer m.evalInFlight.Add(-1)

		expr, _ := params["expression"].(string)
		cid := 0
		if f, ok := params["contextId"].(float64); ok {
			cid = int(f)
		}

		isSom := strings.Contains(expr, "data-chrome-control-som")
		isMount := isSom && strings.Contains(expr, "badge.textContent")
		isUnmount := isSom && !isMount

		if isMount {
			recordPeak(m.mountInFlight.Add(1), &m.maxMountInFlight)
			defer m.mountInFlight.Add(-1)
		} else if isUnmount {
			recordPeak(m.unmountInFlight.Add(1), &m.maxUnmountInFlight)
			defer m.unmountInFlight.Add(-1)
			m.mu.Lock()
			if !m.captureSeen {
				m.unmountStartedBeforeCapture++
			}
			m.mu.Unlock()
		}

		delay := m.rtt
		if isMount {
			m.mu.Lock()
			if extra, ok := m.frameMountDelays[cid]; ok {
				delay += extra
			}
			m.mu.Unlock()
		}
		if delay > 0 {
			time.Sleep(delay)
		}

		m.mu.Lock()
		fidx := m.ctxToFrameIdx[cid]
		m.mu.Unlock()

		if strings.Contains(expr, "document.readyState") {
			resp["result"] = map[string]any{"result": map[string]any{"type": "string", "value": "complete"}}
			return resp
		}
		if isMount {
			m.mu.Lock()
			m.mountedCtxs[cid]++
			totalMounted := len(m.mountedCtxs)
			cb := m.onMountDone
			m.mu.Unlock()
			if cb != nil {
				cb(cid, totalMounted)
			}
			resp["result"] = map[string]any{"result": map[string]any{"type": "number", "value": 2}}
			return resp
		}
		if isUnmount {
			m.mu.Lock()
			m.unmountedCtxs[cid]++
			m.mu.Unlock()
			resp["result"] = map[string]any{"result": map[string]any{"type": "undefined"}}
			return resp
		}
		if strings.Contains(expr, "tracker.nodes = null") {
			resp["result"] = map[string]any{"result": map[string]any{"type": "undefined"}}
			return resp
		}
		if strings.Contains(expr, "chrome-control.observation") {
			data := map[string]any{
				"stamp":              fmt.Sprintf("stamp_%d", fidx),
				"title":              "MultiFrame",
				"text":               fmt.Sprintf("Frame %d text", fidx),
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
		return resp
	}

	if m.rtt > 0 {
		time.Sleep(m.rtt)
	}

	switch method {
	case "Target.getTargets":
		resp["result"] = map[string]any{
			"targetInfos": []map[string]any{
				{"targetId": "T1", "type": "page", "title": "MultiFrame", "url": "https://example.test/page"},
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
	case "Page.captureScreenshot":
		m.mu.Lock()
		m.captureSeen = true
		m.mountedBeforeCapture = len(m.mountedCtxs)
		fail := m.failCapture
		m.mu.Unlock()
		if fail {
			resp["error"] = map[string]any{"code": -32000, "message": "captureScreenshot failed"}
			return resp
		}
		resp["result"] = map[string]any{"data": base64.StdEncoding.EncodeToString([]byte("FAKEJPEG"))}
	case "Page.getLayoutMetrics":
		resp["result"] = map[string]any{
			"cssContentSize":    map[string]any{"x": 0, "y": 0, "width": 400, "height": 800},
			"contentSize":       map[string]any{"width": 400, "height": 800},
			"cssVisualViewport": map[string]any{"pageX": 0, "pageY": 0, "clientWidth": 400, "clientHeight": 800},
		}
	default:
		resp["result"] = map[string]any{}
	}
	return resp
}

func newAnnotController(t *testing.T, mock *annotMockCDP) (*BrowserController, string) {
	t.Helper()
	cfg := config.Config{
		Endpoint:       mock.server.URL,
		ActionTimeout:  5000,
		RequestTimeout: 10000,
		SnapshotFormat: "json",
	}
	ctrl := NewController(cfg, Options{})
	t.Cleanup(func() { ctrl.Disconnect() })

	ctx := context.Background()
	if _, err := ctrl.Connect(ctx); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	tabs, err := ctrl.Tabs(ctx)
	if err != nil || len(tabs) == 0 {
		t.Fatalf("Tabs failed: %v", err)
	}
	tabID := tabs[0].TabID
	if _, err := ctrl.SelectTab(ctx, tabID); err != nil {
		t.Fatalf("SelectTab failed: %v", err)
	}
	return ctrl, tabID
}

func TestAnnotatedScreenshot12FramesParallelSpeedup(t *testing.T) {
	mock := newAnnotMockCDP(t, 12, 10*time.Millisecond)
	ctrl, tabID := newAnnotController(t, mock)
	ctx := context.Background()

	snap, err := ctrl.Snapshot(ctx, SnapshotOptions{TabID: tabID, Format: "json"})
	if err != nil {
		t.Fatalf("warmup Snapshot failed: %v", err)
	}
	wantSnapID, _ := snap["snapshot_id"].(string)

	mock.resetMetrics()
	start := time.Now()
	data, meta, err := ctrl.ScreenshotFromSynced(ctx, ScreenshotOptions{TabID: tabID, Annotate: true})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ScreenshotFromSynced failed: %v", err)
	}
	if data == "" {
		t.Fatalf("expected non-empty screenshot data")
	}

	maxEval := mock.maxEvalInFlight.Load()
	maxMount := mock.maxMountInFlight.Load()
	maxUnmount := mock.maxUnmountInFlight.Load()
	t.Logf("12-frame annotated ScreenshotFromSynced (10ms RTT): elapsed=%v maxEvalInFlight=%d maxMountInFlight=%d maxUnmountInFlight=%d createIsolatedWorld=%d",
		elapsed, maxEval, maxMount, maxUnmount, mock.count("Page.createIsolatedWorld"))

	// Baseline was 272ms (~55ms non-race, ~60-70ms under -race); keep headroom for CI/-race jitter.
	if elapsed >= 120*time.Millisecond {
		t.Fatalf("expected 12-frame annotated ScreenshotFromSynced < 120ms (vs 272ms baseline), got %v", elapsed)
	}
	if maxEval != maxSnapshotFrameWorkers {
		t.Fatalf("expected maxEvalInFlight == %d, got %d", maxSnapshotFrameWorkers, maxEval)
	}
	if maxMount != maxSnapshotFrameWorkers {
		t.Fatalf("expected maxMountInFlight == %d, got %d", maxSnapshotFrameWorkers, maxMount)
	}
	if maxUnmount != maxSnapshotFrameWorkers {
		t.Fatalf("expected maxUnmountInFlight == %d, got %d", maxSnapshotFrameWorkers, maxUnmount)
	}
	if got := mock.count("Page.createIsolatedWorld"); got != 0 {
		t.Fatalf("expected 0 Page.createIsolatedWorld calls, got %d", got)
	}
	if meta["annotated"] != true {
		t.Fatalf("expected meta[annotated]=true, got %#v", meta["annotated"])
	}
	if meta["snapshot_id"] != wantSnapID {
		t.Fatalf("expected meta[snapshot_id]=%q, got %#v", wantSnapID, meta["snapshot_id"])
	}
	if meta["annotated_count"] != 24 {
		t.Fatalf("expected meta[annotated_count]=24, got %#v", meta["annotated_count"])
	}
}

func TestAnnotatedScreenshotOrderingMountBeforeCaptureAndParallelUnmount(t *testing.T) {
	mock := newAnnotMockCDP(t, 10, 10*time.Millisecond)
	ctrl, tabID := newAnnotController(t, mock)
	ctx := context.Background()

	if _, err := ctrl.Snapshot(ctx, SnapshotOptions{TabID: tabID, Format: "json"}); err != nil {
		t.Fatalf("Snapshot failed: %v", err)
	}

	// Clear Labels on 2 frames to verify frames without Labels are skipped.
	ctrl.mu.Lock()
	ctrl.snapshotFrames[2].Labels = nil
	ctrl.snapshotFrames[7].Labels = []string{}
	ctrl.mu.Unlock()

	mock.resetMetrics()
	_, meta, err := ctrl.ScreenshotFromSynced(ctx, ScreenshotOptions{TabID: tabID, Annotate: true})
	if err != nil {
		t.Fatalf("ScreenshotFromSynced failed: %v", err)
	}

	mock.mu.Lock()
	mountedCount := len(mock.mountedCtxs)
	unmountedCount := len(mock.unmountedCtxs)
	mountedBeforeCapture := mock.mountedBeforeCapture
	unmountBeforeCapture := mock.unmountStartedBeforeCapture
	mock.mu.Unlock()

	if mountedCount != 8 {
		t.Fatalf("expected 8 labeled frames mounted (skipping 2 empty-label frames), got %d", mountedCount)
	}
	if mountedBeforeCapture != 8 {
		t.Fatalf("expected all 8 labeled frames mounted before Page.captureScreenshot, got %d", mountedBeforeCapture)
	}
	if unmountBeforeCapture != 0 {
		t.Fatalf("expected 0 unmounts before Page.captureScreenshot, got %d", unmountBeforeCapture)
	}
	if unmountedCount != 8 {
		t.Fatalf("expected all 8 mounted frames unmounted before ScreenshotFromSynced returned, got %d", unmountedCount)
	}
	if got := mock.maxUnmountInFlight.Load(); got <= 1 || got > maxSnapshotFrameWorkers {
		t.Fatalf("expected parallel unmount with 1 < maxUnmountInFlight <= %d, got %d", maxSnapshotFrameWorkers, got)
	}
	if meta["annotated_count"] != 16 {
		t.Fatalf("expected annotated_count=16 for 8 labeled frames, got %#v", meta["annotated_count"])
	}
}

func TestAnnotatedScreenshotCleanupOnCaptureErrorAndContextCancel(t *testing.T) {
	t.Run("CaptureErrorUnmountsAllMountedFrames", func(t *testing.T) {
		mock := newAnnotMockCDP(t, 12, 10*time.Millisecond)
		ctrl, tabID := newAnnotController(t, mock)
		ctx := context.Background()

		if _, err := ctrl.Snapshot(ctx, SnapshotOptions{TabID: tabID, Format: "json"}); err != nil {
			t.Fatalf("Snapshot failed: %v", err)
		}

		mock.resetMetrics()
		mock.mu.Lock()
		mock.failCapture = true
		mock.mu.Unlock()

		_, _, err := ctrl.ScreenshotFromSynced(ctx, ScreenshotOptions{TabID: tabID, Annotate: true})
		if err == nil {
			t.Fatalf("expected error when Page.captureScreenshot fails")
		}

		mock.mu.Lock()
		mounted := make(map[int]int, len(mock.mountedCtxs))
		for k, v := range mock.mountedCtxs {
			mounted[k] = v
		}
		unmounted := make(map[int]int, len(mock.unmountedCtxs))
		for k, v := range mock.unmountedCtxs {
			unmounted[k] = v
		}
		mock.mu.Unlock()

		if len(mounted) != 12 {
			t.Fatalf("expected 12 mounted frames before capture error, got %d", len(mounted))
		}
		for cid := range mounted {
			if unmounted[cid] != 1 {
				t.Fatalf("mounted context %d was not unmounted on capture error (unmounted=%d)", cid, unmounted[cid])
			}
		}
	})

	t.Run("ContextCancelMidMountUnmountsPartialMounts", func(t *testing.T) {
		mock := newAnnotMockCDP(t, 10, 5*time.Millisecond)
		ctrl, tabID := newAnnotController(t, mock)

		if _, err := ctrl.Snapshot(context.Background(), SnapshotOptions{TabID: tabID, Format: "json"}); err != nil {
			t.Fatalf("Snapshot failed: %v", err)
		}

		reqCtx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var cancelOnce sync.Once
		mock.resetMetrics()
		mock.mu.Lock()
		// Make frames 4..9 slow so frames 0..3 mount and deliver responses before reqCtx is canceled.
		for i := 4; i < 10; i++ {
			cid := mock.frameToCtx[fmt.Sprintf("F_%d", i)]
			mock.frameMountDelays[cid] = 300 * time.Millisecond
		}
		mock.onMountDone = func(_ int, totalMounted int) {
			if totalMounted >= 4 {
				cancelOnce.Do(func() {
					time.AfterFunc(25*time.Millisecond, cancel)
				})
			}
		}
		mock.mu.Unlock()

		_, _, err := ctrl.ScreenshotFromSynced(reqCtx, ScreenshotOptions{TabID: tabID, Annotate: true})
		if err == nil {
			t.Fatalf("expected error when caller context is canceled")
		}

		mock.mu.Lock()
		mounted := make(map[int]int, len(mock.mountedCtxs))
		for k, v := range mock.mountedCtxs {
			mounted[k] = v
		}
		unmounted := make(map[int]int, len(mock.unmountedCtxs))
		for k, v := range mock.unmountedCtxs {
			unmounted[k] = v
		}
		mock.mu.Unlock()

		if len(mounted) < 4 {
			t.Fatalf("expected at least 4 frames mounted before cancellation, got %d", len(mounted))
		}
		for cid := range mounted {
			if unmounted[cid] != 1 {
				t.Fatalf("partially mounted context %d was not unmounted after context cancellation (unmounted=%d)", cid, unmounted[cid])
			}
		}
	})
}

func TestAnnotatedScreenshotUnmountUsesContextIDWithoutCreateIsolatedWorld(t *testing.T) {
	mock := newAnnotMockCDP(t, 6, 5*time.Millisecond)
	ctrl, tabID := newAnnotController(t, mock)
	ctx := context.Background()

	if _, err := ctrl.Snapshot(ctx, SnapshotOptions{TabID: tabID, Format: "json"}); err != nil {
		t.Fatalf("Snapshot failed: %v", err)
	}

	ps, _, err := ctrl.PageFromSynced(ctx, tabID, false)
	if err != nil {
		t.Fatalf("PageFromSynced failed: %v", err)
	}

	// Clear the isolatedContexts cache on PageState; unmount must still use entry.ContextID directly.
	ps.mu.Lock()
	ps.isolatedContexts = make(map[string]int)
	ps.mu.Unlock()

	mock.resetMetrics()
	_, _, err = ctrl.ScreenshotFromSynced(ctx, ScreenshotOptions{TabID: tabID, Annotate: true})
	if err != nil {
		t.Fatalf("ScreenshotFromSynced failed: %v", err)
	}

	if got := mock.count("Page.createIsolatedWorld"); got != 0 {
		t.Fatalf("expected 0 Page.createIsolatedWorld RPCs when isolatedContexts cache is cleared, got %d", got)
	}
	mock.mu.Lock()
	unmountedCount := len(mock.unmountedCtxs)
	mock.mu.Unlock()
	if unmountedCount != 6 {
		t.Fatalf("expected all 6 frames unmounted via entry.ContextID, got %d", unmountedCount)
	}

	// Verify fallback to evalInFrame only when entry.ContextID <= 0 on a non-main frame.
	ctrl.mu.Lock()
	ctrl.snapshotFrames[1].ContextID = 0
	ctrl.mu.Unlock()
	ps.mu.Lock()
	ps.isolatedContexts = make(map[string]int)
	ps.mu.Unlock()

	mock.resetMetrics()
	_, _, err = ctrl.ScreenshotFromSynced(ctx, ScreenshotOptions{TabID: tabID, Annotate: true})
	if err != nil {
		t.Fatalf("ScreenshotFromSynced with zero ContextID subframe failed: %v", err)
	}
	if got := mock.count("Page.createIsolatedWorld"); got != 1 {
		t.Fatalf("expected exactly 1 Page.createIsolatedWorld fallback for non-main frame with ContextID=0, got %d", got)
	}
}
