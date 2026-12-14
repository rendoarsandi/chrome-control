package browser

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
	"github.com/rendoarsandi/chrome-control/internal/config"
)

type mockLoadWaitCDP struct {
	srv  *httptest.Server
	ctrl *BrowserController
	tab  string
	ps   *PageState

	mu                 sync.Mutex
	conn               *websocket.Conn
	writeMu            sync.Mutex
	readyState         string
	evalCount          int
	evalContextIDs     []int
	isolatedWorldCount int
	runtimeEnableCount int
	evalStartedCh      chan struct{}
}

func newMockLoadWaitCDP(tb testing.TB, actionTimeoutMs int) *mockLoadWaitCDP {
	tb.Helper()
	m := &mockLoadWaitCDP{
		readyState:    "loading",
		evalStartedCh: make(chan struct{}, 16),
	}

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	mux := http.NewServeMux()
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Browser":              "Chrome/130.0.0.0",
			"webSocketDebuggerUrl": "ws://" + r.Host + "/devtools/browser/mock",
		})
	})
	mux.HandleFunc("/devtools/browser/mock", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		m.mu.Lock()
		m.conn = conn
		m.mu.Unlock()
		defer conn.Close()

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

			resp := map[string]any{"id": req.ID}
			if req.SessionID != "" {
				resp["sessionId"] = req.SessionID
			}

			switch req.Method {
			case "Runtime.enable":
				m.mu.Lock()
				m.runtimeEnableCount++
				m.mu.Unlock()
				resp["result"] = map[string]any{}
			case "Target.getTargets":
				resp["result"] = map[string]any{
					"targetInfos": []map[string]any{
						{"targetId": "T1", "type": "page", "title": "Test", "url": "https://example.test/page"},
					},
				}
			case "Target.attachToTarget":
				resp["result"] = map[string]any{"sessionId": "S_T1"}
			case "Target.activateTarget", "Page.enable", "DOM.enable", "Page.setInterceptFileChooserDialog":
				resp["result"] = map[string]any{}
			case "Page.getFrameTree":
				resp["result"] = map[string]any{
					"frameTree": map[string]any{
						"frame": map[string]any{"id": "F_0", "url": "https://example.test/page"},
					},
				}
			case "Page.createIsolatedWorld":
				m.mu.Lock()
				m.isolatedWorldCount++
				m.mu.Unlock()
				resp["result"] = map[string]any{"executionContextId": 100}
			case "Runtime.evaluate":
				expr, _ := req.Params["expression"].(string)
				cid := 0
				if f, ok := req.Params["contextId"].(float64); ok {
					cid = int(f)
				}
				m.mu.Lock()
				rs := m.readyState
				if strings.Contains(expr, "document.readyState") {
					m.evalCount++
					m.evalContextIDs = append(m.evalContextIDs, cid)
				}
				m.mu.Unlock()
				if strings.Contains(expr, "document.readyState") {
					select {
					case m.evalStartedCh <- struct{}{}:
					default:
					}
					resp["result"] = map[string]any{"result": map[string]any{"type": "string", "value": rs}}
				} else {
					resp["result"] = map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{"ok": true}}}
				}
			default:
				resp["result"] = map[string]any{}
			}

			m.writeMu.Lock()
			_ = conn.WriteJSON(resp)
			m.writeMu.Unlock()
		}
	})

	m.srv = httptest.NewServer(mux)
	m.ctrl = NewController(config.Config{
		Endpoint:       m.srv.URL,
		ActionTimeout:  actionTimeoutMs,
		RequestTimeout: 10000,
		SnapshotFormat: "json",
	}, Options{})

	ps, id, err := m.ctrl.Page(context.Background(), "", false)
	if err != nil {
		m.srv.Close()
		tb.Fatalf("attach page: %v", err)
	}
	m.ps = ps
	m.tab = id
	return m
}

func (m *mockLoadWaitCDP) close() {
	m.ctrl.Disconnect()
	m.srv.Close()
}

func (m *mockLoadWaitCDP) setReadyState(state string) {
	m.mu.Lock()
	m.readyState = state
	m.mu.Unlock()
}

func (m *mockLoadWaitCDP) resetCounts() {
	m.mu.Lock()
	m.evalCount = 0
	m.evalContextIDs = nil
	m.isolatedWorldCount = 0
	m.runtimeEnableCount = 0
	m.mu.Unlock()
	for {
		select {
		case <-m.evalStartedCh:
		default:
			return
		}
	}
}

