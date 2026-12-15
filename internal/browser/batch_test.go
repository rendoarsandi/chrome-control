package browser_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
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

var resolveNodeIndexRe = regexp.MustCompile(`\}\)\((\d+)\)$`)

type batchMockCDP struct {
	server *httptest.Server
	rtt    time.Duration

	mu                        sync.Mutex
	elementCount              int
	methodCounts              map[string]int
	interceptFileChooserCalls []bool
	failNextInterceptCalls    int
	emitChooserOnClick        bool
	conn                      *websocket.Conn
	connWriteMu               *sync.Mutex
	resolveCalls              int
	resolveByIndex            map[int]int
	identityBaseCalls         int
	identityBaseByObj         map[string]int
	identityCheckCalls        int
	identityCheckByObj        map[string]int
	actionCalls               int
	releasedByObj             map[string]int
	totalReleased             int
	failResolveIndex          map[int]bool          // element index -> return null objectId
	extraResolveDelay         map[int]time.Duration // element index -> extra delay on ResolveNodeJS
	mutateIdentityObj         map[string]bool       // objectId -> return mutated sig on identity check
	firstResolveTime          time.Time
	firstActionTime           time.Time
	preResolveDone            bool
	preResolveMaxInFlight     int64
	inFlight                  atomic.Int64
	totalCalls                atomic.Int64
}

