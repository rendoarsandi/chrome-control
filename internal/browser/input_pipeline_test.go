package browser_test

import (
	"context"
	"encoding/json"
	"math"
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

type recordedInputEvent struct {
	ID     int64
	Method string
	Params map[string]any
}

type inputPipelineMockCDP struct {
	server *httptest.Server
	rtt    time.Duration

	inFlight    atomic.Int64
	maxInFlight atomic.Int64

	mu                   sync.Mutex
	conn                 *websocket.Conn
	writeMu              *sync.Mutex
	nextCtxID            int
	inputEvents          []recordedInputEvent
	dialogOnInputIndex   int // 1-based input event index that triggers Page.javascriptDialogOpening and withholds replies
	withholdInputReplies bool
	firstInputArrival    time.Time
	lastInputReply       time.Time
}

func newInputPipelineMockCDP(tb testing.TB, rtt time.Duration) *inputPipelineMockCDP {
	tb.Helper()
	m := &inputPipelineMockCDP{
		rtt:       rtt,
		nextCtxID: 100,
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

			isInput := req.Method == "Input.dispatchMouseEvent" || req.Method == "Input.dispatchKeyEvent"
			var inputIdx int
			if isInput {
				m.mu.Lock()
				if m.firstInputArrival.IsZero() {
					m.firstInputArrival = time.Now()
				}
				m.inputEvents = append(m.inputEvents, recordedInputEvent{
					ID:     req.ID,
					Method: req.Method,
					Params: req.Params,
				})
				inputIdx = len(m.inputEvents)
				dialogTrigger := m.dialogOnInputIndex > 0 && inputIdx == m.dialogOnInputIndex
				withhold := m.withholdInputReplies
				m.mu.Unlock()

				if dialogTrigger {
					writeMu.Lock()
					_ = conn.WriteJSON(map[string]any{
						"sessionId": req.SessionID,
						"method":    "Page.javascriptDialogOpening",
						"params": map[string]any{
							"url":     "https://example.test/page",
							"message": "Confirm action?",
							"type":    "alert",
						},
					})
					writeMu.Unlock()
				}
				if withhold {
					continue
				}
			}

			go func() {
				if isInput {
					cur := m.inFlight.Add(1)
					for {
						prev := m.maxInFlight.Load()
						if cur <= prev || m.maxInFlight.CompareAndSwap(prev, cur) {
							break
						}
					}
					defer m.inFlight.Add(-1)
				}

				if m.rtt > 0 {
					time.Sleep(m.rtt)
				}

				resp := m.handle(req.ID, req.SessionID, req.Method, req.Params)

				writeMu.Lock()
				_ = conn.WriteJSON(resp)
				writeMu.Unlock()

				if isInput {
					m.mu.Lock()
					m.lastInputReply = time.Now()
					m.mu.Unlock()
				}
			}()
		}
	})

	m.server = httptest.NewServer(mux)
	tb.Cleanup(m.server.Close)
	return m
}

func (m *inputPipelineMockCDP) resetInputMetrics() {
	m.maxInFlight.Store(0)
	m.mu.Lock()
	m.inputEvents = nil
	m.firstInputArrival = time.Time{}
	m.lastInputReply = time.Time{}
	m.dialogOnInputIndex = 0
	m.withholdInputReplies = false
	m.mu.Unlock()
}

func (m *inputPipelineMockCDP) events() []recordedInputEvent {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]recordedInputEvent, len(m.inputEvents))
	copy(out, m.inputEvents)
	return out
}

func (m *inputPipelineMockCDP) inputSpan() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.firstInputArrival.IsZero() || m.lastInputReply.IsZero() {
		return 0
	}
	return m.lastInputReply.Sub(m.firstInputArrival)
}