func (m *mockLoadWaitCDP) counts() (evals, isolatedWorlds, runtimeEnables int, ctxIDs []int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ctxIDs = append([]int(nil), m.evalContextIDs...)
	return m.evalCount, m.isolatedWorldCount, m.runtimeEnableCount, ctxIDs
}

func (m *mockLoadWaitCDP) emitEvent(sessionID, method string, params map[string]any) {
	m.mu.Lock()
	conn := m.conn
	m.mu.Unlock()
	if conn == nil {
		return
	}
	if params == nil {
		params = map[string]any{}
	}
	ev := map[string]any{
		"sessionId": sessionID,
		"method":    method,
		"params":    params,
	}
	m.writeMu.Lock()
	_ = conn.WriteJSON(ev)
	m.writeMu.Unlock()
}

func TestWaitForLoadState_AlreadyLoadedReturnsImmediately(t *testing.T) {
	m := newMockLoadWaitCDP(t, 5000)
	defer m.close()

	cases := []struct {
		name       string
		readyState string
		call       func(ctx context.Context) error
	}{
		{
			name:       "waitForDocumentReady_interactive",
			readyState: "interactive",
			call: func(ctx context.Context) error {
				return m.ctrl.waitForDocumentReady(ctx, m.ps, 2*time.Second)
			},
		},
		{
			name:       "waitForDocumentReady_complete",
			readyState: "complete",
			call: func(ctx context.Context) error {
				return m.ctrl.waitForDocumentReady(ctx, m.ps, 2*time.Second)
			},
		},
		{
			name:       "WaitForLoadState_domcontentloaded_interactive",
			readyState: "interactive",
			call: func(ctx context.Context) error {
				res, err := m.ctrl.WaitForLoadState(ctx, m.tab, "domcontentloaded")
				if err != nil {
					return err
				}
				if res["loaded"] != true || res["state"] != "domcontentloaded" {
					t.Fatalf("unexpected result: %#v", res)
				}
				return nil
			},
		},
		{
			name:       "WaitForLoadState_load_complete",
			readyState: "complete",
			call: func(ctx context.Context) error {
				res, err := m.ctrl.WaitForLoadState(ctx, m.tab, "load")
				if err != nil {
					return err
				}
				if res["loaded"] != true || res["state"] != "load" {
					t.Fatalf("unexpected result: %#v", res)
				}
				return nil
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m.setReadyState(tc.readyState)
			m.resetCounts()

			start := time.Now()
			if err := tc.call(context.Background()); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			elapsed := time.Since(start)
			if elapsed > 100*time.Millisecond {
				t.Fatalf("expected immediate return for already loaded page, took %v", elapsed)
			}

			evals, isolated, rtEnables, ctxIDs := m.counts()
			if evals != 1 {
				t.Fatalf("Runtime.evaluate count = %d, want 1", evals)
			}
			if isolated != 0 {
				t.Fatalf("Page.createIsolatedWorld count = %d, want 0", isolated)
			}
			if rtEnables != 0 {
				t.Fatalf("Runtime.enable count = %d, want 0", rtEnables)
			}
			if len(ctxIDs) != 1 || ctxIDs[0] != 0 {
				t.Fatalf("expected main-world ctxID=0, got %v", ctxIDs)
			}
		})
	}
}