func newBatchMockCDP(t *testing.T, elementCount int, rtt time.Duration) *batchMockCDP {
	t.Helper()
	m := &batchMockCDP{
		rtt:                rtt,
		elementCount:       elementCount,
		methodCounts:       make(map[string]int),
		resolveByIndex:     make(map[int]int),
		identityBaseByObj:  make(map[string]int),
		identityCheckByObj: make(map[string]int),
		releasedByObj:      make(map[string]int),
		failResolveIndex:   make(map[int]bool),
		extraResolveDelay:  make(map[int]time.Duration),
		mutateIdentityObj:  make(map[string]bool),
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
		m.connWriteMu = &writeMu
		m.mu.Unlock()
		defer func() {
			m.mu.Lock()
			if m.conn == conn {
				m.conn = nil
				m.connWriteMu = nil
			}
			m.mu.Unlock()
		}()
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
				m.totalCalls.Add(1)
				m.mu.Lock()
				m.methodCounts[req.Method]++
				if !m.preResolveDone && cur > m.preResolveMaxInFlight {
					m.preResolveMaxInFlight = cur
				}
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
	t.Cleanup(m.server.Close)
	return m
}

func (m *batchMockCDP) resetMetrics() {
	m.mu.Lock()
	m.methodCounts = make(map[string]int)
	m.interceptFileChooserCalls = nil
	m.resolveCalls = 0
	m.resolveByIndex = make(map[int]int)
	m.identityBaseCalls = 0
	m.identityBaseByObj = make(map[string]int)
	m.identityCheckCalls = 0
	m.identityCheckByObj = make(map[string]int)
	m.actionCalls = 0
	m.releasedByObj = make(map[string]int)
	m.totalReleased = 0
	m.firstResolveTime = time.Time{}
	m.firstActionTime = time.Time{}
	m.preResolveDone = false
	m.preResolveMaxInFlight = 0
	m.mu.Unlock()
	m.totalCalls.Store(0)
}

func (m *batchMockCDP) emitEvent(sessionID, method string, params map[string]any) {
	m.mu.Lock()
	conn := m.conn
	wmu := m.connWriteMu
	m.mu.Unlock()
	if conn == nil || wmu == nil {
		return
	}
	ev := map[string]any{
		"method": method,
		"params": params,
	}
	if sessionID != "" {
		ev["sessionId"] = sessionID
	}
	wmu.Lock()
	_ = conn.WriteJSON(ev)
	wmu.Unlock()
}

func (m *batchMockCDP) waitForReleases(expected int, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		got := m.totalReleased
		m.mu.Unlock()
		if got >= expected {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (m *batchMockCDP) handle(id int64, sessionID, method string, params map[string]any) map[string]any {
	delay := m.rtt
	if method == "Runtime.evaluate" {
		if expr, _ := params["expression"].(string); strings.Contains(expr, "n && n.isConnected ? n : null") {
			m.mu.Lock()
			if m.firstResolveTime.IsZero() {
				m.firstResolveTime = time.Now()
			}
			m.mu.Unlock()
			if match := resolveNodeIndexRe.FindStringSubmatch(expr); len(match) == 2 {
				if idx, err := strconv.Atoi(match[1]); err == nil {
					m.mu.Lock()
					if extra, ok := m.extraResolveDelay[idx]; ok {
						delay += extra
					}
					m.mu.Unlock()
				}
			}
		}
	}
	if method == "Runtime.callFunctionOn" {
		fn, _ := params["functionDeclaration"].(string)
		if strings.Contains(fn, "checkStabilityMs") {
			m.mu.Lock()
			if !m.preResolveDone {
				m.preResolveDone = true
				m.firstActionTime = time.Now()
			}
			m.actionCalls++
			m.mu.Unlock()
		}
	}
	if method == "Runtime.releaseObject" {
		// Release calls are fire-and-forget; don't add artificial RTT delay to them.
		delay = 0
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
				{"targetId": "T1", "type": "page", "title": "BatchPage", "url": "https://example.test/batch"},
			},
		}
	case "Target.activateTarget", "Page.enable", "DOM.enable", "Accessibility.enable", "Input.dispatchKeyEvent", "Input.insertText":
		resp["result"] = map[string]any{}
	case "Page.setInterceptFileChooserDialog":
		enabled, _ := params["enabled"].(bool)
		m.mu.Lock()
		m.interceptFileChooserCalls = append(m.interceptFileChooserCalls, enabled)
		shouldFail := false
		if m.failNextInterceptCalls > 0 {
			m.failNextInterceptCalls--
			shouldFail = true
		}
		m.mu.Unlock()
		if shouldFail {
			resp["error"] = map[string]any{"code": -32000, "message": "setInterceptFileChooserDialog failed"}
		} else {
			resp["result"] = map[string]any{}
		}
	case "Input.dispatchMouseEvent":
		resp["result"] = map[string]any{}
		if typ, _ := params["type"].(string); typ == "mouseReleased" {
			m.mu.Lock()
			emitChooser := m.emitChooserOnClick
			m.mu.Unlock()
			if emitChooser {
				m.emitEvent(sessionID, "Page.fileChooserOpened", map[string]any{
					"frameId":       "F_0",
					"backendNodeId": 4242,
					"mode":          "selectSingle",
				})
			}
		}
	case "Target.attachToTarget":
		resp["result"] = map[string]any{"sessionId": "S_T1"}
	case "Page.getFrameTree":
		resp["result"] = map[string]any{
			"frameTree": map[string]any{
				"frame": map[string]any{
					"id":  "F_0",
					"url": "https://example.test/batch",
				},
			},
		}
	case "Page.createIsolatedWorld":
		resp["result"] = map[string]any{"executionContextId": 101}
	case "Runtime.releaseObject":
		objID, _ := params["objectId"].(string)
		m.mu.Lock()
		m.releasedByObj[objID]++
		m.totalReleased++
		m.mu.Unlock()
		resp["result"] = map[string]any{}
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
			idx := 0
			if match := resolveNodeIndexRe.FindStringSubmatch(expr); len(match) == 2 {
				idx, _ = strconv.Atoi(match[1])
			}
			m.mu.Lock()
			m.resolveCalls++
			m.resolveByIndex[idx]++
			shouldFail := m.failResolveIndex[idx]
			m.mu.Unlock()
			if shouldFail {
				resp["result"] = map[string]any{"result": map[string]any{"type": "object", "subtype": "null", "value": nil}}
				return resp
			}
			resp["result"] = map[string]any{"result": map[string]any{"type": "object", "objectId": fmt.Sprintf("OBJ_%d", idx)}}
			return resp
		}
		if strings.Contains(expr, "chrome-control.observation") {
			elems := make([]map[string]any, 0, m.elementCount)
			for i := 0; i < m.elementCount; i++ {
				elems = append(elems, map[string]any{
					"index":       i,
					"tag":         "button",
					"role":        "button",
					"name":        fmt.Sprintf("Btn %d", i),
					"disabled":    false,
					"in_viewport": true,
				})
			}
			data := map[string]any{
				"stamp":              "stamp_0",
				"title":              "BatchPage",
				"text":               "Batch test page",
				"text_truncated":     false,
				"elements_truncated": false,
				"elements":           elems,
			}
			resp["result"] = map[string]any{"result": map[string]any{"type": "object", "value": data}}
			return resp
		}
		resp["result"] = map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{"ok": true}}}
	case "Runtime.callFunctionOn":
		fn, _ := params["functionDeclaration"].(string)
		objID, _ := params["objectId"].(string)
		if strings.Contains(fn, "connected: Boolean(node && node.isConnected)") {
			m.mu.Lock()
			m.identityCheckCalls++
			m.identityCheckByObj[objID]++
			mutated := m.mutateIdentityObj[objID]
			m.mu.Unlock()
			sig := fmt.Sprintf(`{"tag":"BUTTON","text":"%s"}`, objID)
			if mutated {
				sig = fmt.Sprintf(`{"tag":"BUTTON","text":"MUTATED_%s"}`, objID)
			}
			resp["result"] = map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{
				"connected": true,
				"sig":       sig,
			}}}
			return resp
		}
		if strings.Contains(fn, "JSON.stringify({") && strings.Contains(fn, "node.getAttribute('aria-label')") {
			m.mu.Lock()
			m.identityBaseCalls++
			m.identityBaseByObj[objID]++
			m.mu.Unlock()
			sig := fmt.Sprintf(`{"tag":"BUTTON","text":"%s"}`, objID)
			resp["result"] = map[string]any{"result": map[string]any{"type": "string", "value": sig}}
			return resp
		}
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