func (m *inputPipelineMockCDP) handle(id int64, sessionID, method string, params map[string]any) map[string]any {
	resp := map[string]any{"id": id}
	if sessionID != "" {
		resp["sessionId"] = sessionID
	}

	switch method {
	case "Target.setDiscoverTargets":
		resp["error"] = map[string]any{"code": -32601, "message": "'Target.setDiscoverTargets' wasn't found"}
	case "Target.getTargets":
		resp["result"] = map[string]any{
			"targetInfos": []map[string]any{
				{"targetId": "T1", "type": "page", "title": "Main", "url": "https://example.test/page"},
			},
		}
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
	case "Runtime.evaluate":
		expr, _ := params["expression"].(string)
		switch {
		case strings.Contains(expr, "document.readyState"):
			resp["result"] = map[string]any{"result": map[string]any{"type": "string", "value": "complete"}}
		case strings.Contains(expr, "tracker.nodes = null"):
			resp["result"] = map[string]any{"result": map[string]any{"type": "undefined"}}
		case strings.Contains(expr, "n && n.isConnected ? n : null"):
			// ResolveNodeJS returns remote object reference.
			resp["result"] = map[string]any{"result": map[string]any{"type": "object", "objectId": "OBJ_0"}}
		case strings.Contains(expr, "chrome-control.observation"):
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
		default:
			resp["result"] = map[string]any{"result": map[string]any{"type": "number", "value": 1}}
		}
	case "Runtime.callFunctionOn":
		fn, _ := params["functionDeclaration"].(string)
		if strings.Contains(fn, "checkStabilityMs") || strings.Contains(fn, "covered_by") || strings.Contains(fn, "getBoundingClientRect") {
			resp["result"] = map[string]any{
				"result": map[string]any{
					"type": "object",
					"value": map[string]any{
						"ok":     true,
						"x":      100.0,
						"y":      200.0,
						"left":   90.0,
						"top":    190.0,
						"width":  20.0,
						"height": 20.0,
					},
				},
			}
		} else {
			resp["result"] = map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{"ok": true}}}
		}
	default:
		resp["result"] = map[string]any{}
	}
	return resp
}

func refreshRef(tb testing.TB, ctrl *browser.BrowserController, tabID string) string {
	tb.Helper()
	snap, err := ctrl.Snapshot(context.Background(), browser.SnapshotOptions{TabID: tabID, Format: "json"})
	if err != nil {
		tb.Fatalf("ctrl.Snapshot: %v", err)
	}
	elements, _ := snap["elements"].([]map[string]any)
	if len(elements) == 0 {
		tb.Fatalf("expected at least 1 element in snapshot, got %#v", snap)
	}
	ref, _ := elements[0]["ref"].(string)
	if ref == "" {
		tb.Fatalf("empty ref in snapshot element: %#v", elements[0])
	}
	return ref
}

func setupInputPipelineController(tb testing.TB, mock *inputPipelineMockCDP) (*browser.BrowserController, string, string) {
	tb.Helper()
	cfg := config.Config{
		Endpoint:       mock.server.URL,
		ActionTimeout:  5000,
		RequestTimeout: 10000,
		SnapshotFormat: "json",
	}
	ctrl := browser.NewController(cfg, browser.Options{})
	tb.Cleanup(ctrl.Disconnect)

	ctx := context.Background()
	_, tabID, err := ctrl.Page(ctx, "", false)
	if err != nil {
		tb.Fatalf("ctrl.Page: %v", err)
	}
	ref := refreshRef(tb, ctrl, tabID)
	return ctrl, tabID, ref
}

func boolPtr(v bool) *bool        { return &v }
func floatPtr(v float64) *float64 { return &v }