func TestWaitForLoadState_EventDrivenAndNoPollingRegression(t *testing.T) {
	m := newMockLoadWaitCDP(t, 5000)
	defer m.close()

	t.Run("waitForDocumentReady_domContentEventFired", func(t *testing.T) {
		m.setReadyState("loading")
		m.resetCounts()

		emittedCh := make(chan time.Time, 1)
		go func() {
			<-m.evalStartedCh
			time.Sleep(220 * time.Millisecond)
			emittedCh <- time.Now()
			m.emitEvent("S_T1", "Page.domContentEventFired", map[string]any{"timestamp": 1.0})
		}()

		if err := m.ctrl.waitForDocumentReady(context.Background(), m.ps, 2*time.Second); err != nil {
			t.Fatalf("waitForDocumentReady: %v", err)
		}
		wakeLatency := time.Since(<-emittedCh)
		if wakeLatency > 25*time.Millisecond {
			t.Fatalf("post-ready wake latency = %v, want < 25ms", wakeLatency)
		}

		evals, isolated, rtEnables, ctxIDs := m.counts()
		if evals > 1 {
			t.Fatalf("Runtime.evaluate count = %d, want <= 1 (regression to polling)", evals)
		}
		if isolated != 0 {
			t.Fatalf("Page.createIsolatedWorld count = %d, want 0", isolated)
		}
		if rtEnables != 0 {
			t.Fatalf("Runtime.enable count = %d, want 0", rtEnables)
		}
		for _, cid := range ctxIDs {
			if cid != 0 {
				t.Fatalf("expected main-world ctxID=0, got %v", ctxIDs)
			}
		}
	})

	t.Run("waitForDocumentReady_loadEventFired", func(t *testing.T) {
		m.setReadyState("loading")
		m.resetCounts()

		emittedCh := make(chan time.Time, 1)
		go func() {
			<-m.evalStartedCh
			time.Sleep(15 * time.Millisecond)
			emittedCh <- time.Now()
			m.emitEvent("S_T1", "Page.loadEventFired", map[string]any{"timestamp": 2.0})
		}()

		if err := m.ctrl.waitForDocumentReady(context.Background(), m.ps, 2*time.Second); err != nil {
			t.Fatalf("waitForDocumentReady: %v", err)
		}
		if wakeLatency := time.Since(<-emittedCh); wakeLatency > 25*time.Millisecond {
			t.Fatalf("post-ready wake latency = %v, want < 25ms", wakeLatency)
		}
		evals, isolated, rtEnables, _ := m.counts()
		if evals > 1 || isolated != 0 || rtEnables != 0 {
			t.Fatalf("unexpected RPC counts: evals=%d isolated=%d rtEnables=%d", evals, isolated, rtEnables)
		}
	})

	t.Run("WaitForLoadState_load_ignoresDomContentAndOtherSessions", func(t *testing.T) {
		// Even if readyState is "interactive", "load" must wait for Page.loadEventFired.
		m.setReadyState("interactive")
		m.resetCounts()

		loadEmittedCh := make(chan time.Time, 1)
		go func() {
			<-m.evalStartedCh
			time.Sleep(20 * time.Millisecond)
			m.emitEvent("S_T1", "Page.domContentEventFired", map[string]any{"timestamp": 3.0})
			time.Sleep(20 * time.Millisecond)
			m.emitEvent("S_OTHER", "Page.loadEventFired", map[string]any{"timestamp": 4.0})
			time.Sleep(200 * time.Millisecond)
			loadEmittedCh <- time.Now()
			m.emitEvent("S_T1", "Page.loadEventFired", map[string]any{"timestamp": 5.0})
		}()

		res, err := m.ctrl.WaitForLoadState(context.Background(), m.tab, "load")
		if err != nil {
			t.Fatalf("WaitForLoadState(load): %v", err)
		}
		var loadEmittedAt time.Time
		select {
		case loadEmittedAt = <-loadEmittedCh:
		default:
			t.Fatalf("WaitForLoadState(load) returned before Page.loadEventFired on target session")
		}
		if wakeLatency := time.Since(loadEmittedAt); wakeLatency > 25*time.Millisecond {
			t.Fatalf("post-ready wake latency = %v, want < 25ms", wakeLatency)
		}
		if res["loaded"] != true || res["state"] != "load" {
			t.Fatalf("unexpected response: %#v", res)
		}

		evals, isolated, rtEnables, _ := m.counts()
		if evals > 1 {
			t.Fatalf("Runtime.evaluate count = %d, want <= 1 (regression to polling)", evals)
		}
		if isolated != 0 {
			t.Fatalf("Page.createIsolatedWorld count = %d, want 0", isolated)
		}
		if rtEnables != 0 {
			t.Fatalf("Runtime.enable count = %d, want 0", rtEnables)
		}
	})
}

func TestWaitForLoadState_FallbackWithoutEvents(t *testing.T) {
	origFallback := documentReadyFallbackInterval
	documentReadyFallbackInterval = 40 * time.Millisecond
	t.Cleanup(func() { documentReadyFallbackInterval = origFallback })

	m := newMockLoadWaitCDP(t, 5000)
	defer m.close()

	m.setReadyState("loading")
	m.resetCounts()

	go func() {
		<-m.evalStartedCh
		time.Sleep(25 * time.Millisecond)
		m.setReadyState("complete")
	}()

	start := time.Now()
	res, err := m.ctrl.WaitForLoadState(context.Background(), m.tab, "load")
	if err != nil {
		t.Fatalf("WaitForLoadState(load) fallback: %v", err)
	}
	if res["loaded"] != true || res["state"] != "load" {
		t.Fatalf("unexpected response: %#v", res)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("expected fallback check to resolve promptly, took %v", elapsed)
	}
}