func newBatchController(t *testing.T, mock *batchMockCDP) (*browser.BrowserController, string, []string) {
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
		t.Fatalf("connect failed: %v", err)
	}
	tabs, err := ctrl.Tabs(ctx)
	if err != nil || len(tabs) == 0 {
		t.Fatalf("tabs failed: %v %#v", err, tabs)
	}
	tabID := tabs[0].TabID
	if _, err := ctrl.SelectTab(ctx, tabID); err != nil {
		t.Fatalf("select tab failed: %v", err)
	}
	snap, err := ctrl.Snapshot(ctx, browser.SnapshotOptions{TabID: tabID, Format: "json"})
	if err != nil {
		t.Fatalf("snapshot failed: %v", err)
	}
	elements, _ := snap["elements"].([]map[string]any)
	refs := make([]string, 0, len(elements))
	for _, el := range elements {
		ref, _ := el["ref"].(string)
		refs = append(refs, ref)
	}
	return ctrl, tabID, refs
}

func TestBatchParallelPreResolution10Refs(t *testing.T) {
	mock := newBatchMockCDP(t, 10, 20*time.Millisecond)
	ctrl, tabID, refs := newBatchController(t, mock)
	if len(refs) != 10 {
		t.Fatalf("expected 10 refs, got %d", len(refs))
	}

	actions := make([]browser.PlannedAction, 10)
	for i := 0; i < 10; i++ {
		actions[i] = browser.PlannedAction{Action: "hover", Ref: refs[i]}
	}

	mock.resetMetrics()
	start := time.Now()
	res, err := ctrl.Batch(context.Background(), tabID, actions, nil, false)
	if err != nil {
		t.Fatalf("Batch failed: %v", err)
	}
	if completed, _ := res["completed"].(bool); !completed {
		t.Fatalf("expected completed=true, got %#v", res)
	}

	mock.waitForReleases(10, 500*time.Millisecond)

	mock.mu.Lock()
	totalPreStepElapsed := mock.firstActionTime.Sub(start)
	preResolveElapsed := mock.firstActionTime.Sub(mock.firstResolveTime)
	maxInFlight := mock.preResolveMaxInFlight
	resolveCalls := mock.resolveCalls
	identityBaseCalls := mock.identityBaseCalls
	identityCheckCalls := mock.identityCheckCalls
	step0Checks := mock.identityCheckByObj["OBJ_0"]
	stepChecks := make(map[string]int, len(mock.identityCheckByObj))
	for k, v := range mock.identityCheckByObj {
		stepChecks[k] = v
	}
	released := make(map[string]int, len(mock.releasedByObj))
	for k, v := range mock.releasedByObj {
		released[k] = v
	}
	mock.mu.Unlock()

	t.Logf("10-ref Batch pre-resolution: preResolveElapsed=%v totalPreStepElapsed=%v maxInFlight=%d resolveCalls=%d identityBaseCalls=%d identityCheckCalls=%d",
		preResolveElapsed, totalPreStepElapsed, maxInFlight, resolveCalls, identityBaseCalls, identityCheckCalls)

	if maxInFlight < 5 {
		t.Fatalf("expected maxInFlight >= 5 during pre-resolution, got %d", maxInFlight)
	}
	if preResolveElapsed >= 60*time.Millisecond {
		t.Fatalf("expected pre-execution setup < 60ms at 20ms RTT, got %v", preResolveElapsed)
	}
	if resolveCalls != 10 {
		t.Fatalf("expected 10 ResolveNodeJS calls, got %d", resolveCalls)
	}
	if identityBaseCalls != 10 {
		t.Fatalf("expected 10 baseline IdentityJS calls, got %d", identityBaseCalls)
	}
	if step0Checks != 0 {
		t.Fatalf("expected 0 identity re-checks for step 0 (OBJ_0), got %d", step0Checks)
	}
	if identityCheckCalls != 9 {
		t.Fatalf("expected 9 identity re-checks for steps 1..9, got %d", identityCheckCalls)
	}
	for i := 1; i < 10; i++ {
		objID := fmt.Sprintf("OBJ_%d", i)
		if stepChecks[objID] != 1 {
			t.Fatalf("expected 1 identity re-check for %s, got %d", objID, stepChecks[objID])
		}
	}
	for i := 0; i < 10; i++ {
		objID := fmt.Sprintf("OBJ_%d", i)
		if released[objID] != 1 {
			t.Fatalf("expected 1 releaseObject call for %s, got %d", objID, released[objID])
		}
	}
}