func TestInputPipelineFIFOPayloads(t *testing.T) {
	mock := newInputPipelineMockCDP(t, 0)
	ctrl, tabID, ref := setupInputPipelineController(t, mock)
	ctx := context.Background()

	t.Run("click_double_with_modifiers", func(t *testing.T) {
		mock.resetInputMetrics()
		_, err := ctrl.Action(ctx, "click", browser.ActionArgs{
			TabID:      tabID,
			Ref:        ref,
			Button:     "right",
			ClickCount: 2,
			Modifiers:  []string{"Control", "Shift"},
			Snapshot:   boolPtr(false),
		})
		if err != nil {
			t.Fatalf("click action failed: %v", err)
		}
		evts := mock.events()
		if len(evts) != 5 {
			t.Fatalf("got %d input events, want 5", len(evts))
		}
		wantTypes := []string{"mouseMoved", "mousePressed", "mouseReleased", "mousePressed", "mouseReleased"}
		wantCounts := []int{0, 1, 1, 2, 2}
		for i, ev := range evts {
			if ev.Method != "Input.dispatchMouseEvent" {
				t.Fatalf("ev[%d] method = %q, want Input.dispatchMouseEvent", i, ev.Method)
			}
			if ev.Params["type"] != wantTypes[i] {
				t.Fatalf("ev[%d] type = %v, want %s", i, ev.Params["type"], wantTypes[i])
			}
			if ev.Params["x"].(float64) != 100 || ev.Params["y"].(float64) != 200 {
				t.Fatalf("ev[%d] coords = (%v,%v), want (100,200)", i, ev.Params["x"], ev.Params["y"])
			}
			if int(ev.Params["modifiers"].(float64)) != (2 | 8) {
				t.Fatalf("ev[%d] modifiers = %v, want %d", i, ev.Params["modifiers"], 2|8)
			}
			if i > 0 {
				if ev.Params["button"] != "right" {
					t.Fatalf("ev[%d] button = %v, want right", i, ev.Params["button"])
				}
				if int(ev.Params["clickCount"].(float64)) != wantCounts[i] {
					t.Fatalf("ev[%d] clickCount = %v, want %d", i, ev.Params["clickCount"], wantCounts[i])
				}
			}
		}
	})

	t.Run("press_key_chord", func(t *testing.T) {
		mock.resetInputMetrics()
		_, err := ctrl.Action(ctx, "press", browser.ActionArgs{
			TabID:    tabID,
			Key:      "Control+Shift+a",
			Snapshot: boolPtr(false),
		})
		if err != nil {
			t.Fatalf("press action failed: %v", err)
		}
		evts := mock.events()
		if len(evts) != 6 {
			t.Fatalf("got %d key events, want 6", len(evts))
		}
		wantSeq := []struct {
			typ  string
			key  string
			code string
			vk   int
		}{
			{"rawKeyDown", "Control", "ControlLeft", 17},
			{"rawKeyDown", "Shift", "ShiftLeft", 16},
			{"rawKeyDown", "a", "KeyA", 65},
			{"keyUp", "a", "KeyA", 65},
			{"keyUp", "Shift", "ShiftLeft", 16},
			{"keyUp", "Control", "ControlLeft", 17},
		}
		for i, want := range wantSeq {
			ev := evts[i]
			if ev.Method != "Input.dispatchKeyEvent" {
				t.Fatalf("ev[%d] method = %q, want Input.dispatchKeyEvent", i, ev.Method)
			}
			if ev.Params["type"] != want.typ || ev.Params["key"] != want.key || ev.Params["code"] != want.code || int(ev.Params["windowsVirtualKeyCode"].(float64)) != want.vk {
				t.Fatalf("ev[%d] = %+v, want %+v", i, ev.Params, want)
			}
		}
	})

	t.Run("drag_steps_and_rounding", func(t *testing.T) {
		dragRef := refreshRef(t, ctrl, tabID)

		mock.resetInputMetrics()
		steps := 3
		_, err := ctrl.Action(ctx, "drag", browser.ActionArgs{
			TabID:     tabID,
			SourceRef: dragRef,
			DX:        floatPtr(10),
			DY:        floatPtr(20),
			Steps:     steps,
			Snapshot:  boolPtr(false),
		})
		if err != nil {
			t.Fatalf("drag action failed: %v", err)
		}
		evts := mock.events()
		if len(evts) != 3+steps {
			t.Fatalf("got %d drag events, want %d", len(evts), 3+steps)
		}
		if evts[0].Params["type"] != "mouseMoved" || evts[0].Params["x"].(float64) != 100 || evts[0].Params["y"].(float64) != 200 {
			t.Fatalf("ev[0] = %+v, want mouseMoved at (100,200)", evts[0].Params)
		}
		if evts[1].Params["type"] != "mousePressed" || evts[1].Params["button"] != "left" {
			t.Fatalf("ev[1] = %+v, want mousePressed left", evts[1].Params)
		}
		for i := 1; i <= steps; i++ {
			tFrac := float64(i) / float64(steps)
			wantX := math.Round((100+10*tFrac)*100) / 100
			wantY := math.Round((200+20*tFrac)*100) / 100
			ev := evts[1+i]
			if ev.Params["type"] != "mouseMoved" || ev.Params["x"].(float64) != wantX || ev.Params["y"].(float64) != wantY || int(ev.Params["buttons"].(float64)) != 1 {
				t.Fatalf("step %d ev = %+v, want mouseMoved (%v,%v) buttons=1", i, ev.Params, wantX, wantY)
			}
		}
		last := evts[len(evts)-1]
		if last.Params["type"] != "mouseReleased" || last.Params["x"].(float64) != 110 || last.Params["y"].(float64) != 220 {
			t.Fatalf("last ev = %+v, want mouseReleased at (110,220)", last.Params)
		}
	})
}