func TestWaitForLoadState_TimeoutAndCancel(t *testing.T) {
	m := newMockLoadWaitCDP(t, 80)
	defer m.close()

	t.Run("timeout_returns_nil", func(t *testing.T) {
		m.setReadyState("loading")
		m.resetCounts()

		start := time.Now()
		res, err := m.ctrl.WaitForLoadState(context.Background(), m.tab, "load")
		if err != nil {
			t.Fatalf("expected nil error on timeout, got %v", err)
		}
		if res["loaded"] != true || res["state"] != "load" {
			t.Fatalf("unexpected response on timeout: %#v", res)
		}
		if elapsed := time.Since(start); elapsed < 60*time.Millisecond || elapsed > 500*time.Millisecond {
			t.Fatalf("unexpected timeout duration: %v", elapsed)
		}
	})

	t.Run("context_cancel_propagates", func(t *testing.T) {
		m.setReadyState("loading")
		m.resetCounts()

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-m.evalStartedCh
			time.Sleep(20 * time.Millisecond)
			cancel()
		}()

		_, err := m.ctrl.WaitForLoadState(ctx, m.tab, "load")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("WaitForLoadState(load) error = %v, want context.Canceled", err)
		}

		ctx2, cancel2 := context.WithCancel(context.Background())
		go func() {
			<-m.evalStartedCh
			time.Sleep(20 * time.Millisecond)
			cancel2()
		}()

		err = m.ctrl.waitForDocumentReady(ctx2, m.ps, 2*time.Second)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("waitForDocumentReady error = %v, want context.Canceled", err)
		}
	})
}

func BenchmarkDocumentLoadWait(b *testing.B) {
	m := newMockLoadWaitCDP(b, 5000)
	defer m.close()

	b.Run("waitForDocumentReady", func(b *testing.B) {
		var totalWake time.Duration
		m.resetCounts()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			m.setReadyState("loading")
			emittedCh := make(chan time.Time, 1)
			go func() {
				<-m.evalStartedCh
				time.Sleep(15 * time.Millisecond)
				emittedCh <- time.Now()
				m.emitEvent("S_T1", "Page.domContentEventFired", map[string]any{"timestamp": float64(i)})
			}()
			if err := m.ctrl.waitForDocumentReady(context.Background(), m.ps, 2*time.Second); err != nil {
				b.Fatalf("waitForDocumentReady: %v", err)
			}
			emittedAt := <-emittedCh
			totalWake += time.Since(emittedAt)
		}
		b.StopTimer()
		evals, isolated, _, _ := m.counts()
		b.ReportMetric(float64(totalWake.Microseconds())/float64(b.N)/1000.0, "wake_ms/op")
		b.ReportMetric(float64(evals)/float64(b.N), "eval_rpcs/op")
		b.ReportMetric(float64(isolated)/float64(b.N), "isolated_world_rpcs/op")
	})

	b.Run("WaitForLoadState_load", func(b *testing.B) {
		var totalWake time.Duration
		m.resetCounts()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			m.setReadyState("loading")
			emittedCh := make(chan time.Time, 1)
			go func() {
				<-m.evalStartedCh
				time.Sleep(15 * time.Millisecond)
				emittedCh <- time.Now()
				m.emitEvent("S_T1", "Page.loadEventFired", map[string]any{"timestamp": float64(i)})
			}()
			if _, err := m.ctrl.WaitForLoadState(context.Background(), m.tab, "load"); err != nil {
				b.Fatalf("WaitForLoadState: %v", err)
			}
			emittedAt := <-emittedCh
			totalWake += time.Since(emittedAt)
		}
		b.StopTimer()
		evals, isolated, _, _ := m.counts()
		b.ReportMetric(float64(totalWake.Microseconds())/float64(b.N)/1000.0, "wake_ms/op")
		b.ReportMetric(float64(evals)/float64(b.N), "eval_rpcs/op")
		b.ReportMetric(float64(isolated)/float64(b.N), "isolated_world_rpcs/op")
	})
}