func TestBatchDuplicateRefsResolveAndReleaseOnce(t *testing.T) {
	mock := newBatchMockCDP(t, 3, 5*time.Millisecond)
	ctrl, tabID, refs := newBatchController(t, mock)

	actions := []browser.PlannedAction{
		{Action: "hover", Ref: refs[0]},
		{Action: "hover", Ref: refs[1]},
		{Action: "hover", Ref: refs[0]},
		{Action: "hover", Ref: refs[1]},
	}

	mock.resetMetrics()
	res, err := ctrl.Batch(context.Background(), tabID, actions, nil, false)
	if err != nil {
		t.Fatalf("Batch failed: %v", err)
	}
	if completed, _ := res["completed"].(bool); !completed {
		t.Fatalf("expected completed=true, got %#v", res)
	}

	mock.waitForReleases(2, 500*time.Millisecond)
	// Brief wait to catch any erroneous extra releaseObject calls.
	time.Sleep(30 * time.Millisecond)

	mock.mu.Lock()
	resolveCalls := mock.resolveCalls
	identityBaseCalls := mock.identityBaseCalls
	identityCheckCalls := mock.identityCheckCalls
	totalReleased := mock.totalReleased
	rel0 := mock.releasedByObj["OBJ_0"]
	rel1 := mock.releasedByObj["OBJ_1"]
	mock.mu.Unlock()

	if resolveCalls != 2 {
		t.Fatalf("expected 2 ResolveNodeJS calls for 2 unique refs, got %d", resolveCalls)
	}
	if identityBaseCalls != 2 {
		t.Fatalf("expected 2 baseline IdentityJS calls for 2 unique refs, got %d", identityBaseCalls)
	}
	if identityCheckCalls != 3 {
		t.Fatalf("expected 3 identity re-checks (steps 1, 2, 3), got %d", identityCheckCalls)
	}
	if totalReleased != 2 || rel0 != 1 || rel1 != 1 {
		t.Fatalf("expected 1 releaseObject per unique objectId (total=2, OBJ_0=1, OBJ_1=1), got total=%d OBJ_0=%d OBJ_1=%d", totalReleased, rel0, rel1)
	}
}