func TestInputPipelineUntilDialogCancellation(t *testing.T) {
	mock := newInputPipelineMockCDP(t, 0)
	ctrl, tabID, _ := setupInputPipelineController(t, mock)

	mock.resetInputMetrics()
	mock.mu.Lock()
	mock.dialogOnInputIndex = 2 // Trigger JS dialog on mousePressed
	mock.withholdInputReplies = true
	mock.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	start := time.Now()
	_, err := ctrl.Action(ctx, "tap", browser.ActionArgs{
		TabID:    tabID,
		X:        120,
		Y:        240,
		Snapshot: boolPtr(false),
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("tap action with dialog failed: %v", err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("tap with JS dialog took %v, expected immediate return via untilDialog", elapsed)
	}
}

func TestInputPipelineOneRTTLatency(t *testing.T) {
	rtt := 25 * time.Millisecond
	mock := newInputPipelineMockCDP(t, rtt)
	ctrl, tabID, _ := setupInputPipelineController(t, mock)
	ctx := context.Background()

	t.Run("tap_3_events_1_rtt", func(t *testing.T) {
		mock.resetInputMetrics()
		_, err := ctrl.Action(ctx, "tap", browser.ActionArgs{
			TabID:    tabID,
			X:        50,
			Y:        60,
			Snapshot: boolPtr(false),
		})
		if err != nil {
			t.Fatalf("tap failed: %v", err)
		}
		if got := mock.maxInFlight.Load(); got < 3 {
			t.Fatalf("tap maxInFlight = %d, want >= 3 (pipelined)", got)
		}
		span := mock.inputSpan()
		// Sequential would take >= 3*rtt (75ms); pipelined should complete in ~1*rtt (~25ms).
		if span >= 2*rtt+10*time.Millisecond {
			t.Fatalf("tap input span = %v, want < %v (1 RTT pipelined)", span, 2*rtt+10*time.Millisecond)
		}
	})

	t.Run("key_chord_6_events_1_rtt", func(t *testing.T) {
		mock.resetInputMetrics()
		_, err := ctrl.Action(ctx, "press", browser.ActionArgs{
			TabID:    tabID,
			Key:      "Control+Shift+a",
			Snapshot: boolPtr(false),
		})
		if err != nil {
			t.Fatalf("press failed: %v", err)
		}
		if got := mock.maxInFlight.Load(); got < 6 {
			t.Fatalf("press maxInFlight = %d, want >= 6 (pipelined)", got)
		}
		span := mock.inputSpan()
		// Sequential would take >= 6*rtt (150ms); pipelined should complete in ~1*rtt (~25ms).
		if span >= 3*rtt {
			t.Fatalf("press input span = %v, want < %v (1 RTT pipelined)", span, 3*rtt)
		}
	})

	t.Run("drag_13_events_1_rtt", func(t *testing.T) {
		dragRef := refreshRef(t, ctrl, tabID)

		mock.resetInputMetrics()
		_, err := ctrl.Action(ctx, "drag", browser.ActionArgs{
			TabID:     tabID,
			SourceRef: dragRef,
			DX:        floatPtr(100),
			DY:        floatPtr(50),
			Steps:     10,
			Snapshot:  boolPtr(false),
		})
		if err != nil {
			t.Fatalf("drag failed: %v", err)
		}
		if got := mock.maxInFlight.Load(); got < 13 {
			t.Fatalf("drag maxInFlight = %d, want >= 13 (pipelined)", got)
		}
		span := mock.inputSpan()
		// Sequential would take >= 13*rtt (325ms); pipelined should complete in ~1*rtt (~25ms).
		if span >= 3*rtt {
			t.Fatalf("drag input span = %v, want < %v (1 RTT pipelined)", span, 3*rtt)
		}
	})
}

func BenchmarkInputPipelineRTT25ms(b *testing.B) {
	rtt := 25 * time.Millisecond
	mock := newInputPipelineMockCDP(b, rtt)
	ctrl, tabID, _ := setupInputPipelineController(b, mock)
	ctx := context.Background()

	b.Run("tap_3_events", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := ctrl.Action(ctx, "tap", browser.ActionArgs{
				TabID:    tabID,
				X:        50,
				Y:        60,
				Snapshot: boolPtr(false),
			}); err != nil {
				b.Fatalf("tap failed: %v", err)
			}
		}
	})

	b.Run("press_chord_6_events", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := ctrl.Action(ctx, "press", browser.ActionArgs{
				TabID:    tabID,
				Key:      "Control+Shift+a",
				Snapshot: boolPtr(false),
			}); err != nil {
				b.Fatalf("press failed: %v", err)
			}
		}
	})
}