func TestBatchParallelPreResolutionFailFastAndCleanup(t *testing.T) {
	mock := newBatchMockCDP(t, 5, 5*time.Millisecond)
	ctrl, tabID, refs := newBatchController(t, mock)

	// Refs 0 and 1 resolve quickly (5ms + 5ms = 10ms) and acquire OBJ_0 and OBJ_1.
	// Ref 2 fails at 25ms (5ms base + 20ms extra) with null objectId -> STALE_REF.
	// Refs 3 and 4 are slow (500ms extra) and must be canceled when ref 2 fails.
	mock.mu.Lock()
	mock.failResolveIndex[2] = true
	mock.extraResolveDelay[2] = 20 * time.Millisecond
	mock.extraResolveDelay[3] = 500 * time.Millisecond
	mock.extraResolveDelay[4] = 500 * time.Millisecond
	mock.mu.Unlock()

	actions := make([]browser.PlannedAction, 5)
	for i := 0; i < 5; i++ {
		actions[i] = browser.PlannedAction{Action: "hover", Ref: refs[i]}
	}

	mock.resetMetrics()
	start := time.Now()
	_, err := ctrl.Batch(context.Background(), tabID, actions, nil, false)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("expected STALE_REF error, got nil")
	}
	var ce *errs.ControlError
	if !errors.As(err, &ce) || ce.Code != "STALE_REF" {
		t.Fatalf("expected STALE_REF ControlError, got %T: %v", err, err)
	}
	if elapsed >= 250*time.Millisecond {
		t.Fatalf("expected fail-fast cancellation well before 500ms slow siblings, got %v", elapsed)
	}

	mock.waitForReleases(2, 500*time.Millisecond)

	mock.mu.Lock()
	actionCalls := mock.actionCalls
	rel0 := mock.releasedByObj["OBJ_0"]
	rel1 := mock.releasedByObj["OBJ_1"]
	mock.mu.Unlock()

	if actionCalls != 0 {
		t.Fatalf("expected 0 action calls when pre-resolution fails, got %d", actionCalls)
	}
	if rel0 != 1 || rel1 != 1 {
		t.Fatalf("expected acquired handles OBJ_0 and OBJ_1 to be released once each, got OBJ_0=%d OBJ_1=%d", rel0, rel1)
	}
}

func TestBatchPreValidationRejectsInvalidRefWithoutCDPCalls(t *testing.T) {
	mock := newBatchMockCDP(t, 2, 5*time.Millisecond)
	ctrl, tabID, refs := newBatchController(t, mock)

	actions := []browser.PlannedAction{
		{Action: "hover", Ref: refs[0]},
		{Action: "hover", Ref: "s999:e999"},
	}

	mock.resetMetrics()
	_, err := ctrl.Batch(context.Background(), tabID, actions, nil, false)
	if err == nil {
		t.Fatalf("expected STALE_REF error for unknown ref, got nil")
	}
	var ce *errs.ControlError
	if !errors.As(err, &ce) || ce.Code != "STALE_REF" {
		t.Fatalf("expected STALE_REF ControlError, got %T: %v", err, err)
	}
	mock.mu.Lock()
	resolveCalls := mock.resolveCalls
	identityBaseCalls := mock.identityBaseCalls
	actionCalls := mock.actionCalls
	mock.mu.Unlock()
	if resolveCalls != 0 || identityBaseCalls != 0 || actionCalls != 0 {
		t.Fatalf("expected 0 ref-resolution or action CDP calls when pre-validation fails, got resolve=%d identity=%d action=%d",
			resolveCalls, identityBaseCalls, actionCalls)
	}
}

func TestBatchStep1IdentityCheckRunsAfterWait(t *testing.T) {
	mock := newBatchMockCDP(t, 2, 5*time.Millisecond)
	ctrl, tabID, refs := newBatchController(t, mock)

	// Simulate mutation of OBJ_1 so step 1's identity check detects it.
	mock.mu.Lock()
	mock.mutateIdentityObj["OBJ_1"] = true
	mock.mu.Unlock()

	actions := []browser.PlannedAction{
		{Action: "wait", Milliseconds: 1},
		{Action: "hover", Ref: refs[1]},
	}

	mock.resetMetrics()
	res, err := ctrl.Batch(context.Background(), tabID, actions, nil, false)
	if err != nil {
		t.Fatalf("Batch returned unexpected top-level error: %v", err)
	}
	if completed, _ := res["completed"].(bool); completed {
		t.Fatalf("expected completed=false when step 1 identity check fails, got %#v", res)
	}
	stopped, _ := res["stopped"].(map[string]any)
	if stopped == nil || stopped["index"] != 1 || stopped["reason"] != "action_error" {
		t.Fatalf("expected stopped at index 1 with reason action_error, got %#v", stopped)
	}
	errDesc, ok := stopped["error"].(errs.ErrorDescription)
	if !ok || errDesc.Code != "STALE_REF" {
		t.Fatalf("expected STALE_REF in stopped.error, got %#v", stopped["error"])
	}

	mock.mu.Lock()
	checks := mock.identityCheckByObj["OBJ_1"]
	actionsRun := mock.actionCalls
	mock.mu.Unlock()
	if checks != 1 {
		t.Fatalf("expected 1 identity check for step 1 after wait, got %d", checks)
	}
	if actionsRun != 0 {
		t.Fatalf("expected 0 hover action calls after identity check failed, got %d", actionsRun)
	}
}

func TestFileChooserInterceptEnabledOncePerSession(t *testing.T) {
	mock := newBatchMockCDP(t, 10, 5*time.Millisecond)
	ctrl, tabID, refs := newBatchController(t, mock)
	if len(refs) != 10 {
		t.Fatalf("expected 10 refs, got %d", len(refs))
	}

	ctx := context.Background()
	noSnap := false

	// 1. Repeated single clicks should enable interception once and never disable it.
	mock.resetMetrics()
	if _, err := ctrl.Action(ctx, "click", browser.ActionArgs{TabID: tabID, Ref: refs[0], Snapshot: &noSnap}); err != nil {
		t.Fatalf("first click failed: %v", err)
	}
	snap, err := ctrl.Snapshot(ctx, browser.SnapshotOptions{TabID: tabID, Format: "json"})
	if err != nil {
		t.Fatalf("snapshot after first click failed: %v", err)
	}
	elems, _ := snap["elements"].([]map[string]any)
	refs = refs[:0]
	for _, el := range elems {
		ref, _ := el["ref"].(string)
		refs = append(refs, ref)
	}
	if _, err := ctrl.Action(ctx, "click", browser.ActionArgs{TabID: tabID, Ref: refs[1], Snapshot: &noSnap}); err != nil {
		t.Fatalf("second click failed: %v", err)
	}

	// 2. A 10-click batch on the same session should send zero additional intercept RPCs.
	snap, err = ctrl.Snapshot(ctx, browser.SnapshotOptions{TabID: tabID, Format: "json"})
	if err != nil {
		t.Fatalf("snapshot before batch failed: %v", err)
	}
	elems, _ = snap["elements"].([]map[string]any)
	refs = refs[:0]
	for _, el := range elems {
		ref, _ := el["ref"].(string)
		refs = append(refs, ref)
	}
	actions := make([]browser.PlannedAction, 10)
	for i := 0; i < 10; i++ {
		actions[i] = browser.PlannedAction{Action: "click", Ref: refs[i]}
	}
	res, err := ctrl.Batch(ctx, tabID, actions, nil, false)
	if err != nil {
		t.Fatalf("10-click batch failed: %v", err)
	}
	if completed, _ := res["completed"].(bool); !completed {
		t.Fatalf("expected completed=true for 10-click batch, got %#v", res)
	}

	mock.mu.Lock()
	interceptCalls := append([]bool(nil), mock.interceptFileChooserCalls...)
	mock.mu.Unlock()

	if len(interceptCalls) != 1 || !interceptCalls[0] {
		t.Fatalf("expected exactly 1 Page.setInterceptFileChooserDialog(enabled=true) call across session, got %v", interceptCalls)
	}

	// 3. Verify Page.fileChooserOpened still populates ps.fileChooser on a subsequent click.
	snap, err = ctrl.Snapshot(ctx, browser.SnapshotOptions{TabID: tabID, Format: "json"})
	if err != nil {
		t.Fatalf("snapshot before file chooser click failed: %v", err)
	}
	elems, _ = snap["elements"].([]map[string]any)
	firstRef, _ := elems[0]["ref"].(string)

	mock.mu.Lock()
	mock.emitChooserOnClick = true
	mock.mu.Unlock()

	clickRes, err := ctrl.Action(ctx, "click", browser.ActionArgs{TabID: tabID, Ref: firstRef, Snapshot: &noSnap})
	if err != nil {
		t.Fatalf("file chooser click failed: %v", err)
	}
	fc, ok := clickRes["file_chooser"].(map[string]any)
	if !ok || fc == nil {
		t.Fatalf("expected file_chooser hint in click response, got %#v", clickRes)
	}
	if mult, _ := fc["multiple"].(bool); mult {
		t.Fatalf("expected multiple=false for selectSingle chooser, got %#v", fc)
	}

	mock.mu.Lock()
	totalInterceptCalls := len(mock.interceptFileChooserCalls)
	mock.mu.Unlock()
	if totalInterceptCalls != 1 {
		t.Fatalf("expected still only 1 Page.setInterceptFileChooserDialog call after chooser click, got %d", totalInterceptCalls)
	}
}

func TestFileChooserInterceptRetriesAfterFailureAndCrash(t *testing.T) {
	mock := newBatchMockCDP(t, 3, 5*time.Millisecond)
	ctrl, tabID, refs := newBatchController(t, mock)

	ctx := context.Background()
	noSnap := false

	// Inject a failure on the first Page.setInterceptFileChooserDialog call.
	mock.mu.Lock()
	mock.failNextInterceptCalls = 1
	mock.mu.Unlock()
	mock.resetMetrics()

	// Click 1: intercept call fails, but click still succeeds and flag remains false.
	if _, err := ctrl.Action(ctx, "click", browser.ActionArgs{TabID: tabID, Ref: refs[0], Snapshot: &noSnap}); err != nil {
		t.Fatalf("click 1 should succeed even when setInterceptFileChooserDialog fails: %v", err)
	}

	// Click 2: retries setInterceptFileChooserDialog and succeeds, caching the flag.
	snap, err := ctrl.Snapshot(ctx, browser.SnapshotOptions{TabID: tabID, Format: "json"})
	if err != nil {
		t.Fatalf("snapshot failed: %v", err)
	}
	elems, _ := snap["elements"].([]map[string]any)
	ref1, _ := elems[1]["ref"].(string)
	if _, err := ctrl.Action(ctx, "click", browser.ActionArgs{TabID: tabID, Ref: ref1, Snapshot: &noSnap}); err != nil {
		t.Fatalf("click 2 failed: %v", err)
	}

	// Click 3: already cached, so no additional intercept call.
	snap, err = ctrl.Snapshot(ctx, browser.SnapshotOptions{TabID: tabID, Format: "json"})
	if err != nil {
		t.Fatalf("snapshot failed: %v", err)
	}
	elems, _ = snap["elements"].([]map[string]any)
	ref2, _ := elems[2]["ref"].(string)
	if _, err := ctrl.Action(ctx, "click", browser.ActionArgs{TabID: tabID, Ref: ref2, Snapshot: &noSnap}); err != nil {
		t.Fatalf("click 3 failed: %v", err)
	}

	mock.mu.Lock()
	callsAfterRetry := append([]bool(nil), mock.interceptFileChooserCalls...)
	mock.mu.Unlock()
	if len(callsAfterRetry) != 2 || !callsAfterRetry[0] || !callsAfterRetry[1] {
		t.Fatalf("expected 2 enable calls (1 failed + 1 retry), got %v", callsAfterRetry)
	}

	// Simulate renderer crash followed by main-frame navigation recovery.
	mock.emitEvent("S_T1", "Inspector.targetCrashed", map[string]any{})
	time.Sleep(20 * time.Millisecond)
	mock.emitEvent("S_T1", "Page.frameNavigated", map[string]any{
		"frame": map[string]any{
			"id":  "F_0",
			"url": "https://example.test/recovered",
		},
	})
	time.Sleep(20 * time.Millisecond)

	// Click 4 after crash recovery must re-enable file chooser interception.
	snap, err = ctrl.Snapshot(ctx, browser.SnapshotOptions{TabID: tabID, Format: "json"})
	if err != nil {
		t.Fatalf("snapshot after crash recovery failed: %v", err)
	}
	elems, _ = snap["elements"].([]map[string]any)
	ref0, _ := elems[0]["ref"].(string)
	if _, err := ctrl.Action(ctx, "click", browser.ActionArgs{TabID: tabID, Ref: ref0, Snapshot: &noSnap}); err != nil {
		t.Fatalf("click 4 after crash recovery failed: %v", err)
	}

	mock.mu.Lock()
	callsAfterCrash := append([]bool(nil), mock.interceptFileChooserCalls...)
	mock.mu.Unlock()
	if len(callsAfterCrash) != 3 || !callsAfterCrash[2] {
		t.Fatalf("expected 3rd enable call after Inspector.targetCrashed recovery, got %v", callsAfterCrash)
	}
}

func TestClickAndBatch10ClickRTTMeasurement(t *testing.T) {
	newTimedCtrl := func(t *testing.T, mock *batchMockCDP) (*browser.BrowserController, string, []string) {
		t.Helper()
		cfg := config.Config{
			Endpoint:       mock.server.URL,
			ActionTimeout:  15000,
			RequestTimeout: 20000,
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
		if _, err := ctrl.SelectTab(ctx, tabID); err != nil {
			t.Fatalf("select tab failed: %v", err)
		}
		snap, err := ctrl.Snapshot(ctx, browser.SnapshotOptions{TabID: tabID, Format: "json"})
		if err != nil {
			t.Fatalf("snapshot failed: %v", err)
		}
		elements, _ := snap["elements"].([]map[string]any)
		refs := make([]string, 0, len(elements))
		for _, el := range elements {
			ref, _ := el["ref"].(string)
			refs = append(refs, ref)
		}
		return ctrl, tabID, refs
	}

	for _, rtt := range []time.Duration{20 * time.Millisecond, 50 * time.Millisecond} {
		t.Run(fmt.Sprintf("rtt_%dms", rtt.Milliseconds()), func(t *testing.T) {
			mock := newBatchMockCDP(t, 10, rtt)
			ctrl, tabID, refs := newTimedCtrl(t, mock)
			ctx := context.Background()
			noSnap := false

			// Cold single click (first click on session).
			mock.resetMetrics()
			start := time.Now()
			if _, err := ctrl.Action(ctx, "click", browser.ActionArgs{TabID: tabID, Ref: refs[0], Snapshot: &noSnap}); err != nil {
				t.Fatalf("single click failed: %v", err)
			}
			singleElapsed := time.Since(start)
			mock.mu.Lock()
			singleIntercepts := mock.methodCounts["Page.setInterceptFileChooserDialog"]
			singleTotal := mock.totalCalls.Load()
			mock.mu.Unlock()

			// Warm single click (repeat click on same session).
			snap, err := ctrl.Snapshot(ctx, browser.SnapshotOptions{TabID: tabID, Format: "json"})
			if err != nil {
				t.Fatalf("snapshot failed: %v", err)
			}
			elems, _ := snap["elements"].([]map[string]any)
			ref1, _ := elems[1]["ref"].(string)
			mock.resetMetrics()
			start = time.Now()
			if _, err := ctrl.Action(ctx, "click", browser.ActionArgs{TabID: tabID, Ref: ref1, Snapshot: &noSnap}); err != nil {
				t.Fatalf("repeat single click failed: %v", err)
			}
			repeatElapsed := time.Since(start)
			mock.mu.Lock()
			repeatIntercepts := mock.methodCounts["Page.setInterceptFileChooserDialog"]
			repeatTotal := mock.totalCalls.Load()
			mock.mu.Unlock()

			// 10-click batch on a fresh controller so batch starts cold.
			mock2 := newBatchMockCDP(t, 10, rtt)
			ctrl2, tabID2, refs2 := newTimedCtrl(t, mock2)
			actions := make([]browser.PlannedAction, 10)
			for i := 0; i < 10; i++ {
				actions[i] = browser.PlannedAction{Action: "click", Ref: refs2[i]}
			}
			mock2.resetMetrics()
			start = time.Now()
			res, err := ctrl2.Batch(ctx, tabID2, actions, nil, false)
			if err != nil {
				t.Fatalf("10-click batch failed: %v", err)
			}
			if completed, _ := res["completed"].(bool); !completed {
				t.Fatalf("expected completed=true, got %#v", res)
			}
			batchElapsed := time.Since(start)
			mock2.mu.Lock()
			batchIntercepts := mock2.methodCounts["Page.setInterceptFileChooserDialog"]
			batchTotal := mock2.totalCalls.Load()
			mock2.mu.Unlock()

			t.Logf("RTT=%v | first click: elapsed=%v totalRPCs=%d interceptRPCs=%d | repeat click: elapsed=%v totalRPCs=%d interceptRPCs=%d | 10-click batch: elapsed=%v totalRPCs=%d interceptRPCs=%d",
				rtt, singleElapsed, singleTotal, singleIntercepts, repeatElapsed, repeatTotal, repeatIntercepts, batchElapsed, batchTotal, batchIntercepts)

			if singleIntercepts != 1 {
				t.Fatalf("expected 1 intercept RPC on first click, got %d", singleIntercepts)
			}
			if repeatIntercepts != 0 {
				t.Fatalf("expected 0 intercept RPCs on repeat click, got %d", repeatIntercepts)
			}
			if batchIntercepts != 1 {
				t.Fatalf("expected 1 intercept RPC on cold 10-click batch, got %d", batchIntercepts)
			}
		})
	}
}
