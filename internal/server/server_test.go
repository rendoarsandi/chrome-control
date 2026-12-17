package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

type mockCDP struct {
	server *httptest.Server

	mu                       sync.Mutex
	targets                  []map[string]any
	attachedTargets          []string
	cookies                  []map[string]any
	methodsCalled            []string
	evalCalls                []map[string]any
	uploadedPayloads         []any
	mouseEvents              []map[string]any
	keyEvents                []map[string]any
	insertedText             []string
	annotatedMount           int
	annotatedRemove          int
	coveredTarget            bool
	challengeMode            bool
	spawnPopupOnClk          bool
	multiFrame               bool
	waitUnmatched            bool
	waitMatchContextID       int
	dropGetTargets           int
	dropActivateTarget       int
	rejectSetDiscoverTargets bool
	discoverTargets          bool
	rtt                      time.Duration
	navHistoryIdx            int
	redirectToAboutBlank     bool
	failScreenshot           bool
	eventTimeline            []string
	downloadDir              string
	wsConn                   *websocket.Conn
}

func newMockCDP(t *testing.T) *mockCDP {
	t.Helper()
	m := &mockCDP{
		targets: []map[string]any{
			{"targetId": "T1", "type": "page", "title": "Home", "url": "https://example.com/"},
			{"targetId": "T2", "type": "page", "title": "Other", "url": "https://example.com/other"},
		},
		cookies: []map[string]any{
			{"name": "session", "value": "abc", "domain": "example.com", "path": "/", "httpOnly": true, "secure": true, "session": true},
		},
		navHistoryIdx: 1,
	}

	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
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
		m.mu.Lock()
		m.wsConn = conn
		m.mu.Unlock()

		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var req struct {
				ID        int64          `json:"id"`
				SessionID string         `json:"sessionId"`
				Method    string         `json:"method"`
				Params    map[string]any `json:"params"`
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				return
			}
			m.mu.Lock()
			failShot := m.failScreenshot
			rejectDiscover := m.rejectSetDiscoverTargets
			rtt := m.rtt
			m.mu.Unlock()
			if rtt > 0 {
				time.Sleep(rtt)
			}
			if req.Method == "Target.setDiscoverTargets" && rejectDiscover {
				m.mu.Lock()
				m.methodsCalled = append(m.methodsCalled, req.Method)
				m.mu.Unlock()
				resp := map[string]any{"id": req.ID, "error": map[string]any{"code": -32601, "message": "'Target.setDiscoverTargets' wasn't found"}}
				b, _ := json.Marshal(resp)
				m.mu.Lock()
				_ = conn.WriteMessage(websocket.TextMessage, b)
				m.mu.Unlock()
				continue
			}
			if req.Method == "Page.captureScreenshot" && failShot {
				m.mu.Lock()
				m.methodsCalled = append(m.methodsCalled, req.Method)
				m.eventTimeline = append(m.eventTimeline, "capture_screenshot")
				m.mu.Unlock()
				resp := map[string]any{"id": req.ID, "error": map[string]any{"code": -32000, "message": "Screenshot capture failed"}}
				b, _ := json.Marshal(resp)
				m.mu.Lock()
				_ = conn.WriteMessage(websocket.TextMessage, b)
				m.mu.Unlock()
				continue
			}
			res, sendResp := m.handleCDP(conn, req.SessionID, req.Method, req.Params)
			if !sendResp {
				continue
			}
			resp := map[string]any{"id": req.ID, "result": res}
			b, _ := json.Marshal(resp)
			m.mu.Lock()
			_ = conn.WriteMessage(websocket.TextMessage, b)
			m.mu.Unlock()
		}
	})
	m.server = httptest.NewServer(mux)
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockCDP) sendEvent(sessionID, method string, params any) {
	m.mu.Lock()
	conn := m.wsConn
	m.mu.Unlock()
	if conn == nil {
		return
	}
	ev := map[string]any{"method": method, "params": params}
	if sessionID != "" {
		ev["sessionId"] = sessionID
	}
	b, _ := json.Marshal(ev)
	m.mu.Lock()
	_ = conn.WriteMessage(websocket.TextMessage, b)
	m.mu.Unlock()
}

func (m *mockCDP) handleCDP(conn *websocket.Conn, sessionID, method string, params map[string]any) (map[string]any, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.methodsCalled = append(m.methodsCalled, method)

	emitSync := func(sid, evMethod string, evParams any) {
		ev := map[string]any{"method": evMethod, "params": evParams}
		if sid != "" {
			ev["sessionId"] = sid
		}
		b, _ := json.Marshal(ev)
		_ = conn.WriteMessage(websocket.TextMessage, b)
	}

	switch method {
	case "Browser.setDownloadBehavior":
		m.downloadDir, _ = params["downloadPath"].(string)
		return map[string]any{}, true

	case "Target.setDiscoverTargets":
		m.discoverTargets = true
		for _, info := range m.targets {
			emitSync("", "Target.targetCreated", map[string]any{"targetInfo": info})
		}
		return map[string]any{}, true

	case "Target.getTargets":
		if m.dropGetTargets > 0 {
			m.dropGetTargets--
			return nil, false
		}
		return map[string]any{"targetInfos": m.targets}, true

	case "Target.activateTarget":
		if m.dropActivateTarget > 0 {
			m.dropActivateTarget--
			return nil, false
		}
		return map[string]any{}, true

	case "Runtime.enable":
		if m.multiFrame && sessionID != "" {
			emitSync(sessionID, "Runtime.executionContextCreated", map[string]any{
				"context": map[string]any{
					"id":      1,
					"auxData": map[string]any{"isDefault": true, "frameId": "F_MAIN"},
				},
			})
			emitSync(sessionID, "Runtime.executionContextCreated", map[string]any{
				"context": map[string]any{
					"id":      2,
					"auxData": map[string]any{"isDefault": true, "frameId": "F_CHILD"},
				},
			})
		}
		return map[string]any{}, true

	case "Page.bringToFront", "Page.enable", "DOM.enable", "Network.enable", "Accessibility.enable", "Fetch.enable", "Fetch.disable", "Runtime.releaseObject", "Runtime.releaseObjectGroup", "Page.setInterceptFileChooserDialog":
		return map[string]any{}, true

	case "Target.attachToTarget":
		tid, _ := params["targetId"].(string)
		m.attachedTargets = append(m.attachedTargets, tid)
		return map[string]any{"sessionId": "S_" + tid}, true

	case "Target.createTarget":
		u, _ := params["url"].(string)
		if u == "" {
			u = "about:blank"
		}
		tid := fmt.Sprintf("T_NEW_%d", len(m.targets)+1)
		info := map[string]any{"targetId": tid, "type": "page", "title": "New Tab", "url": u}
		m.targets = append(m.targets, info)
		if m.discoverTargets {
			emitSync("", "Target.targetCreated", map[string]any{"targetInfo": info})
		}
		return map[string]any{"targetId": tid}, true

	case "Page.getFrameTree":
		ft := map[string]any{
			"frame": map[string]any{
				"id":   "F_MAIN",
				"url":  "https://example.com/",
				"name": "",
			},
		}
		if m.multiFrame {
			ft["childFrames"] = []map[string]any{
				{
					"frame": map[string]any{
						"id":       "F_CHILD",
						"parentId": "F_MAIN",
						"url":      "https://example.com/upload-frame",
						"name":     "uploader",
					},
				},
			}
		}
		return map[string]any{"frameTree": ft}, true

	case "DOM.getFrameOwner":
		return map[string]any{"backendNodeId": 101}, true

	case "DOM.resolveNode":
		return map[string]any{"object": map[string]any{"objectId": "OBJ_FRAME_HOST"}}, true

	case "Page.createIsolatedWorld":
		fid, _ := params["frameId"].(string)
		cid := 1
		switch fid {
		case "F_MAIN":
			cid = 1
		case "F_CHILD":
			cid = 2
		case "F_CHILD_2":
			cid = 3
		default:
			cid = 10
		}
		return map[string]any{"executionContextId": cid}, true

	case "Page.navigate":
		targetURL, _ := params["url"].(string)
		finalURL := targetURL
		if m.redirectToAboutBlank {
			finalURL = "about:blank"
		}
		if sessionID != "" {
			emitSync(sessionID, "Page.frameNavigated", map[string]any{
				"frame": map[string]any{
					"id":   "F_MAIN",
					"url":  finalURL,
					"name": "",
				},
			})
		}
		return map[string]any{"frameId": "F_MAIN"}, true

	case "Page.getNavigationHistory":
		return map[string]any{
			"currentIndex": m.navHistoryIdx,
			"entries": []map[string]any{
				{"id": 10, "url": "https://example.com/prev"},
				{"id": 11, "url": "https://example.com/"},
				{"id": 12, "url": "https://example.com/next"},
			},
		}, true

	case "Page.navigateToHistoryEntry":
		return map[string]any{}, true

	case "Page.reload":
		return map[string]any{}, true

	case "Accessibility.getFullAXTree":
		return map[string]any{
			"nodes": []map[string]any{
				{"nodeId": "1", "role": map[string]any{"value": "RootWebArea"}, "name": map[string]any{"value": "Home"}, "childIds": []string{"2"}},
				{"nodeId": "2", "role": map[string]any{"value": "button"}, "name": map[string]any{"value": "Continue"}},
			},
		}, true

	case "Runtime.evaluate":
		expr, _ := params["expression"].(string)
		m.evalCalls = append(m.evalCalls, map[string]any{
			"contextId":  params["contextId"],
			"expression": expr,
		})
		if strings.Contains(expr, "document.readyState") {
			return map[string]any{"result": map[string]any{"type": "string", "value": "complete"}}, true
		}
		if expr == "document.title" {
			return map[string]any{"result": map[string]any{"type": "string", "value": "Home"}}, true
		}
		if strings.Contains(expr, "data-chrome-control-som") {
			if strings.Contains(expr, "badge.textContent") {
				m.annotatedMount++
				m.eventTimeline = append(m.eventTimeline, "mount_annotations")
				return map[string]any{"result": map[string]any{"type": "number", "value": 2}}, true
			}
			m.annotatedRemove++
			return map[string]any{"result": map[string]any{"type": "undefined"}}, true
		}
		if strings.Contains(expr, "chrome-control.observation") {
			m.eventTimeline = append(m.eventTimeline, "snapshot")
		}
		if strings.Contains(expr, "INVALID_SELECTOR:") {
			if strings.Contains(expr, `"input[bad"`) {
				return map[string]any{
					"exceptionDetails": map[string]any{
						"text":      "Uncaught",
						"exception": map[string]any{"description": "Error: INVALID_SELECTOR: Invalid syntax"},
					},
				}, true
			}
			if strings.Contains(expr, `"#missing"`) {
				return map[string]any{"result": map[string]any{"type": "object", "subtype": "null", "value": nil}}, true
			}
			if strings.Contains(expr, `file`) {
				return map[string]any{"result": map[string]any{"type": "object", "objectId": "OBJ_FILE_INPUT"}}, true
			}
			return map[string]any{"result": map[string]any{"type": "object", "objectId": "OBJ_SEL_NODE"}}, true
		}
		if strings.Contains(expr, "text_absent") {
			if m.waitMatchContextID > 0 {
				cid, _ := params["contextId"].(float64)
				return map[string]any{"result": map[string]any{"type": "boolean", "value": int(cid) == m.waitMatchContextID}}, true
			}
			return map[string]any{"result": map[string]any{"type": "boolean", "value": !m.waitUnmatched}}, true
		}
		if strings.Contains(expr, "chrome-control.observation") {
			if strings.Contains(expr, "tracker.nodes = null") {
				return map[string]any{"result": map[string]any{"type": "undefined"}}, true
			}
			if strings.Contains(expr, "n && n.isConnected ? n : null") {
				return map[string]any{"result": map[string]any{"type": "object", "objectId": "OBJ_NODE"}}, true
			}
			if strings.Contains(expr, "tracker.stamp(tracker.nodes)") {
				return map[string]any{"result": map[string]any{"type": "string", "value": "stamp_1"}}, true
			}
			els := []map[string]any{
				{"index": 0, "tag": "input", "role": "textbox", "name": "Email", "disabled": false, "in_viewport": true, "focused": true, "value": ""},
				{"index": 1, "tag": "button", "role": "button", "name": "Continue", "disabled": false, "in_viewport": true},
			}
			if m.multiFrame {
				els = []map[string]any{
					{"index": 0, "tag": "input", "role": "file_input", "name": "Choose file", "type": "file", "accept": ".pdf", "multiple": true, "disabled": false, "in_viewport": true},
					{"index": 1, "tag": "button", "role": "button", "name": "Upload", "disabled": false, "in_viewport": true},
				}
			}
			data := map[string]any{
				"stamp":              "stamp_1",
				"title":              "Home",
				"text":               "Welcome Home",
				"text_truncated":     false,
				"elements_truncated": false,
				"elements":           els,
			}
			if m.challengeMode {
				data["challenge"] = map[string]any{"kind": "turnstile", "reason": "Detected a Cloudflare verification challenge."}
			}
			return map[string]any{"result": map[string]any{"type": "object", "value": data}}, true
		}
		if strings.Contains(expr, "window.uploadDone") {
			return map[string]any{"result": map[string]any{"type": "string", "value": "parsed-ok"}}, true
		}
		return map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{"title": "Home", "viewport": map[string]any{"width": 400, "height": 800}}}}, true

	case "Runtime.callFunctionOn":
		fn, _ := params["functionDeclaration"].(string)
		if strings.Contains(fn, "return this.data;") {
			els := []map[string]any{
				{"index": 0, "tag": "input", "role": "textbox", "name": "Email", "disabled": false, "in_viewport": true, "focused": true, "value": ""},
				{"index": 1, "tag": "button", "role": "button", "name": "Continue", "disabled": false, "in_viewport": true},
			}
			if m.multiFrame {
				els = []map[string]any{
					{"index": 0, "tag": "input", "role": "file_input", "name": "Choose file", "type": "file", "accept": ".pdf", "multiple": true, "disabled": false, "in_viewport": true},
					{"index": 1, "tag": "button", "role": "button", "name": "Upload", "disabled": false, "in_viewport": true},
				}
			}
			data := map[string]any{
				"stamp":              "stamp_1",
				"title":              "Home",
				"text":               "Welcome Home",
				"text_truncated":     false,
				"elements_truncated": false,
				"elements":           els,
			}
			if m.challengeMode {
				data["challenge"] = map[string]any{"kind": "turnstile", "reason": "Detected a Cloudflare verification challenge."}
			}
			return map[string]any{"result": map[string]any{"type": "object", "value": data}}, true
		}
		if strings.Contains(fn, "return this.nodes;") {
			return map[string]any{"result": map[string]any{"type": "object", "objectId": "OBJ_NODES"}}, true
		}
		if strings.Contains(fn, "this[i]") {
			return map[string]any{"result": map[string]any{"type": "object", "objectId": "OBJ_NODE"}}, true
		}
		if strings.Contains(fn, "checkStabilityMs") {
			if m.coveredTarget {
				return map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{
					"ok":         false,
					"reason":     "covered",
					"covered_by": map[string]any{"tag": "div", "role": "dialog", "text": "Cookie Banner"},
				}}}, true
			}
			return map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{
				"ok": true, "x": 100.0, "y": 200.0, "left": 80.0, "top": 180.0, "width": 40.0, "height": 40.0,
			}}}, true
		}
		if strings.Contains(fn, "this.tagName === 'INPUT' && this.type === 'file'") && strings.Contains(fn, "multiple:") {
			return map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{"file": true, "multiple": true, "attached": true}}}, true
		}
		if strings.Contains(fn, "new DataTransfer()") {
			if args, ok := params["arguments"].([]any); ok && len(args) > 0 {
				m.uploadedPayloads = append(m.uploadedPayloads, args[0])
			}
			return map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{"ok": true, "count": 1}}}, true
		}
		if strings.Contains(fn, "HTMLInputElement.prototype") {
			return map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{"ok": true}}}, true
		}
		if strings.Contains(fn, "data-chrome-control-som") {
			m.annotatedMount++
			return map[string]any{"result": map[string]any{"type": "number", "value": 2}}, true
		}
		if strings.Contains(fn, "chrome-control.observation") {
			return map[string]any{"result": map[string]any{"type": "string", "value": "stamp_1"}}, true
		}
		if strings.Contains(fn, "clientLeft") {
			return map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{"ok": true, "ox": 10.0, "oy": 20.0}}}, true
		}
		return map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{"ok": true}}}, true

	case "Input.dispatchMouseEvent":
		m.mouseEvents = append(m.mouseEvents, params)
		if params["type"] == "mouseReleased" && m.spawnPopupOnClk {
			m.spawnPopupOnClk = false
			popup := map[string]any{"targetId": "T_POPUP", "type": "page", "title": "Popup", "url": "https://example.com/popup"}
			m.targets = append(m.targets, popup)
			if m.discoverTargets {
				emitSync("", "Target.targetCreated", map[string]any{"targetInfo": popup})
			}
		}
		return map[string]any{}, true

	case "Input.dispatchKeyEvent":
		m.keyEvents = append(m.keyEvents, params)
		return map[string]any{}, true

	case "Input.insertText":
		if txt, ok := params["text"].(string); ok {
			m.insertedText = append(m.insertedText, txt)
		}
		return map[string]any{}, true

	case "Page.getLayoutMetrics":
		return map[string]any{
			"cssContentSize":    map[string]any{"x": 0, "y": 0, "width": 400, "height": 1200},
			"contentSize":       map[string]any{"width": 400, "height": 1200},
			"cssVisualViewport": map[string]any{"pageX": 0, "pageY": 0, "clientWidth": 400, "clientHeight": 800},
		}, true

	case "Page.captureScreenshot":
		m.eventTimeline = append(m.eventTimeline, "capture_screenshot")
		return map[string]any{"data": base64.StdEncoding.EncodeToString([]byte("FAKEJPEG"))}, true

	case "Page.printToPDF":
		return map[string]any{"data": base64.StdEncoding.EncodeToString([]byte("%PDF-1.4"))}, true

	case "Network.getCookies":
		return map[string]any{"cookies": m.cookies}, true

	case "Network.setCookie":
		m.cookies = append(m.cookies, map[string]any{
			"name":     params["name"],
			"value":    params["value"],
			"domain":   "example.com",
			"path":     "/",
			"httpOnly": params["httpOnly"],
			"secure":   params["secure"],
			"session":  true,
		})
		return map[string]any{"success": true}, true

	case "Network.deleteCookies":
		name, _ := params["name"].(string)
		var kept []map[string]any
		for _, c := range m.cookies {
			if c["name"] != name {
				kept = append(kept, c)
			}
		}
		m.cookies = kept
		return map[string]any{}, true

	case "Network.clearBrowserCookies":
		m.cookies = nil
		return map[string]any{}, true
	}
	return map[string]any{}, true
}

func TestToolDiscoveryFullAndCompact(t *testing.T) {
	fullCfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	fullApp := NewApp(fullCfg, Options{})
	defer fullApp.Close()
	fullTools := fullApp.MCP.ListTools()
	if len(fullTools) != 43 {
		t.Fatalf("expected 43 tools in full mode, got %d", len(fullTools))
	}

	compactCfg, _ := config.ReadConfig(func(k string) (string, bool) {
		if k == "CHROME_TOOL_MODE" {
			return "compact", true
		}
		return "", false
	})
	compactApp := NewApp(compactCfg, Options{})
	defer compactApp.Close()
	compactTools := compactApp.MCP.ListTools()
	if len(compactTools) != 3 {
		t.Fatalf("expected 3 tools in compact mode, got %d", len(compactTools))
	}
	fullJSON, _ := json.Marshal(fullTools)
	compactJSON, _ := json.Marshal(compactTools)
	if len(compactJSON) >= len(fullJSON)/2 {
		t.Fatalf("expected compact tool definitions (%d) to be < half of full (%d)", len(compactJSON), len(fullJSON))
	}
}

func TestMCPStdioAndEndToEndTools(t *testing.T) {
	mock := newMockCDP(t)
	allowedDir := t.TempDir()
	cfg, err := config.ReadConfig(func(k string) (string, bool) {
		switch k {
		case "CHROME_CDP_URL":
			return mock.server.URL, true
		case "CHROME_AUTO_ADB":
			return "0", true
		case "CHROME_ALLOW_CONSOLE_MESSAGES":
			return "1", true
		case "CHROME_ALLOWED_DIRS":
			return allowedDir, true
		}
		return "", false
	})
	if err != nil {
		t.Fatal(err)
	}
	app := NewApp(cfg, Options{})
	defer app.Close()

	// Verify stdio JSON-RPC initialize + ping + tools/list
	var out bytes.Buffer
	in := strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}` + "\n" +
			`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n" +
			`{"jsonrpc":"2.0","id":2,"method":"ping"}` + "\n",
	)
	if err := app.MCP.ServeStdio(context.Background(), in, &out); err != nil {
		t.Fatalf("ServeStdio failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], `"chrome-control"`) {
		t.Fatalf("unexpected stdio output: %s", out.String())
	}

	ctx := context.Background()
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		res, found := app.MCP.CallTool(ctx, name, args)
		if !found {
			t.Fatalf("tool not found: %s", name)
		}
		return res.StructuredContent
	}

	// 1. Status lists 2 tabs WITHOUT attaching to background targets!
	st := call("browser_status", nil)
	if st["ok"] != true {
		t.Fatalf("browser_status failed: %#v", st)
	}
	if len(mock.attachedTargets) != 0 {
		t.Fatalf("expected zero eager attachments during status, got %v", mock.attachedTargets)
	}

	// 2. Select tab T1 lazily attaches only T1
	tabsRaw, _ := json.Marshal(st["tabs"])
	var tabs []struct {
		TabID string `json:"tab_id"`
	}
	_ = json.Unmarshal(tabsRaw, &tabs)
	if len(tabs) != 2 {
		t.Fatalf("expected 2 tabs, got %d", len(tabs))
	}
	tab1 := tabs[0].TabID

	sel := call("browser_select_tab", map[string]any{"tab_id": tab1})
	if sel["ok"] != true || sel["title"] != "Home" {
		t.Fatalf("select_tab failed: %#v", sel)
	}
	if len(mock.attachedTargets) != 1 || mock.attachedTargets[0] != "T1" {
		t.Fatalf("expected lazy attach of T1 only, got %v", mock.attachedTargets)
	}

	// 3. Compact snapshot + challenge detection + ARIA snapshot
	mock.mu.Lock()
	mock.challengeMode = true
	mock.mu.Unlock()
	comp := call("browser_snapshot", map[string]any{"format": "compact", "mode": "both"})
	if comp["format"] != "compact" || !strings.Contains(comp["elements_text"].(string), `textbox "Email"`) {
		t.Fatalf("unexpected compact snapshot: %#v", comp)
	}
	if comp["human_interaction_required"] == nil || !strings.Contains(comp["aria_tree"].(string), `button "Continue"`) {
		t.Fatalf("expected challenge handoff and aria_tree: %#v", comp)
	}
	mock.mu.Lock()
	mock.challengeMode = false
	mock.mu.Unlock()

	// 4. Click with covered_by error
	fullSnap := call("browser_snapshot", map[string]any{"format": "json"})
	els := fullSnap["elements"].([]map[string]any)
	emailRef := els[0]["ref"].(string)
	btnRef := els[1]["ref"].(string)

	mock.mu.Lock()
	mock.coveredTarget = true
	mock.mu.Unlock()
	cov := call("browser_click", map[string]any{"ref": btnRef})
	if cov["ok"] != false {
		t.Fatalf("expected covered click error, got %#v", cov)
	}
	mock.mu.Lock()
	mock.coveredTarget = false
	mock.spawnPopupOnClk = true
	mock.mu.Unlock()

	// 5. Click with modifiers + popup detection
	fullSnap = call("browser_snapshot", map[string]any{"format": "json"})
	els = fullSnap["elements"].([]map[string]any)
	btnRef = els[1]["ref"].(string)
	clk := call("browser_click", map[string]any{"ref": btnRef, "button": "right", "click_count": 2, "modifiers": []string{"Shift"}})
	if clk["ok"] != true || clk["new_tabs"] == nil || clk["changes"] == nil {
		t.Fatalf("expected successful click with new_tabs and changes: %#v", clk)
	}

	// 6. Fill slowly + press_enter, hover, drag, forward, reload
	fullSnap = call("browser_snapshot", map[string]any{"format": "json"})
	els = fullSnap["elements"].([]map[string]any)
	emailRef = els[0]["ref"].(string)
	btnRef = els[1]["ref"].(string)
	fillRes := call("browser_fill", map[string]any{"ref": emailRef, "text": "go", "slowly": true, "press_enter": true})
	if fillRes["ok"] != true || strings.Join(mock.insertedText, "") != "go" {
		t.Fatalf("fill slowly failed: %#v inserted=%v", fillRes, mock.insertedText)
	}
	fullSnap = call("browser_snapshot", map[string]any{"format": "json"})
	els = fullSnap["elements"].([]map[string]any)
	if hov := call("browser_hover", map[string]any{"ref": els[1]["ref"]}); hov["ok"] != true {
		t.Fatalf("hover failed: %#v", hov)
	}
	fullSnap = call("browser_snapshot", map[string]any{"format": "json"})
	els = fullSnap["elements"].([]map[string]any)
	if drg := call("browser_drag", map[string]any{"source_ref": els[1]["ref"], "dx": 50, "dy": 0, "steps": 3}); drg["ok"] != true {
		t.Fatalf("drag failed: %#v", drg)
	}
	if fwd := call("browser_forward", nil); fwd["ok"] != true {
		t.Fatalf("forward failed: %#v", fwd)
	}
	if rel := call("browser_reload", nil); rel["ok"] != true {
		t.Fatalf("reload failed: %#v", rel)
	}

	// 7. Set-of-Marks annotated screenshot mounts and cleans up
	shotRes, _ := app.MCP.CallTool(ctx, "browser_screenshot", map[string]any{"annotate": true})
	if shotRes.IsError || len(shotRes.Content) != 2 || shotRes.Content[1].Type != "image" {
		t.Fatalf("annotated screenshot failed: %#v", shotRes)
	}
	if mock.annotatedMount == 0 || mock.annotatedRemove == 0 {
		t.Fatalf("expected SoM mount (%d) and unmount (%d)", mock.annotatedMount, mock.annotatedRemove)
	}

	// 8. Cookies get / set / delete / clear
	ck := call("browser_cookies", map[string]any{"operation": "get"})
	if ck["ok"] != true || len(ck["cookies"].([]map[string]any)) != 1 {
		t.Fatalf("cookies get failed: %#v", ck)
	}
	if setRes := call("browser_cookies", map[string]any{"operation": "set", "name": "tok", "value": "xyz", "http_only": true}); setRes["set"] != true {
		t.Fatalf("cookies set failed: %#v", setRes)
	}
	if delRes := call("browser_cookies", map[string]any{"operation": "delete", "name": "tok"}); delRes["deleted"] != true {
		t.Fatalf("cookies delete failed: %#v", delRes)
	}
	if clrRes := call("browser_cookies", map[string]any{"operation": "clear"}); clrRes["cleared"] != true {
		t.Fatalf("cookies clear failed: %#v", clrRes)
	}

	// 9. Downloads list + save
	if mock.downloadDir != "" {
		dlFile := filepath.Join(mock.downloadDir, "G1")
		_ = os.WriteFile(dlFile, []byte("report-data"), 0o644)
		mock.sendEvent("S_T1", "Browser.downloadWillBegin", map[string]any{"guid": "G1", "url": "https://example.com/r.txt", "suggestedFilename": "r.txt"})
		mock.sendEvent("S_T1", "Browser.downloadProgress", map[string]any{"guid": "G1", "state": "completed"})
		// Wait briefly for event processing
		for i := 0; i < 40; i++ {
			dlList := call("browser_downloads", map[string]any{"operation": "list"})
			if raw, _ := json.Marshal(dlList["downloads"]); strings.Contains(string(raw), "r.txt") {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		savePath := filepath.Join(allowedDir, "saved.txt")
		saved := call("browser_downloads", map[string]any{"operation": "save", "path": savePath})
		if saved["saved"] != true {
			t.Fatalf("download save failed: %#v", saved)
		}
		gotBytes, _ := os.ReadFile(savePath)
		if string(gotBytes) != "report-data" {
			t.Fatalf("unexpected saved download content: %q", string(gotBytes))
		}
	}

	// 10. Route add / list / remove + PDF + wait_for network_idle
	if rAdd := call("browser_route", map[string]any{"operation": "add", "pattern": "**/api/*", "body": `{"ok":1}`}); rAdd["ok"] != true {
		t.Fatalf("route add failed: %#v", rAdd)
	}
	if rRem := call("browser_route", map[string]any{"operation": "remove"}); rRem["removed"] != 1 {
		t.Fatalf("route remove failed: %#v", rRem)
	}
	if pdfRes := call("browser_pdf", nil); pdfRes["ok"] != true || pdfRes["data_base64"] == "" {
		t.Fatalf("pdf failed: %#v", pdfRes)
	}
	if waitRes := call("browser_wait", map[string]any{"wait_for": map[string]any{"network_idle": true, "idle_ms": 100, "timeout_ms": 1000}}); waitRes["ok"] != true {
		t.Fatalf("wait network_idle failed: %#v", waitRes)
	}

	// 11. browser_exec with async/await + built-in find_element/click_text/fill_label
	execRes := call("browser_exec", map[string]any{
		"code": `
			var btn = await find_element("Continue");
			await fill_label("Email", "test@example.com");
			await click_text("Continue");
			btn.name;
		`,
	})
	if execRes["ok"] != true || execRes["result"] != "Continue" {
		t.Fatalf("browser_exec failed: %#v", execRes)
	}
}

func TestStableTabIDAndSessionTimeoutAutoRecovery(t *testing.T) {
	for _, tc := range []struct {
		name           string
		rejectDiscover bool
	}{
		{name: "fallback_polling", rejectDiscover: true},
		{name: "push_discovery", rejectDiscover: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := newMockCDP(t)
			mock.rejectSetDiscoverTargets = tc.rejectDiscover
			cfg, err := config.ReadConfig(func(k string) (string, bool) {
				switch k {
				case "CHROME_CDP_URL":
					return mock.server.URL, true
				case "CHROME_AUTO_ADB":
					return "1", true
				}
				return "", false
			})
			if err != nil {
				t.Fatal(err)
			}
			cfg.ActionTimeout = 500
			var adbMu sync.Mutex
			var adbCalls [][]string
			adbRunner := func(_ context.Context, _ string, args []string) (string, string, error) {
				adbMu.Lock()
				adbCalls = append(adbCalls, append([]string(nil), args...))
				adbMu.Unlock()
				if len(args) > 0 && args[0] == "devices" {
					return "List of devices attached\nSER_MOCK\tdevice\n", "", nil
				}
				return "", "", nil
			}
			app := NewApp(cfg, Options{ADBRunner: adbRunner})
			defer app.Close()

			ctx := context.Background()
			call := func(name string, args map[string]any) map[string]any {
				t.Helper()
				res, _ := app.MCP.CallTool(ctx, name, args)
				return res.StructuredContent
			}

			st := call("browser_status", nil)
			if st["ok"] != true {
				t.Fatalf("status failed: %#v", st)
			}
			tabs := st["tabs"].([]browser.TabSummary)
			if len(tabs) == 0 || tabs[0].TabID != "tab_T1" {
				t.Fatalf("expected deterministic tab_T1, got %#v", tabs)
			}

			sel := call("browser_select_tab", map[string]any{"tab_id": "tab_T1"})
			if sel["ok"] != true {
				t.Fatalf("select failed: %#v", sel)
			}

			// Reconnect preserves tab_id and selected state.
			st2 := call("browser_status", map[string]any{"reconnect": true})
			if st2["ok"] != true {
				t.Fatalf("reconnect status failed: %#v", st2)
			}
			tabs2 := st2["tabs"].([]browser.TabSummary)
			if len(tabs2) == 0 || tabs2[0].TabID != "tab_T1" || !tabs2[0].Selected {
				t.Fatalf("expected tab_T1 to remain stable and selected across reconnect, got %#v", tabs2)
			}

			// Simulate SESSION_TIMEOUT: browser_evaluate should auto-reconnect (and foreground Chrome via ADB) and succeed once.
			adbMu.Lock()
			adbCalls = nil
			adbMu.Unlock()
			mock.mu.Lock()
			if tc.rejectDiscover {
				mock.dropGetTargets = 1
			} else {
				mock.dropActivateTarget = 1
			}
			mock.mu.Unlock()

			ev := call("browser_evaluate", map[string]any{"expression": "window.uploadDone", "snapshot": false})
			if ev["ok"] != true || ev["result"] != "parsed-ok" || ev["tab_id"] != "tab_T1" {
				t.Fatalf("expected SESSION_TIMEOUT auto-recovery on evaluate, got %#v", ev)
			}
			adbMu.Lock()
			sawForeground := false
			for _, c := range adbCalls {
				if len(c) >= 4 && c[2] == "shell" && c[3] == "am" {
					sawForeground = true
					break
				}
			}
			adbMu.Unlock()
			if !sawForeground {
				t.Fatalf("expected ADB am start foregrounding during SESSION_TIMEOUT recovery, got %v", adbCalls)
			}

			// Ref-based calls must NOT blindly retry on SESSION_TIMEOUT (refs belong to the dead session).
			if tc.rejectDiscover {
				mock.mu.Lock()
				mock.dropGetTargets = 1
				mock.mu.Unlock()
			} else {
				// Reconnect leaves tab_T1 unattached so Target.activateTarget will time out.
				_ = call("browser_status", map[string]any{"reconnect": true})
				mock.mu.Lock()
				mock.dropActivateTarget = 1
				mock.mu.Unlock()
			}
			refFail := call("browser_click", map[string]any{"ref": "s1:e1"})
			if refFail["ok"] != false {
				t.Fatalf("expected ref-based click not to retry on SESSION_TIMEOUT, got %#v", refFail)
			}
		})
	}
}

func TestSelectorsSingleFrameSnapshotAndEnhancedBatch(t *testing.T) {
	mock := newMockCDP(t)
	mock.multiFrame = true
	allowedDir := t.TempDir()
	cfg, err := config.ReadConfig(func(k string) (string, bool) {
		switch k {
		case "CHROME_CDP_URL":
			return mock.server.URL, true
		case "CHROME_AUTO_ADB":
			return "0", true
		case "CHROME_ALLOW_CONSOLE_MESSAGES":
			return "1", true
		case "CHROME_ALLOWED_DIRS":
			return allowedDir, true
		}
		return "", false
	})
	if err != nil {
		t.Fatal(err)
	}
	app := NewApp(cfg, Options{})
	defer app.Close()

	ctx := context.Background()
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		res, _ := app.MCP.CallTool(ctx, name, args)
		return res.StructuredContent
	}

	if sel := call("browser_select_tab", map[string]any{"tab_id": "tab_T1"}); sel["ok"] != true {
		t.Fatalf("select tab failed: %#v", sel)
	}

	// 1. Single-frame compact snapshot targets only frame_1 (contextId 2) without evaluating main frame (contextId 1).
	mock.mu.Lock()
	mock.evalCalls = nil
	mock.mu.Unlock()

	snap := call("browser_snapshot", map[string]any{
		"frame_id": "frame_1",
		"compact":  true,
		"roles":    []string{"file_input"},
	})
	if snap["ok"] != true || snap["frame_id"] != "frame_1" || snap["format"] != "compact" {
		t.Fatalf("unexpected single-frame compact snapshot: %#v", snap)
	}
	frames := snap["frames"].([]map[string]any)
	if len(frames) != 1 || frames[0]["frame_id"] != "frame_1" {
		t.Fatalf("expected only frame_1 in frames, got %#v", frames)
	}
	if !strings.Contains(snap["elements_text"].(string), `file_input "Choose file" frame=frame_1 accept=".pdf" multiple`) {
		t.Fatalf("unexpected compact elements_text: %q", snap["elements_text"])
	}
	mock.mu.Lock()
	for _, ec := range mock.evalCalls {
		if cid, ok := ec["contextId"].(float64); ok && int(cid) == 1 {
			t.Fatalf("expected main frame (contextId 1) not to be evaluated when frame_id=frame_1, got %#v", ec)
		}
	}
	mock.mu.Unlock()

	// Invalid frame_id returns FRAME_UNAVAILABLE.
	badFrame := call("browser_snapshot", map[string]any{"frame_id": "frame_99"})
	if badFrame["ok"] != false {
		t.Fatalf("expected FRAME_UNAVAILABLE, got %#v", badFrame)
	}

	// 2. Chained selector actions without snapshots or STALE_REF.
	tmpFile := filepath.Join(allowedDir, "invoice.pdf")
	if err := os.WriteFile(tmpFile, []byte("%PDF-1.4\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if clk := call("browser_click", map[string]any{"frame_id": "frame_1", "selector": ".dismiss-modal", "snapshot": false}); clk["ok"] != true {
		t.Fatalf("selector click failed: %#v", clk)
	}
	if fil := call("browser_fill", map[string]any{"frame_id": "frame_1", "selector": "input[name='note']", "text": "hello", "snapshot": false}); fil["ok"] != true {
		t.Fatalf("selector fill failed: %#v", fil)
	}
	upl := call("browser_upload", map[string]any{
		"frame_id":          "frame_1",
		"selector":          `input[type="file"]`,
		"paths":             []string{tmpFile},
		"wait_for_selector": ".upload-ready",
		"wait_timeout_ms":   1500,
		"snapshot":          false,
	})
	if upl["ok"] != true || upl["executed"] != true {
		t.Fatalf("selector upload+wait failed: %#v", upl)
	}
	waitMap := upl["wait"].(map[string]any)
	if waitMap["matched"] != true {
		t.Fatalf("expected wait.matched=true, got %#v", waitMap)
	}

	// Missing / invalid selector errors.
	if nf := call("browser_click", map[string]any{"selector": "#missing"}); nf["ok"] != false {
		t.Fatalf("expected ELEMENT_NOT_FOUND, got %#v", nf)
	}
	if inv := call("browser_click", map[string]any{"selector": "input[bad"}); inv["ok"] != false {
		t.Fatalf("expected INVALID_SELECTOR, got %#v", inv)
	}

	// 3. Enhanced browser_batch: selector click + selector upload + wait + evaluate in one call.
	batchRes := call("browser_batch", map[string]any{
		"snapshot": false,
		"actions": []map[string]any{
			{"action": "click", "frame_id": "frame_1", "selector": ".open-upload"},
			{"action": "upload", "frame_id": "frame_1", "selector": `input[type="file"]`, "paths": []string{tmpFile}},
			{"action": "wait", "frame_id": "frame_1", "selector": ".upload-ready", "timeout_ms": 1000},
			{"action": "evaluate", "frame_id": "frame_1", "expression": "window.uploadDone"},
		},
	})
	if batchRes["ok"] != true || batchRes["completed"] != true {
		t.Fatalf("enhanced batch failed: %#v", batchRes)
	}
	results := batchRes["results"].([]map[string]any)
	if len(results) != 4 || results[1]["action"] != "upload" || results[2]["action"] != "wait" || results[3]["result"] != "parsed-ok" {
		t.Fatalf("unexpected batch step results: %#v", results)
	}

	// Batch wait_timeout stops before subsequent evaluate step.
	mock.mu.Lock()
	mock.waitUnmatched = true
	mock.mu.Unlock()
	stoppedBatch := call("browser_batch", map[string]any{
		"snapshot": false,
		"actions": []map[string]any{
			{"action": "wait", "frame_id": "frame_1", "selector": ".never", "timeout_ms": 150},
			{"action": "evaluate", "frame_id": "frame_1", "expression": "window.uploadDone"},
		},
	})
	if stoppedBatch["ok"] != true || stoppedBatch["completed"] != false {
		t.Fatalf("expected stopped batch, got %#v", stoppedBatch)
	}
	stopped := stoppedBatch["stopped"].(map[string]any)
	if stopped["reason"] != "wait_timeout" || stopped["index"] != 0 {
		t.Fatalf("expected wait_timeout at index 0, got %#v", stopped)
	}
	_ = time.Millisecond
}

func TestWaitForReResolvesReplacedFrame(t *testing.T) {
	mock := newMockCDP(t)
	mock.multiFrame = true
	mock.waitMatchContextID = 3
	cfg, err := config.ReadConfig(func(k string) (string, bool) {
		switch k {
		case "CHROME_CDP_URL":
			return mock.server.URL, true
		case "CHROME_AUTO_ADB":
			return "0", true
		case "CHROME_ALLOW_CONSOLE_MESSAGES":
			return "1", true
		}
		return "", false
	})
	if err != nil {
		t.Fatal(err)
	}
	app := NewApp(cfg, Options{})
	defer app.Close()

	ctx := context.Background()
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		res, _ := app.MCP.CallTool(ctx, name, args)
		return res.StructuredContent
	}

	if sel := call("browser_select_tab", map[string]any{"tab_id": "tab_T1"}); sel["ok"] != true {
		t.Fatalf("select tab failed: %#v", sel)
	}

	doneEmit := make(chan struct{})
	go func() {
		defer close(doneEmit)
		time.Sleep(120 * time.Millisecond)
		mock.sendEvent("S_T1", "Page.frameDetached", map[string]any{"frameId": "F_CHILD"})
		mock.sendEvent("S_T1", "Page.frameAttached", map[string]any{"frameId": "F_CHILD_2", "parentFrameId": "F_MAIN"})
		mock.sendEvent("S_T1", "Page.frameNavigated", map[string]any{
			"frame": map[string]any{
				"id":       "F_CHILD_2",
				"parentId": "F_MAIN",
				"url":      "https://example.com/upload-frame?v=2",
				"name":     "uploader",
			},
		})
		mock.sendEvent("S_T1", "Runtime.executionContextCreated", map[string]any{
			"context": map[string]any{
				"id":      3,
				"auxData": map[string]any{"isDefault": true, "frameId": "F_CHILD_2"},
			},
		})
	}()

	res := call("browser_wait", map[string]any{
		"wait_for": map[string]any{
			"frame_id":   "frame_1",
			"selector":   ".upload-ready",
			"timeout_ms": 2000,
		},
		"snapshot": false,
	})
	<-doneEmit
	if res["ok"] != true {
		t.Fatalf("expected ok=true, got %#v", res)
	}
	waitRes, ok := res["wait"].(map[string]any)
	if !ok || waitRes["matched"] != true {
		t.Fatalf("expected wait.matched=true after frame replacement, got %#v", res)
	}

	mock.mu.Lock()
	sawCtx3 := false
	for _, ec := range mock.evalCalls {
		if cid, ok := ec["contextId"].(float64); ok && int(cid) == 3 {
			sawCtx3 = true
			break
		}
	}
	mock.mu.Unlock()
	if !sawCtx3 {
		t.Fatalf("expected WaitFor to re-resolve frame_1 to new contextId 3")
	}

	missing := call("browser_wait", map[string]any{
		"wait_for": map[string]any{
			"frame_id":   "frame_99",
			"selector":   ".missing",
			"timeout_ms": 150,
		},
		"snapshot": false,
	})
	waitErr, ok := missing["wait_error"].(errs.ErrorDescription)
	if !ok || waitErr.Code != "FRAME_UNAVAILABLE" {
		t.Fatalf("expected wait_error FRAME_UNAVAILABLE, got %#v", missing)
	}
}

func TestLazyRuntimeAndIsolatedWorld(t *testing.T) {
	mock := newMockCDP(t)
	defer mock.server.Close()

	cfg, err := config.ReadConfig(func(k string) (string, bool) {
		switch k {
		case "CHROME_CDP_URL":
			return mock.server.URL, true
		case "CHROME_AUTO_ADB":
			return "0", true
		case "CHROME_ALLOW_CONSOLE_MESSAGES":
			return "1", true
		}
		return "", false
	})
	if err != nil {
		t.Fatal(err)
	}
	app := NewApp(cfg, Options{})
	defer app.Close()

	ctx := context.Background()
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		res, _ := app.MCP.CallTool(ctx, name, args)
		return res.StructuredContent
	}

	if sel := call("browser_select_tab", map[string]any{"tab_id": "tab_T1"}); sel["ok"] != true {
		t.Fatalf("select tab failed: %#v", sel)
	}
	if snap := call("browser_snapshot", map[string]any{}); snap["ok"] != true {
		t.Fatalf("snapshot failed: %#v", snap)
	}
	// Main-frame evaluate should also not require Runtime.enable.
	if ev := call("browser_evaluate", map[string]any{"expression": "document.title", "snapshot": false}); ev["ok"] != true {
		t.Fatalf("evaluate failed: %#v", ev)
	}
	// Network watching should not enable Runtime.enable either.
	if nw := call("browser_network_requests", map[string]any{"action": "watch"}); nw["ok"] != true {
		t.Fatalf("network watch failed: %#v", nw)
	}

	countMethod := func(name string) int {
		mock.mu.Lock()
		defer mock.mu.Unlock()
		n := 0
		for _, m := range mock.methodsCalled {
			if m == name {
				n++
			}
		}
		return n
	}

	if got := countMethod("Runtime.enable"); got != 0 {
		t.Fatalf("expected Runtime.enable not to be called before console_messages, got %d", got)
	}
	if got := countMethod("DOM.enable"); got != 0 {
		t.Fatalf("expected DOM.enable not to be called during basic attach/snapshot, got %d", got)
	}
	if got := countMethod("Page.createIsolatedWorld"); got == 0 {
		t.Fatalf("expected Page.createIsolatedWorld to be called for isolated DOM evaluation")
	}

	// Explicitly watching console messages lazily enables Runtime.enable when CHROME_ALLOW_CONSOLE_MESSAGES=1.
	if cw := call("browser_console_messages", map[string]any{"action": "watch"}); cw["ok"] != true {
		t.Fatalf("console watch failed: %#v", cw)
	}
	if got := countMethod("Runtime.enable"); got != 1 {
		t.Fatalf("expected Runtime.enable to be called once after console_messages, got %d", got)
	}
}

func TestConsoleMessagesDisabledByDefault(t *testing.T) {
	mock := newMockCDP(t)
	defer mock.server.Close()

	cfg, err := config.ReadConfig(func(k string) (string, bool) {
		switch k {
		case "CHROME_CDP_URL":
			return mock.server.URL, true
		case "CHROME_AUTO_ADB":
			return "0", true
		}
		return "", false
	})
	if err != nil {
		t.Fatal(err)
	}
	app := NewApp(cfg, Options{})
	defer app.Close()

	ctx := context.Background()
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		res, _ := app.MCP.CallTool(ctx, name, args)
		return res.StructuredContent
	}

	if sel := call("browser_select_tab", map[string]any{"tab_id": "tab_T1"}); sel["ok"] != true {
		t.Fatalf("select tab failed: %#v", sel)
	}

	// Direct browser_console_messages call must be blocked by default.
	cw := call("browser_console_messages", map[string]any{"action": "watch"})
	if cw["ok"] != false {
		t.Fatalf("expected browser_console_messages to fail by default, got %#v", cw)
	}
	errDesc, ok := cw["error"].(errs.ErrorDescription)
	if !ok || errDesc.Code != "CONSOLE_MESSAGES_DISABLED" {
		t.Fatalf("expected CONSOLE_MESSAGES_DISABLED, got %#v", cw["error"])
	}

	// browser_exec console_messages() and raw cdp("Runtime.enable" / "Debugger.enable") must also be blocked.
	for _, code := range []string{
		`console_messages({action: "watch"})`,
		`cdp("Runtime.enable")`,
		`cdp("Debugger.enable")`,
	} {
		res := call("browser_exec", map[string]any{"code": code, "include_snapshot": false})
		if res["ok"] != false {
			t.Fatalf("expected browser_exec(%s) to be blocked by default, got %#v", code, res)
		}
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	for _, m := range mock.methodsCalled {
		if m == "Runtime.enable" || m == "Debugger.enable" {
			t.Fatalf("expected %s never to be called when CHROME_ALLOW_CONSOLE_MESSAGES=0", m)
		}
	}
}

func TestUnexpectedAboutBlankRedirectAndTargetCrash(t *testing.T) {
	mock := newMockCDP(t)
	mock.redirectToAboutBlank = true
	defer mock.server.Close()

	cfg, err := config.ReadConfig(func(k string) (string, bool) {
		switch k {
		case "CHROME_CDP_URL":
			return mock.server.URL, true
		case "CHROME_AUTO_ADB":
			return "0", true
		case "CHROME_ALLOW_CONSOLE_MESSAGES":
			return "1", true
		}
		return "", false
	})
	if err != nil {
		t.Fatal(err)
	}
	app := NewApp(cfg, Options{})
	defer app.Close()

	ctx := context.Background()
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		res, _ := app.MCP.CallTool(ctx, name, args)
		return res.StructuredContent
	}

	if sel := call("browser_select_tab", map[string]any{"tab_id": "tab_T1"}); sel["ok"] != true {
		t.Fatalf("select tab failed: %#v", sel)
	}

	nav := call("browser_navigate", map[string]any{"url": "https://protected.example.com/"})
	if nav["ok"] != true {
		t.Fatalf("navigate failed: %#v", nav)
	}
	warn, ok := nav["redirect_warning"].(map[string]any)
	if !ok || warn["code"] != "UNEXPECTED_ABOUT_BLANK" {
		t.Fatalf("expected redirect_warning UNEXPECTED_ABOUT_BLANK, got %#v", nav)
	}

	// Simulate renderer crash event.
	mock.sendEvent("S_T1", "Inspector.targetCrashed", map[string]any{})
	time.Sleep(50 * time.Millisecond)

	crashedSnap := call("browser_snapshot", map[string]any{})
	if crashedSnap["ok"] != false {
		t.Fatalf("expected crashed snapshot to fail, got %#v", crashedSnap)
	}
	errObj, ok := crashedSnap["error"].(errs.ErrorDescription)
	if !ok || errObj.Code != "TARGET_CRASHED" {
		t.Fatalf("expected TARGET_CRASHED error, got %#v", crashedSnap)
	}

	// Navigating recovers from crashed state.
	mock.mu.Lock()
	mock.redirectToAboutBlank = false
	mock.mu.Unlock()
	recovered := call("browser_navigate", map[string]any{"url": "https://example.com/"})
	if recovered["ok"] != true {
		t.Fatalf("expected navigate to recover crashed tab, got %#v", recovered)
	}
	if _, hasWarn := recovered["redirect_warning"]; hasWarn {
		t.Fatalf("did not expect redirect_warning on normal navigation, got %#v", recovered["redirect_warning"])
	}
}

func TestCompactDefaultsAndActionTextElision(t *testing.T) {
	mock := newMockCDP(t)
	cfg, err := config.ReadConfig(func(k string) (string, bool) {
		switch k {
		case "CHROME_CDP_URL":
			return mock.server.URL, true
		case "CHROME_AUTO_ADB":
			return "0", true
		case "CHROME_ALLOW_CONSOLE_MESSAGES":
			return "1", true
		}
		return "", false
	})
	if err != nil {
		t.Fatal(err)
	}
	app := NewApp(cfg, Options{})
	defer app.Close()

	ctx := context.Background()
	call := func(name string, args map[string]any) map[string]any {
		res, ok := app.MCP.CallTool(ctx, name, args)
		if !ok {
			t.Fatalf("tool %s not registered", name)
		}
		return res.StructuredContent
	}

	st := call("browser_status", nil)
	tabsRaw, _ := json.Marshal(st["tabs"])
	var tabs []struct {
		TabID string `json:"tab_id"`
	}
	_ = json.Unmarshal(tabsRaw, &tabs)
	_ = call("browser_select_tab", map[string]any{"tab_id": tabs[0].TabID})

	// 1. Default browser_snapshot is compact and smaller than json format.
	defaultSnap := call("browser_snapshot", nil)
	if defaultSnap["format"] != "compact" || defaultSnap["elements_text"] == nil {
		t.Fatalf("expected compact default snapshot, got %#v", defaultSnap)
	}
	if _, hasEls := defaultSnap["elements"]; hasEls {
		t.Fatalf("expected no elements array in default compact snapshot")
	}
	jsonSnap := call("browser_snapshot", map[string]any{"format": "json"})
	if jsonSnap["elements"] == nil {
		t.Fatalf("expected elements array when format=json, got %#v", jsonSnap)
	}
	defaultBytes, _ := json.Marshal(defaultSnap)
	jsonBytes, _ := json.Marshal(jsonSnap)
	if len(defaultBytes) >= len(jsonBytes) {
		t.Fatalf("expected compact snapshot (%d bytes) to be smaller than json snapshot (%d bytes)", len(defaultBytes), len(jsonBytes))
	}

	// 2. Action on the same URL returns a compact snapshot and elides unchanged frame text.
	els := jsonSnap["elements"].([]map[string]any)
	hov := call("browser_hover", map[string]any{"ref": els[1]["ref"]})
	if hov["ok"] != true {
		t.Fatalf("hover failed: %#v", hov)
	}
	hovSnap, _ := hov["snapshot"].(map[string]any)
	if hovSnap == nil || hovSnap["format"] != "compact" {
		t.Fatalf("expected compact action snapshot, got %#v", hovSnap)
	}
	frames, _ := hovSnap["frames"].([]map[string]any)
	if len(frames) == 0 || frames[0]["text_unchanged"] != true {
		t.Fatalf("expected unchanged frame text to be elided on action, got %#v", frames)
	}
	if _, hasText := frames[0]["text"]; hasText {
		t.Fatalf("expected frame text key to be omitted when unchanged, got %#v", frames[0])
	}

	// 3. browser_exec keeps structured page_info() inside JS but returns a compact final snapshot.
	execRes := call("browser_exec", map[string]any{
		"code": `
			var info = page_info();
			if (!Array.isArray(info.elements) || info.elements.length === 0) {
				throw new Error("expected structured elements inside browser_exec");
			}
			var btn = await find_element("Continue");
			btn.name;
		`,
	})
	if execRes["ok"] != true || execRes["result"] != "Continue" {
		t.Fatalf("browser_exec failed: %#v", execRes)
	}
	execSnap, _ := execRes["snapshot"].(map[string]any)
	if execSnap == nil || execSnap["format"] != "compact" || execSnap["elements_text"] == nil {
		t.Fatalf("expected compact final snapshot from browser_exec, got %#v", execSnap)
	}
	if _, hasEls := execSnap["elements"]; hasEls {
		t.Fatalf("expected no elements array in compact browser_exec final snapshot")
	}
}

func TestExecCompactSnapshotCacheReuse(t *testing.T) {
	t.Run("default_compact_mode_reuses_snapshots", func(t *testing.T) {
		mock := newMockCDP(t)
		cfg, err := config.ReadConfig(func(k string) (string, bool) {
			switch k {
			case "CHROME_CDP_URL":
				return mock.server.URL, true
			case "CHROME_AUTO_ADB":
				return "0", true
			}
			return "", false
		})
		if err != nil {
			t.Fatal(err)
		}
		if cfg.SnapshotFormat != "compact" {
			t.Fatalf("expected default SnapshotFormat=compact, got %q", cfg.SnapshotFormat)
		}
		app := NewApp(cfg, Options{})
		defer app.Close()

		ctx := context.Background()
		call := func(name string, args map[string]any) map[string]any {
			t.Helper()
			res, ok := app.MCP.CallTool(ctx, name, args)
			if !ok || res.StructuredContent == nil {
				t.Fatalf("%s returned ok=%v structured=%v", name, ok, res.StructuredContent)
			}
			return res.StructuredContent
		}

		tabsRes := call("browser_tabs", nil)
		tabs, _ := tabsRes["tabs"].([]browser.TabSummary)
		if len(tabs) == 0 {
			t.Fatalf("expected tabs, got %#v", tabsRes)
		}
		tabID := tabs[0].TabID

		assertReused := func(label string, execRes map[string]any, snapRef map[string]any) {
			t.Helper()
			if execRes["ok"] != true {
				t.Fatalf("%s: browser_exec failed: %#v", label, execRes)
			}
			stats, _ := execRes["stats"].(map[string]any)
			if stats["reused_snapshot"] != true {
				t.Fatalf("%s: expected reused_snapshot=true, got %#v", label, stats)
			}
			if stats["snapshots"] != 1 {
				t.Fatalf("%s: expected snapshots=1, got %#v", label, stats)
			}
			finalSnap, _ := execRes["snapshot"].(map[string]any)
			if finalSnap == nil || finalSnap["format"] != "compact" || finalSnap["elements_text"] == nil {
				t.Fatalf("%s: expected compact final snapshot, got %#v", label, finalSnap)
			}
			if _, hasEls := finalSnap["elements"]; hasEls {
				t.Fatalf("%s: expected no elements array in compact final snapshot", label)
			}
			if snapRef != nil {
				if snapRef["refs_current"] != true {
					t.Fatalf("%s: expected refs_current=true, got %#v", label, snapRef)
				}
				if snapRef["snapshot_id"] != finalSnap["snapshot_id"] {
					t.Fatalf("%s: expected ref snapshot_id %v == final %v", label, snapRef["snapshot_id"], finalSnap["snapshot_id"])
				}
			}
		}

		// 1. select_tab inside browser_exec
		selExec := call("browser_exec", map[string]any{
			"code": fmt.Sprintf(`select_tab(%q)`, tabID),
		})
		selResult, _ := selExec["result"].(map[string]any)
		selSnapRef, _ := selResult["snapshot"].(map[string]any)
		assertReused("select_tab", selExec, selSnapRef)

		// 2. new_tab inside browser_exec
		newTabExec := call("browser_exec", map[string]any{
			"code": `new_tab("https://example.com/")`,
		})
		newTabResult, _ := newTabExec["result"].(map[string]any)
		newTabSnapRef, _ := newTabResult["snapshot"].(map[string]any)
		assertReused("new_tab", newTabExec, newTabSnapRef)

		// 3. browser_snapshot inside browser_exec
		snapExec := call("browser_exec", map[string]any{
			"code": `browser_snapshot({})`,
		})
		snapRef, _ := snapExec["result"].(map[string]any)
		assertReused("browser_snapshot", snapExec, snapRef)

		// 4. page_info({format: "compact"}) inside browser_exec
		piExec := call("browser_exec", map[string]any{
			"code": `page_info({format: "compact"})`,
		})
		piRef, _ := piExec["result"].(map[string]any)
		assertReused("page_info_compact", piExec, piRef)

		// 5. auto-observed action inside browser_exec (hover using a fresh ref)
		jsonSnap := call("browser_snapshot", map[string]any{"format": "json"})
		els, _ := jsonSnap["elements"].([]map[string]any)
		if len(els) < 2 {
			t.Fatalf("expected elements from browser_snapshot, got %#v", jsonSnap)
		}
		ref, _ := els[1]["ref"].(string)
		actExec := call("browser_exec", map[string]any{
			"observation": "auto",
			"code":        fmt.Sprintf(`hover(%q)`, ref),
		})
		actResult, _ := actExec["result"].(map[string]any)
		actSnapRef, _ := actResult["snapshot"].(map[string]any)
		assertReused("auto_observed_hover", actExec, actSnapRef)
	})

	t.Run("json_mode_expands_compact_page_info", func(t *testing.T) {
		mock := newMockCDP(t)
		cfg, err := config.ReadConfig(func(k string) (string, bool) {
			switch k {
			case "CHROME_CDP_URL":
				return mock.server.URL, true
			case "CHROME_AUTO_ADB":
				return "0", true
			case "CHROME_SNAPSHOT_FORMAT":
				return "json", true
			}
			return "", false
		})
		if err != nil {
			t.Fatal(err)
		}
		app := NewApp(cfg, Options{})
		defer app.Close()

		ctx := context.Background()
		call := func(name string, args map[string]any) map[string]any {
			t.Helper()
			res, ok := app.MCP.CallTool(ctx, name, args)
			if !ok || res.StructuredContent == nil {
				t.Fatalf("%s returned ok=%v structured=%v", name, ok, res.StructuredContent)
			}
			return res.StructuredContent
		}

		tabsRes := call("browser_tabs", nil)
		tabs, _ := tabsRes["tabs"].([]browser.TabSummary)
		tabID := tabs[0].TabID
		_ = call("browser_select_tab", map[string]any{"tab_id": tabID})

		execRes := call("browser_exec", map[string]any{
			"code": `page_info({format: "compact"})`,
		})
		if execRes["ok"] != true {
			t.Fatalf("browser_exec failed: %#v", execRes)
		}
		stats, _ := execRes["stats"].(map[string]any)
		if stats["reused_snapshot"] != true || stats["snapshots"] != 1 {
			t.Fatalf("expected reused_snapshot=true and snapshots=1, got %#v", stats)
		}
		refObj, _ := execRes["result"].(map[string]any)
		if refObj["refs_current"] != true {
			t.Fatalf("expected refs_current=true, got %#v", refObj)
		}
		finalSnap, _ := execRes["snapshot"].(map[string]any)
		if finalSnap == nil || finalSnap["format"] == "compact" || finalSnap["elements"] == nil {
			t.Fatalf("expected full JSON final snapshot in json mode, got %#v", finalSnap)
		}
	})
}

func TestAndroidAppControlToolsAndExecWithoutChrome(t *testing.T) {
	// Create a valid 200x400 PNG for screencap mock
	img := image.NewRGBA(image.Rect(0, 0, 200, 400))
	for y := 0; y < 400; y++ {
		for x := 0; x < 200; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 50, G: 100, B: 200, A: 255})
		}
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	pngBytes := pngBuf.Bytes()

	sampleXML := `<?xml version='1.0' encoding='UTF-8' standalone='yes' ?>
<hierarchy rotation="0">
  <node index="0" text="Search" resource-id="com.android.settings:id/search_bar" class="android.widget.EditText" package="com.android.settings" content-desc="Search settings" clickable="true" enabled="true" focusable="true" focused="false" scrollable="false" long-clickable="false" checkable="false" checked="false" password="false" selected="false" bounds="[40,120][1040,240]" />
  <node index="1" text="Wi-Fi" resource-id="com.android.settings:id/wifi_row" class="android.widget.Button" package="com.android.settings" content-desc="" clickable="true" enabled="true" focusable="true" focused="false" scrollable="false" long-clickable="false" checkable="false" checked="false" password="false" selected="false" bounds="[40,300][1040,460]" />
</hierarchy>`

	var (
		adbMu    sync.Mutex
		adbCalls []string
	)
	runner := func(_ context.Context, _ string, args []string) (string, string, error) {
		line := strings.Join(args, " ")
		adbMu.Lock()
		adbCalls = append(adbCalls, line)
		adbMu.Unlock()
		switch {
		case line == "devices":
			return "List of devices attached\nPHONE_99\tdevice\n", "", nil
		case strings.Contains(line, "wm size"):
			return "Physical size: 1080x2400\n", "", nil
		case strings.Contains(line, "dumpsys window displays"):
			return "mCurrentFocus=Window{1 u0 com.android.settings/.Settings}\n", "", nil
		case strings.Contains(line, "dumpsys power"):
			return "mWakefulness=Awake\n", "", nil
		case strings.Contains(line, "uiautomator dump /dev/tty"):
			return sampleXML, "", nil
		case strings.Contains(line, "pm list packages"):
			return "package:com.android.settings\npackage:com.example.notes\n", "", nil
		case strings.Contains(line, "monkey -p com.example.notes"):
			return "Events injected: 1\n", "", nil
		default:
			return "", "", nil
		}
	}
	bytesRunner := func(ctx context.Context, name string, args []string) ([]byte, string, error) {
		if strings.Contains(strings.Join(args, " "), "screencap -p") {
			return pngBytes, "", nil
		}
		out, stderr, err := runner(ctx, name, args)
		return []byte(out), stderr, err
	}

	// Point CHROME_CDP_URL to an unreachable port to prove app_* works without Chrome!
	cfg, err := config.ReadConfig(func(k string) (string, bool) {
		switch k {
		case "CHROME_CDP_URL":
			return "http://127.0.0.1:1", true
		case "CHROME_AUTO_ADB":
			return "0", true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatal(err)
	}

	app := NewApp(cfg, Options{ADBRunner: runner, ADBBytesRunner: bytesRunner})
	defer app.Close()

	ctx := context.Background()
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		res, ok := app.MCP.CallTool(ctx, name, args)
		if !ok || res.StructuredContent == nil {
			t.Fatalf("%s returned ok=%v structured=%v", name, ok, res.StructuredContent)
		}
		return res.StructuredContent
	}

	st := call("app_status", map[string]any{})
	if st["ok"] != true || st["android_serial"] != "PHONE_99" || st["package"] != "com.android.settings" {
		t.Fatalf("unexpected app_status: %#v", st)
	}

	snap := call("app_snapshot", map[string]any{})
	if snap["ok"] != true || snap["format"] != "compact" || !strings.Contains(snap["elements_text"].(string), `button "Wi-Fi"`) {
		t.Fatalf("unexpected app_snapshot: %#v", snap)
	}

	tap := call("app_tap", map[string]any{"ref": "a2", "snapshot": false})
	if tap["ok"] != true || tap["x"] != 540 || tap["y"] != 380 {
		t.Fatalf("unexpected app_tap: %#v", tap)
	}

	sw := call("app_swipe", map[string]any{"direction": "up", "snapshot": false})
	if sw["ok"] != true || sw["direction"] != "up" {
		t.Fatalf("unexpected app_swipe: %#v", sw)
	}

	typ := call("app_type", map[string]any{"text": "wifi", "press_enter": true, "snapshot": false})
	if typ["ok"] != true || typ["press_enter"] != true {
		t.Fatalf("unexpected app_type: %#v", typ)
	}

	key := call("app_key", map[string]any{"key": "home", "snapshot": false})
	if key["ok"] != true || key["keycode"] != "KEYCODE_HOME" {
		t.Fatalf("unexpected app_key: %#v", key)
	}

	list := call("app_manage", map[string]any{"operation": "list", "filter": "notes"})
	if list["ok"] != true || list["count"] != 1 {
		t.Fatalf("unexpected app_manage list: %#v", list)
	}

	launch := call("app_manage", map[string]any{"operation": "launch", "package": "com.example.notes", "snapshot": false})
	if launch["ok"] != true || launch["package"] != "com.example.notes" {
		t.Fatalf("unexpected app_manage launch: %#v", launch)
	}

	waitRes := call("app_wait", map[string]any{"text": "Wi-Fi", "timeout_ms": 2000})
	if waitRes["ok"] != true || waitRes["matched"] != true {
		t.Fatalf("unexpected app_wait: %#v", waitRes)
	}

	shotRes, ok := app.MCP.CallTool(ctx, "app_screenshot", map[string]any{"annotate": true, "max_dim": 300})
	if !ok || shotRes.IsError || len(shotRes.Content) < 2 || shotRes.Content[1].Type != "image" {
		t.Fatalf("unexpected app_screenshot: %#v", shotRes)
	}

	// Verify app_* helpers work inside browser_exec even in compact mode and without Chrome running!
	compactCfg := cfg
	compactCfg.ToolMode = "compact"
	compactApp := NewApp(compactCfg, Options{ADBRunner: runner, ADBBytesRunner: bytesRunner})
	defer compactApp.Close()

	execRes, ok := compactApp.MCP.CallTool(ctx, "browser_exec", map[string]any{
		"code": `
			var s = app_snapshot();
			if (!Array.isArray(s.elements) || s.elements.length !== 2) {
				throw new Error("expected 2 elements from app_snapshot()");
			}
			var t = app_tap({ ref: s.elements[1].ref, snapshot: false });
			t.x + "," + t.y;
		`,
	})
	if !ok || execRes.IsError || execRes.StructuredContent["ok"] != true || execRes.StructuredContent["result"] != "540,380" {
		t.Fatalf("browser_exec app_* helper failed: %#v", execRes.StructuredContent)
	}
}

func TestPostScriptObservationReusesResolvedPageState(t *testing.T) {
	for _, mode := range []struct {
		name           string
		rejectDiscover bool
		wantGetTargets int
	}{
		{name: "push_discovery", rejectDiscover: false, wantGetTargets: 0},
		{name: "fallback_polling", rejectDiscover: true, wantGetTargets: 1},
	} {
		t.Run(mode.name, func(t *testing.T) {
			mock := newMockCDP(t)
			mock.rejectSetDiscoverTargets = mode.rejectDiscover
			cfg := config.Config{
				Endpoint:       mock.server.URL,
				ToolMode:       "full",
				ActionTimeout:  5000,
				RequestTimeout: 10000,
				SnapshotFormat: "json",
			}
			app := NewApp(cfg, Options{})
			t.Cleanup(app.Close)

			ctx := context.Background()
			call := func(name string, args map[string]any) map[string]any {
				t.Helper()
				res, ok := app.MCP.CallTool(ctx, name, args)
				if !ok || res.StructuredContent == nil {
					t.Fatalf("%s returned ok=%v structured=%v", name, ok, res.StructuredContent)
				}
				return res.StructuredContent
			}

			tabsRes := call("browser_tabs", map[string]any{})
			tabs, _ := tabsRes["tabs"].([]browser.TabSummary)
			if len(tabs) == 0 {
				t.Fatalf("expected tabs, got %#v", tabsRes)
			}
			tabID := tabs[0].TabID
			sel := call("browser_select_tab", map[string]any{"tab_id": tabID})
			if sel["ok"] != true {
				t.Fatalf("select_tab failed: %#v", sel)
			}

			// Ensure a cached default snapshot exists (format=json).
			if snap := call("browser_snapshot", map[string]any{"tab_id": tabID, "format": "json"}); snap["ok"] != true {
				t.Fatalf("snapshot failed: %#v", snap)
			}

			countGetTargets := func() int {
				mock.mu.Lock()
				defer mock.mu.Unlock()
				n := 0
				for _, m := range mock.methodsCalled {
					if m == "Target.getTargets" {
						n++
					}
				}
				return n
			}

			// Case 1: script does not mutate DOM -> post-script observation reuses cached snapshot.
			before := countGetTargets()
			execHit := call("browser_exec", map[string]any{
				"tab_id": tabID,
				"code":   `1 + 1`,
			})
			if execHit["ok"] != true {
				t.Fatalf("browser_exec cache hit failed: %#v", execHit)
			}
			stats, _ := execHit["stats"].(map[string]any)
			if stats["reused_snapshot"] != true {
				t.Fatalf("expected reused_snapshot=true, got %#v", stats)
			}
			if got := countGetTargets() - before; got != mode.wantGetTargets {
				t.Fatalf("expected %d Target.getTargets call on post-script cache hit, got %d", mode.wantGetTargets, got)
			}

			// Case 2: ClearRefs forces cache miss -> post-script observation falls back to Observe+Snapshot.
			app.controller.ClearRefs()
			before = countGetTargets()
			execMiss := call("browser_exec", map[string]any{
				"tab_id": tabID,
				"code":   `2 + 2`,
			})
			if execMiss["ok"] != true || execMiss["snapshot"] == nil {
				t.Fatalf("browser_exec cache miss failed: %#v", execMiss)
			}
			if got := countGetTargets() - before; got != mode.wantGetTargets {
				t.Fatalf("expected %d Target.getTargets call on post-script cache miss, got %d", mode.wantGetTargets, got)
			}
		})
	}
}

func TestSyncedPageStateServerRPCCounts(t *testing.T) {
	for _, mode := range []struct {
		name           string
		rejectDiscover bool
		wantSingle     int
		wantActionObs  int
	}{
		{name: "push_discovery", rejectDiscover: false, wantSingle: 0, wantActionObs: 0},
		{name: "fallback_polling", rejectDiscover: true, wantSingle: 1, wantActionObs: 2},
	} {
		t.Run(mode.name, func(t *testing.T) {
			mock := newMockCDP(t)
			mock.rejectSetDiscoverTargets = mode.rejectDiscover
			cfg := config.Config{
				Endpoint:             mock.server.URL,
				ToolMode:             "full",
				ActionTimeout:        5000,
				RequestTimeout:       10000,
				SnapshotFormat:       "json",
				AllowConsoleMessages: true,
			}
			app := NewApp(cfg, Options{})
			t.Cleanup(app.Close)

			ctx := context.Background()
			call := func(name string, args map[string]any) (map[string]any, int) {
				t.Helper()
				res, ok := app.MCP.CallTool(ctx, name, args)
				if !ok || res.StructuredContent == nil {
					t.Fatalf("%s returned ok=%v structured=%v", name, ok, res.StructuredContent)
				}
				return res.StructuredContent, len(res.Content)
			}

			tabsRes, _ := call("browser_tabs", map[string]any{})
			tabs, _ := tabsRes["tabs"].([]browser.TabSummary)
			if len(tabs) == 0 {
				t.Fatalf("expected tabs, got %#v", tabsRes)
			}
			tabID := tabs[0].TabID
			if sel, _ := call("browser_select_tab", map[string]any{"tab_id": tabID}); sel["ok"] != true {
				t.Fatalf("select_tab failed: %#v", sel)
			}

			countMethod := func(method string) int {
				mock.mu.Lock()
				defer mock.mu.Unlock()
				n := 0
				for _, m := range mock.methodsCalled {
					if m == method {
						n++
					}
				}
				return n
			}

			// 1. browser_console_messages.
			before := countMethod("Target.getTargets")
			consoleRes, _ := call("browser_console_messages", map[string]any{
				"tab_id": tabID,
				"action": "drain",
			})
			if consoleRes["ok"] != true {
				t.Fatalf("browser_console_messages failed: %#v", consoleRes)
			}
			if got := countMethod("Target.getTargets") - before; got != mode.wantSingle {
				t.Fatalf("browser_console_messages Target.getTargets = %d, want %d", got, mode.wantSingle)
			}

			// 2. Action (browser_press) with include_screenshot: true.
			before = countMethod("Target.getTargets")
			pressRes, contentLen := call("browser_press", map[string]any{
				"tab_id":             tabID,
				"key":                "Enter",
				"include_screenshot": true,
			})
			if pressRes["ok"] != true {
				t.Fatalf("browser_press failed: %#v", pressRes)
			}
			if contentLen < 2 {
				t.Fatalf("expected image content item when include_screenshot=true, got %d items", contentLen)
			}
			if got := countMethod("Target.getTargets") - before; got != mode.wantActionObs {
				t.Fatalf("browser_press(include_screenshot=true) Target.getTargets = %d, want %d", got, mode.wantActionObs)
			}

			// 3. Batch (browser_batch) with include_screenshot: true.
			before = countMethod("Target.getTargets")
			batchRes, contentLen := call("browser_batch", map[string]any{
				"tab_id":             tabID,
				"include_screenshot": true,
				"actions": []any{
					map[string]any{"action": "press", "key": "Enter"},
				},
			})
			if batchRes["ok"] != true {
				t.Fatalf("browser_batch failed: %#v", batchRes)
			}
			if contentLen < 2 {
				t.Fatalf("expected image content item when include_screenshot=true, got %d items", contentLen)
			}
			if got := countMethod("Target.getTargets") - before; got != mode.wantActionObs {
				t.Fatalf("browser_batch(include_screenshot=true) Target.getTargets = %d, want %d", got, mode.wantActionObs)
			}

			// 4. Standalone browser_evaluate and browser_snapshot.
			before = countMethod("Target.getTargets")
			if evRes, _ := call("browser_evaluate", map[string]any{"tab_id": tabID, "expression": "window.uploadDone", "snapshot": false}); evRes["ok"] != true {
				t.Fatalf("browser_evaluate failed: %#v", evRes)
			}
			if got := countMethod("Target.getTargets") - before; got != mode.wantSingle {
				t.Fatalf("browser_evaluate Target.getTargets = %d, want %d", got, mode.wantSingle)
			}
			before = countMethod("Target.getTargets")
			if snapRes, _ := call("browser_snapshot", map[string]any{"tab_id": tabID, "format": "json"}); snapRes["ok"] != true {
				t.Fatalf("browser_snapshot failed: %#v", snapRes)
			}
			if got := countMethod("Target.getTargets") - before; got != mode.wantSingle {
				t.Fatalf("browser_snapshot Target.getTargets = %d, want %d", got, mode.wantSingle)
			}
		})
	}
}

func TestExec10StepPushDiscovery20msRTT(t *testing.T) {
	run := func(t *testing.T, rejectDiscover bool) (getTargets int, elapsed time.Duration) {
		t.Helper()
		mock := newMockCDP(t)
		mock.rejectSetDiscoverTargets = rejectDiscover
		mock.rtt = 20 * time.Millisecond
		cfg := config.Config{
			Endpoint:       mock.server.URL,
			ToolMode:       "full",
			ActionTimeout:  5000,
			RequestTimeout: 10000,
			SnapshotFormat: "json",
		}
		app := NewApp(cfg, Options{})
		t.Cleanup(app.Close)

		ctx := context.Background()
		call := func(name string, args map[string]any) map[string]any {
			t.Helper()
			res, ok := app.MCP.CallTool(ctx, name, args)
			if !ok || res.StructuredContent == nil {
				t.Fatalf("%s returned ok=%v structured=%v", name, ok, res.StructuredContent)
			}
			return res.StructuredContent
		}

		tabsRes := call("browser_tabs", map[string]any{})
		tabs := tabsRes["tabs"].([]browser.TabSummary)
		tabID := tabs[0].TabID
		if sel := call("browser_select_tab", map[string]any{"tab_id": tabID}); sel["ok"] != true {
			t.Fatalf("select_tab failed: %#v", sel)
		}

		countGetTargets := func() int {
			mock.mu.Lock()
			defer mock.mu.Unlock()
			n := 0
			for _, m := range mock.methodsCalled {
				if m == "Target.getTargets" {
					n++
				}
			}
			return n
		}

		before := countGetTargets()
		start := time.Now()
		res := call("browser_exec", map[string]any{
			"tab_id":      tabID,
			"observation": "manual",
			"code": `
				for (let i = 0; i < 10; i++) {
					press("Enter", { snapshot: false });
				}
				"done";
			`,
		})
		elapsed = time.Since(start)
		if res["ok"] != true || res["result"] != "done" || res["snapshot"] == nil {
			t.Fatalf("10-step browser_exec failed: %#v", res)
		}
		return countGetTargets() - before, elapsed
	}

	pushTargets, pushElapsed := run(t, false)
	fallbackTargets, fallbackElapsed := run(t, true)
	t.Logf("10-step browser_exec @ 20ms RTT: push_discovery getTargets=%d elapsed=%v | fallback_polling getTargets=%d elapsed=%v",
		pushTargets, pushElapsed.Round(time.Millisecond), fallbackTargets, fallbackElapsed.Round(time.Millisecond))

	if pushTargets != 0 {
		t.Fatalf("push_discovery 10-step browser_exec Target.getTargets = %d, want 0", pushTargets)
	}
	if fallbackTargets != 21 {
		t.Fatalf("fallback_polling 10-step browser_exec Target.getTargets = %d, want 21", fallbackTargets)
	}
	if pushElapsed >= fallbackElapsed {
		t.Fatalf("expected push_discovery (%v) to be faster than fallback_polling (%v)", pushElapsed, fallbackElapsed)
	}
}

func TestDirectMCPCallsEmitTextContentBeforeImages(t *testing.T) {
	mock := newMockCDP(t)

	// Minimal valid 1x1 PNG for Android screenshot mock.
	var pngBuf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	_ = png.Encode(&pngBuf, img)
	pngBytes := pngBuf.Bytes()

	failAndroidShot := false
	adbRunner := func(_ context.Context, _ string, args []string) (string, string, error) {
		joined := strings.Join(args, " ")
		switch {
		case len(args) > 0 && args[0] == "devices":
			return "List of devices attached\nPHONE_1\tdevice\n", "", nil
		case strings.Contains(joined, "uiautomator dump /dev/tty"):
			return `<?xml version='1.0' encoding='UTF-8' standalone='yes' ?><hierarchy rotation="0"><node index="0" text="Wi-Fi" resource-id="com.android.settings:id/wifi" class="android.widget.Button" package="com.android.settings" content-desc="" clickable="true" enabled="true" bounds="[0,0][100,50]" /></hierarchy>`, "", nil
		case strings.Contains(joined, "dumpsys window"):
			return "mCurrentFocus=Window{1 u0 com.android.settings/.Settings}\n", "", nil
		case strings.Contains(joined, "wm size"):
			return "Physical size: 1080x2400\n", "", nil
		default:
			return "", "", nil
		}
	}
	adbBytesRunner := func(ctx context.Context, name string, args []string) ([]byte, string, error) {
		if strings.Contains(strings.Join(args, " "), "screencap -p") {
			if failAndroidShot {
				return nil, "screencap failed", errs.New("ADB_FAILED", "screencap failed", "Retry.", nil)
			}
			return pngBytes, "", nil
		}
		out, stderr, err := adbRunner(ctx, name, args)
		return []byte(out), stderr, err
	}

	cfg := config.Config{
		Endpoint:       mock.server.URL,
		Serial:         "PHONE_1",
		ToolMode:       "full",
		SnapshotFormat: "json",
		ActionTimeout:  3000,
		RequestTimeout: 8000,
	}
	app := NewApp(cfg, Options{ADBRunner: adbRunner, ADBBytesRunner: adbBytesRunner})
	defer app.Close()

	ctx := context.Background()
	verifyTextMatchesStructured := func(name string, args map[string]any, wantImages int) {
		t.Helper()
		res, found := app.MCP.CallTool(ctx, name, args)
		if !found {
			t.Fatalf("tool not found: %s", name)
		}
		if res.IsError {
			t.Fatalf("%s returned error: %#v", name, res.StructuredContent)
		}
		if len(res.Content) != 1+wantImages {
			t.Fatalf("%s expected %d content items, got %d: %#v", name, 1+wantImages, len(res.Content), res.Content)
		}
		if res.Content[0].Type != "text" {
			t.Fatalf("%s expected Content[0].Type == text, got %q", name, res.Content[0].Type)
		}
		wantJSON, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatalf("%s marshal StructuredContent: %v", name, err)
		}
		if res.Content[0].Text != string(wantJSON) {
			t.Fatalf("%s Content[0].Text mismatch:\ngot:  %s\nwant: %s", name, res.Content[0].Text, string(wantJSON))
		}
		for i := 1; i < len(res.Content); i++ {
			if res.Content[i].Type != "image" || res.Content[i].Data == "" {
				t.Fatalf("%s expected image item at Content[%d], got %#v", name, i, res.Content[i])
			}
		}
	}

	// Select tab first so browser_* calls operate on T1.
	verifyTextMatchesStructured("browser_select_tab", map[string]any{"tab_id": "tab_T1"}, 0)

	// 1. browser_snapshot emits text at index 0; observed action with include_screenshot emits text before image.
	verifyTextMatchesStructured("browser_snapshot", map[string]any{"format": "json"}, 0)
	verifyTextMatchesStructured("browser_reload", map[string]any{"include_screenshot": true}, 1)

	// 2. browser_screenshot emits text at index 0 and image at index 1.
	verifyTextMatchesStructured("browser_screenshot", map[string]any{}, 1)

	// 3. browser_exec calling browser_screenshot() internally emits text at index 0 and helper image at index 1.
	verifyTextMatchesStructured("browser_exec", map[string]any{
		"code": `browser_screenshot(); var el = find_element("Continue"); el.name;`,
	}, 1)

	// 4. app_snapshot without screenshot, with screenshot, and on screenshot error.
	verifyTextMatchesStructured("app_snapshot", map[string]any{}, 0)
	verifyTextMatchesStructured("app_snapshot", map[string]any{"include_screenshot": true}, 1)

	failAndroidShot = true
	resErrShot, found := app.MCP.CallTool(ctx, "app_snapshot", map[string]any{"include_screenshot": true})
	if !found || resErrShot.IsError {
		t.Fatalf("app_snapshot with screenshot error should still succeed: found=%v err=%v", found, resErrShot.IsError)
	}
	if len(resErrShot.Content) != 1 || resErrShot.Content[0].Type != "text" {
		t.Fatalf("expected single text item on screenshot error, got %#v", resErrShot.Content)
	}
	if resErrShot.StructuredContent["screenshot_error"] == nil || !strings.Contains(resErrShot.Content[0].Text, `"screenshot_error"`) {
		t.Fatalf("expected screenshot_error in both StructuredContent and Content[0].Text, got %s", resErrShot.Content[0].Text)
	}
}

func TestAndroidMCPToolsOverlappedScreenshotAndErrors(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 200, 400))
	for y := 0; y < 400; y++ {
		for x := 0; x < 200; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 25, G: 75, B: 140, A: 255})
		}
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	pngBytes := pngBuf.Bytes()

	sampleXML := `<?xml version='1.0' encoding='UTF-8' standalone='yes' ?>
<hierarchy rotation="0">
  <node index="0" text="Wi-Fi" resource-id="com.android.settings:id/wifi_row" class="android.widget.Button" package="com.android.settings" content-desc="" clickable="true" enabled="true" focusable="true" focused="false" scrollable="false" long-clickable="false" checkable="false" checked="false" password="false" selected="false" bounds="[40,300][1040,460]" />
</hierarchy>`

	var (
		mu             sync.Mutex
		barrierEnabled bool
		arrived        atomic.Int32
		bothStarted    chan struct{}
		failDump       bool
		failScreencap  bool
	)
	resetBarrier := func(enable bool) {
		mu.Lock()
		barrierEnabled = enable
		arrived.Store(0)
		bothStarted = make(chan struct{})
		mu.Unlock()
	}

	runner := func(_ context.Context, _ string, args []string) (string, string, error) {
		line := strings.Join(args, " ")
		switch {
		case line == "devices":
			return "List of devices attached\nPHONE_99\tdevice\n", "", nil
		case strings.Contains(line, "wm size"):
			return "Physical size: 1080x2400\n", "", nil
		case strings.Contains(line, "dumpsys window displays"):
			return "mCurrentFocus=Window{1 u0 com.android.settings/.Settings}\n", "", nil
		case strings.Contains(line, "monkey -p com.example.notes"):
			return "Events injected: 1\n", "", nil
		default:
			return "", "", nil
		}
	}
	bytesRunner := func(ctx context.Context, name string, args []string) ([]byte, string, error) {
		line := strings.Join(args, " ")
		isDump := strings.Contains(line, "uiautomator dump")
		isCap := strings.Contains(line, "screencap -p")
		if isDump || isCap {
			mu.Lock()
			useBarrier := barrierEnabled
			ch := bothStarted
			fd := failDump
			fc := failScreencap
			mu.Unlock()

			if useBarrier {
				if arrived.Add(1) == 2 {
					close(ch)
				}
				select {
				case <-ch:
				case <-time.After(1500 * time.Millisecond):
					return nil, "timed out waiting for concurrent dump+screencap", errors.New("not concurrent")
				case <-ctx.Done():
					return nil, "", ctx.Err()
				}
			}
			if isDump {
				if fd {
					return nil, "ERROR: dump failed", errors.New("exit status 1")
				}
				return []byte(sampleXML), "", nil
			}
			if fc {
				return nil, "ERROR: screencap failed", errors.New("exit status 1")
			}
			return pngBytes, "", nil
		}
		out, stderr, err := runner(ctx, name, args)
		return []byte(out), stderr, err
	}

	cfg, err := config.ReadConfig(func(k string) (string, bool) {
		switch k {
		case "CHROME_CDP_URL":
			return "http://127.0.0.1:1", true
		case "CHROME_AUTO_ADB":
			return "0", true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatal(err)
	}

	app := NewApp(cfg, Options{ADBRunner: runner, ADBBytesRunner: bytesRunner})
	defer app.Close()
	ctx := context.Background()

	// All 8 Android MCP tools with include_screenshot: true must overlap dump and screencap (proven by barrier).
	cases := []struct {
		tool string
		args map[string]any
	}{
		{"app_snapshot", map[string]any{"include_screenshot": true, "annotate_screenshot": true}},
		{"app_tap", map[string]any{"x": 100, "y": 200, "snapshot": true, "include_screenshot": true, "annotate_screenshot": true}},
		{"app_swipe", map[string]any{"direction": "up", "snapshot": true, "include_screenshot": true, "annotate_screenshot": true}},
		{"app_type", map[string]any{"text": "hi", "snapshot": true, "include_screenshot": true, "annotate_screenshot": true}},
		{"app_key", map[string]any{"key": "home", "snapshot": true, "include_screenshot": true, "annotate_screenshot": true}},
		{"app_manage", map[string]any{"operation": "launch", "package": "com.example.notes", "snapshot": true, "include_screenshot": true, "annotate_screenshot": true}},
		{"app_wait", map[string]any{"package": "com.android.settings", "timeout_ms": 2000, "include_screenshot": true, "annotate_screenshot": true}},
		{"app_batch", map[string]any{"actions": []any{map[string]any{"action": "key", "key": "back"}}, "snapshot": true, "include_screenshot": true, "annotate_screenshot": true}},
	}
	for _, tc := range cases {
		t.Run(tc.tool+"_overlapped", func(t *testing.T) {
			resetBarrier(true)
			res, found := app.MCP.CallTool(ctx, tc.tool, tc.args)
			if !found || res.IsError {
				t.Fatalf("%s failed: found=%v isError=%v structured=%#v", tc.tool, found, res.IsError, res.StructuredContent)
			}
			if len(res.Content) != 2 || res.Content[0].Type != "text" || res.Content[1].Type != "image" {
				t.Fatalf("%s expected text+image content, got %#v", tc.tool, res.Content)
			}
			if _, leaked := res.StructuredContent["_observed_screenshot"]; leaked {
				t.Fatalf("%s leaked internal _observed_screenshot key", tc.tool)
			}
		})
	}

	// Snapshot failure in app_snapshot returns snapshot error directly.
	resetBarrier(false)
	mu.Lock()
	failDump = true
	failScreencap = false
	mu.Unlock()
	resSnapErr, found := app.MCP.CallTool(ctx, "app_snapshot", map[string]any{"include_screenshot": true})
	if !found || !resSnapErr.IsError {
		t.Fatalf("expected app_snapshot to return error when Snapshot fails, got %#v", resSnapErr)
	}

	// Screencap failure in app_tap returns snapshot with screenshot_error in StructuredContent.
	mu.Lock()
	failDump = false
	failScreencap = true
	mu.Unlock()
	resTapShotErr, found := app.MCP.CallTool(ctx, "app_tap", map[string]any{"x": 50, "y": 50, "snapshot": true, "include_screenshot": true})
	if !found || resTapShotErr.IsError {
		t.Fatalf("expected app_tap to succeed with screenshot_error, got %#v", resTapShotErr)
	}
	if resTapShotErr.StructuredContent["snapshot"] == nil || resTapShotErr.StructuredContent["screenshot_error"] == nil {
		t.Fatalf("expected both snapshot and screenshot_error in StructuredContent: %#v", resTapShotErr.StructuredContent)
	}
}

func TestObservedResultPrefetchedScreenshotAndAnnotations(t *testing.T) {
	mock := newMockCDP(t)
	allowedDir := t.TempDir()
	app := NewApp(config.Config{
		Endpoint:       mock.server.URL,
		AllowedDirs:    []string{allowedDir},
		ActionTimeout:  2000,
		RequestTimeout: 5000,
		SnapshotFormat: "compact",
	}, Options{})
	defer app.Close()

	ctx := context.Background()
	countMethod := func(method string) int {
		mock.mu.Lock()
		defer mock.mu.Unlock()
		n := 0
		for _, m := range mock.methodsCalled {
			if m == method {
				n++
			}
		}
		return n
	}

	callTool := func(name string, args map[string]any) (map[string]any, string, int) {
		t.Helper()
		res, found := app.MCP.CallTool(ctx, name, args)
		if !found {
			t.Fatalf("tool not found: %s", name)
		}
		if res.IsError {
			t.Fatalf("%s returned error: %#v", name, res.StructuredContent)
		}
		if _, leaked := res.StructuredContent[browser.ObservedScreenshotKey]; leaked {
			t.Fatalf("%s leaked internal key %q into StructuredContent", name, browser.ObservedScreenshotKey)
		}
		text := ""
		if len(res.Content) > 0 && res.Content[0].Type == "text" {
			text = res.Content[0].Text
			if strings.Contains(text, browser.ObservedScreenshotKey) {
				t.Fatalf("%s leaked internal key %q into JSON text: %s", name, browser.ObservedScreenshotKey, text)
			}
		}
		images := 0
		for _, item := range res.Content {
			if item.Type == "image" {
				images++
			}
		}
		return res.StructuredContent, text, images
	}

	// Select tab T1.
	callTool("browser_select_tab", map[string]any{"tab_id": "tab_T1"})

	// 1. Action (browser_press) with non-annotated include_screenshot: exactly 1 Page.captureScreenshot, 1 image, no internal key leak.
	beforeShots := countMethod("Page.captureScreenshot")
	_, _, imgs := callTool("browser_press", map[string]any{
		"tab_id":             "tab_T1",
		"key":                "Enter",
		"include_screenshot": true,
	})
	if imgs != 1 {
		t.Fatalf("browser_press expected 1 image, got %d", imgs)
	}
	if got := countMethod("Page.captureScreenshot") - beforeShots; got != 1 {
		t.Fatalf("browser_press Page.captureScreenshot count = %d, want 1", got)
	}

	// 2. Batch (browser_batch) with non-annotated include_screenshot: exactly 1 Page.captureScreenshot.
	beforeShots = countMethod("Page.captureScreenshot")
	_, _, imgs = callTool("browser_batch", map[string]any{
		"tab_id":             "tab_T1",
		"include_screenshot": true,
		"actions": []any{
			map[string]any{"action": "press", "key": "Enter"},
		},
	})
	if imgs != 1 {
		t.Fatalf("browser_batch expected 1 image, got %d", imgs)
	}
	if got := countMethod("Page.captureScreenshot") - beforeShots; got != 1 {
		t.Fatalf("browser_batch Page.captureScreenshot count = %d, want 1", got)
	}

	// 3. Upload (browser_upload) with non-annotated include_screenshot: exactly 1 Page.captureScreenshot.
	tmpFile := filepath.Join(allowedDir, "sample.txt")
	if err := os.WriteFile(tmpFile, []byte("hello"), 0o600); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	beforeShots = countMethod("Page.captureScreenshot")
	_, _, imgs = callTool("browser_upload", map[string]any{
		"tab_id":             "tab_T1",
		"selector":           "input[type=file]",
		"paths":              []any{tmpFile},
		"include_screenshot": true,
	})
	if imgs != 1 {
		t.Fatalf("browser_upload expected 1 image, got %d", imgs)
	}
	if got := countMethod("Page.captureScreenshot") - beforeShots; got != 1 {
		t.Fatalf("browser_upload Page.captureScreenshot count = %d, want 1", got)
	}

	// 4. browser_exec with non-annotated include_screenshot (when Observe runs): exactly 1 Page.captureScreenshot.
	beforeShots = countMethod("Page.captureScreenshot")
	_, _, imgs = callTool("browser_exec", map[string]any{
		"tab_id":             "tab_T1",
		"code":               `press("Enter", { snapshot: false });`,
		"include_screenshot": true,
	})
	if imgs != 1 {
		t.Fatalf("browser_exec expected 1 image, got %d", imgs)
	}
	if got := countMethod("Page.captureScreenshot") - beforeShots; got != 1 {
		t.Fatalf("browser_exec Page.captureScreenshot count = %d, want 1", got)
	}

	// 5. screenshot_error propagation when Page.captureScreenshot fails during concurrent Observe.
	mock.mu.Lock()
	mock.failScreenshot = true
	mock.mu.Unlock()
	beforeShots = countMethod("Page.captureScreenshot")
	sc, text, imgs := callTool("browser_press", map[string]any{
		"tab_id":             "tab_T1",
		"key":                "Enter",
		"include_screenshot": true,
	})
	mock.mu.Lock()
	mock.failScreenshot = false
	mock.mu.Unlock()
	if imgs != 0 {
		t.Fatalf("expected 0 images on screenshot error, got %d", imgs)
	}
	if sc["screenshot_error"] == nil || !strings.Contains(text, `"screenshot_error"`) {
		t.Fatalf("expected screenshot_error in StructuredContent and JSON text, got %s", text)
	}
	if got := countMethod("Page.captureScreenshot") - beforeShots; got != 1 {
		t.Fatalf("expected 1 Page.captureScreenshot attempt on error (no duplicate retry), got %d", got)
	}

	// 6. Annotated screenshot (annotate_screenshot: true) runs snapshotPage BEFORE MountAnnotationsJS and Page.captureScreenshot.
	mock.mu.Lock()
	mock.eventTimeline = nil
	mock.mu.Unlock()
	beforeShots = countMethod("Page.captureScreenshot")
	_, _, imgs = callTool("browser_press", map[string]any{
		"tab_id":              "tab_T1",
		"key":                 "Enter",
		"include_screenshot":  true,
		"annotate_screenshot": true,
	})
	if imgs != 1 {
		t.Fatalf("annotated browser_press expected 1 image, got %d", imgs)
	}
	if got := countMethod("Page.captureScreenshot") - beforeShots; got != 1 {
		t.Fatalf("annotated browser_press Page.captureScreenshot count = %d, want 1", got)
	}
	mock.mu.Lock()
	timeline := append([]string(nil), mock.eventTimeline...)
	mock.mu.Unlock()
	snapIdx, mountIdx, shotIdx := -1, -1, -1
	for i, ev := range timeline {
		switch ev {
		case "snapshot":
			if snapIdx == -1 {
				snapIdx = i
			}
		case "mount_annotations":
			if mountIdx == -1 {
				mountIdx = i
			}
		case "capture_screenshot":
			if shotIdx == -1 {
				shotIdx = i
			}
		}
	}
	if snapIdx == -1 || mountIdx == -1 || shotIdx == -1 || !(snapIdx < mountIdx && mountIdx < shotIdx) {
		t.Fatalf("expected snapshot < mount_annotations < capture_screenshot, got timeline %v", timeline)
	}
}

func TestFileToolsPathContainment(t *testing.T) {
	mock := newMockCDP(t)
	base := t.TempDir()
	allowedDir := filepath.Join(base, "allowed")
	flowDir := filepath.Join(base, "flows")
	outsideDir := filepath.Join(base, "outside")
	for _, d := range []string{allowedDir, flowDir, outsideDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	victimDelete := filepath.Join(outsideDir, "victim-delete.txt")
	if err := os.WriteFile(victimDelete, []byte("do-not-delete"), 0o644); err != nil {
		t.Fatal(err)
	}
	canaryHelper := filepath.Join(outsideDir, "canary-helper.js")
	if err := os.WriteFile(canaryHelper, []byte(`var canary_secret_read = "CANARY_SECRET";`), 0o644); err != nil {
		t.Fatal(err)
	}
	victimOverwrite := filepath.Join(outsideDir, "victim-overwrite.txt")
	if err := os.WriteFile(victimOverwrite, []byte("ORIGINAL_CONTENT"), 0o644); err != nil {
		t.Fatal(err)
	}
	escapeSymlink := filepath.Join(allowedDir, "escape-link.txt")
	if err := os.Symlink(victimOverwrite, escapeSymlink); err != nil {
		t.Fatal(err)
	}
	insideUpload := filepath.Join(allowedDir, "upload.txt")
	if err := os.WriteFile(insideUpload, []byte("allowed-upload"), 0o644); err != nil {
		t.Fatal(err)
	}

	app := NewApp(config.Config{
		Endpoint:       mock.server.URL,
		AllowedDirs:    []string{allowedDir},
		FlowDir:        flowDir,
		ActionTimeout:  2000,
		RequestTimeout: 5000,
		SnapshotFormat: "compact",
	}, Options{})
	defer app.Close()

	ctx := context.Background()
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		res, found := app.MCP.CallTool(ctx, name, args)
		if !found {
			t.Fatalf("tool not found: %s", name)
		}
		return res.StructuredContent
	}

	// Select tab T1 so CDP tools have an active page.
	if sel := call("browser_select_tab", map[string]any{"tab_id": "tab_T1"}); sel["ok"] != true {
		t.Fatalf("select_tab failed: %#v", sel)
	}

	// 1. browser_flow delete outside CHROME_FLOW_DIR is blocked and file stays intact.
	flowDel := call("browser_flow", map[string]any{"operation": "delete", "name": "canary", "path": victimDelete})
	if flowDel["ok"] != false {
		t.Fatalf("expected browser_flow delete outside CHROME_FLOW_DIR to fail, got %#v", flowDel)
	}
	if _, err := os.Stat(victimDelete); err != nil {
		t.Fatalf("victim-delete.txt must remain intact: %v", err)
	}

	// 2. browser_exec helper_files outside CHROME_HELPER_FILES is blocked without reading/executing.
	execRes := call("browser_exec", map[string]any{
		"code":             `print(canary_secret_read);`,
		"helper_files":     []string{canaryHelper},
		"include_snapshot": false,
	})
	if execRes["ok"] != false {
		t.Fatalf("expected browser_exec with unallowlisted helper_files to fail, got %#v", execRes)
	}
	if raw, _ := json.Marshal(execRes); strings.Contains(string(raw), "CANARY_SECRET") {
		t.Fatalf("canary secret must not leak in exec response: %s", string(raw))
	}

	// 3. browser_media data: URL to outside path or escaping symlink is blocked; inside path works and refuses overwrite by default.
	dataURL := "data:text/plain;base64,T1ZFUldSSVRURU5fQ0FOQVJZCg=="
	for _, p := range []string{victimOverwrite, escapeSymlink} {
		mRes := call("browser_media", map[string]any{"operation": "download", "url": dataURL, "path": p})
		if mRes["ok"] != false {
			t.Fatalf("expected browser_media(%q) to fail, got %#v", p, mRes)
		}
	}
	if got, _ := os.ReadFile(victimOverwrite); string(got) != "ORIGINAL_CONTENT" {
		t.Fatalf("victim-overwrite.txt was modified: %q", string(got))
	}
	insideMedia := filepath.Join(allowedDir, "clip.txt")
	if mOK := call("browser_media", map[string]any{"operation": "download", "url": dataURL, "path": insideMedia}); mOK["ok"] != true {
		t.Fatalf("expected browser_media inside allowed dir to succeed, got %#v", mOK)
	}
	if mDup := call("browser_media", map[string]any{"operation": "download", "url": dataURL, "path": insideMedia}); mDup["ok"] != false {
		t.Fatalf("expected browser_media overwrite=false to fail on existing file, got %#v", mDup)
	}
	if mOvr := call("browser_media", map[string]any{"operation": "download", "url": dataURL, "path": insideMedia, "overwrite": true}); mOvr["ok"] != true {
		t.Fatalf("expected browser_media overwrite=true inside allowed dir to succeed, got %#v", mOvr)
	}

	// 4. browser_pdf outside allowed dir or escaping symlink is blocked; inside path works and refuses overwrite by default.
	for _, p := range []string{filepath.Join(outsideDir, "out.pdf"), escapeSymlink} {
		if pRes := call("browser_pdf", map[string]any{"path": p}); pRes["ok"] != false {
			t.Fatalf("expected browser_pdf(%q) to fail, got %#v", p, pRes)
		}
	}
	insidePDF := filepath.Join(allowedDir, "out.pdf")
	if pOK := call("browser_pdf", map[string]any{"path": insidePDF}); pOK["ok"] != true {
		t.Fatalf("expected browser_pdf inside allowed dir to succeed, got %#v", pOK)
	}
	if pDup := call("browser_pdf", map[string]any{"path": insidePDF}); pDup["ok"] != false {
		t.Fatalf("expected browser_pdf overwrite=false to fail on existing file, got %#v", pDup)
	}

	// 5. browser_upload outside allowed dir or escaping symlink is blocked; inside path succeeds.
	for _, p := range []string{victimOverwrite, escapeSymlink} {
		if uRes := call("browser_upload", map[string]any{"selector": `input[type="file"]`, "paths": []string{p}, "snapshot": false}); uRes["ok"] != false {
			t.Fatalf("expected browser_upload(%q) to fail, got %#v", p, uRes)
		}
	}
	if uOK := call("browser_upload", map[string]any{"selector": `input[type="file"]`, "paths": []string{insideUpload}, "snapshot": false}); uOK["ok"] != true {
		t.Fatalf("expected browser_upload inside allowed dir to succeed, got %#v", uOK)
	}

	// 6. browser_downloads save outside allowed dir or escaping symlink is blocked.
	for _, p := range []string{victimOverwrite, escapeSymlink} {
		if dRes := call("browser_downloads", map[string]any{"operation": "save", "path": p}); dRes["ok"] != false {
			t.Fatalf("expected browser_downloads save(%q) to fail, got %#v", p, dRes)
		}
	}
}

func TestAppStatusRestrictsAndroidSerialAndRespectsAutoADB(t *testing.T) {
	var (
		mu       sync.Mutex
		adbCalls [][]string
	)
	runner := func(_ context.Context, _ string, args []string) (string, string, error) {
		mu.Lock()
		adbCalls = append(adbCalls, append([]string(nil), args...))
		mu.Unlock()
		switch {
		case len(args) > 0 && args[0] == "devices":
			return "List of devices attached\nAUTHORIZED_USB_1\tdevice\n", "", nil
		case len(args) >= 2 && args[0] == "mdns" && args[1] == "services":
			return "List of discovered mdns services\nadb-phone\t_adb-tls-connect._tcp\t192.168.1.42:41234\n", "", nil
		case len(args) >= 2 && args[0] == "connect":
			return "connected to " + args[1], "", nil
		case len(args) >= 5 && args[0] == "-s" && args[2] == "shell" && args[3] == "wm" && args[4] == "size":
			return "Physical size: 1080x2400\n", "", nil
		case len(args) >= 5 && args[0] == "-s" && args[2] == "shell" && args[3] == "dumpsys" && args[4] == "window":
			return "mCurrentFocus=Window{1 u0 com.android.settings/com.android.settings.Settings}\n", "", nil
		case len(args) >= 5 && args[0] == "-s" && args[2] == "shell" && args[3] == "dumpsys" && args[4] == "power":
			return "mWakefulness=Awake\n", "", nil
		}
		return "", "", nil
	}

	assertNoConnectTo := func(t *testing.T, forbidden string) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range adbCalls {
			if len(c) >= 2 && (c[0] == "connect" || c[0] == "disconnect") && c[1] == forbidden {
				t.Fatalf("unexpected adb %s %s invocation (all calls: %v)", c[0], c[1], adbCalls)
			}
		}
	}

	t.Run("CHROME_AUTO_ADB=0 rejects arbitrary and mDNS targets without mutating serial", func(t *testing.T) {
		mu.Lock()
		adbCalls = nil
		mu.Unlock()
		cfg, err := config.ReadConfig(func(k string) (string, bool) {
			switch k {
			case "CHROME_CDP_URL":
				return "http://127.0.0.1:1", true
			case "CHROME_AUTO_ADB":
				return "0", true
			case "ANDROID_SERIAL":
				return "AUTHORIZED_USB_1", true
			}
			return "", false
		})
		if err != nil {
			t.Fatal(err)
		}
		app := NewApp(cfg, Options{ADBRunner: runner})
		defer app.Close()

		ctx := context.Background()
		for _, bad := range []string{"198.51.100.42:5555", "127.0.0.1:6379"} {
			res, ok := app.MCP.CallTool(ctx, "app_status", map[string]any{"android_serial": bad})
			if !ok || !res.IsError {
				t.Fatalf("expected error for %q, got %#v", bad, res)
			}
			errObj, _ := res.StructuredContent["error"].(errs.ErrorDescription)
			if errObj.Code != "ADB_TARGET_NOT_ALLOWED" {
				t.Fatalf("expected ADB_TARGET_NOT_ALLOWED for %q, got %+v", bad, errObj)
			}
			assertNoConnectTo(t, bad)
		}

		// Even mDNS-discovered wireless target must not invoke adb connect when CHROME_AUTO_ADB=0.
		resMDNS, ok := app.MCP.CallTool(ctx, "app_status", map[string]any{"android_serial": "192.168.1.42:41234"})
		if !ok || !resMDNS.IsError {
			t.Fatalf("expected AUTO_ADB_DISABLED for mDNS target under CHROME_AUTO_ADB=0, got %#v", resMDNS)
		}
		errObj, _ := resMDNS.StructuredContent["error"].(errs.ErrorDescription)
		if errObj.Code != "AUTO_ADB_DISABLED" {
			t.Fatalf("expected AUTO_ADB_DISABLED, got %+v", errObj)
		}
		assertNoConnectTo(t, "192.168.1.42:41234")

		// Active serial must remain AUTHORIZED_USB_1.
		stRes, ok := app.MCP.CallTool(ctx, "app_status", map[string]any{})
		if !ok || stRes.IsError || stRes.StructuredContent["android_serial"] != "AUTHORIZED_USB_1" {
			t.Fatalf("expected active serial AUTHORIZED_USB_1 to be preserved, got %#v", stRes.StructuredContent)
		}
	})

	t.Run("CHROME_AUTO_ADB=1 allows mDNS and same-host rotation while blocking arbitrary hosts", func(t *testing.T) {
		mu.Lock()
		adbCalls = nil
		mu.Unlock()
		cfg, err := config.ReadConfig(func(k string) (string, bool) {
			switch k {
			case "CHROME_CDP_URL":
				return "http://127.0.0.1:1", true
			case "CHROME_AUTO_ADB":
				return "1", true
			case "ANDROID_SERIAL":
				return "192.168.1.50:39000", true
			}
			return "", false
		})
		if err != nil {
			t.Fatal(err)
		}
		app := NewApp(cfg, Options{ADBRunner: runner})
		defer app.Close()

		ctx := context.Background()
		badRes, _ := app.MCP.CallTool(ctx, "app_status", map[string]any{"android_serial": "198.51.100.42:5555"})
		if !badRes.IsError {
			t.Fatalf("expected error for arbitrary target, got %#v", badRes.StructuredContent)
		}
		if errObj, _ := badRes.StructuredContent["error"].(errs.ErrorDescription); errObj.Code != "ADB_TARGET_NOT_ALLOWED" {
			t.Fatalf("expected ADB_TARGET_NOT_ALLOWED, got %+v", errObj)
		}
		assertNoConnectTo(t, "198.51.100.42:5555")

		// Same-host port rotation succeeds.
		rotRes, _ := app.MCP.CallTool(ctx, "app_status", map[string]any{"android_serial": "192.168.1.50:41999"})
		if rotRes.IsError || rotRes.StructuredContent["android_serial"] != "192.168.1.50:41999" {
			t.Fatalf("expected same-host port rotation to succeed, got %#v", rotRes.StructuredContent)
		}

		// mDNS-discovered wireless target succeeds.
		mdnsRes, _ := app.MCP.CallTool(ctx, "app_status", map[string]any{"android_serial": "192.168.1.42:41234"})
		if mdnsRes.IsError || mdnsRes.StructuredContent["android_serial"] != "192.168.1.42:41234" {
			t.Fatalf("expected mDNS target to succeed, got %#v", mdnsRes.StructuredContent)
		}
	})
}

func TestBrowserStatusRestrictsAndroidSerialWithoutMutatingState(t *testing.T) {
	mock := newMockCDP(t)
	var (
		mu       sync.Mutex
		adbCalls [][]string
	)
	runner := func(_ context.Context, _ string, args []string) (string, string, error) {
		mu.Lock()
		adbCalls = append(adbCalls, append([]string(nil), args...))
		mu.Unlock()
		switch {
		case len(args) > 0 && args[0] == "devices":
			return "List of devices attached\nAUTHORIZED_USB_1\tdevice\n", "", nil
		case len(args) >= 2 && args[0] == "mdns" && args[1] == "services":
			return "List of discovered mdns services\nadb-phone\t_adb-tls-connect._tcp\t192.168.1.42:41234\n", "", nil
		case len(args) >= 2 && args[0] == "connect":
			return "connected to " + args[1], "", nil
		}
		return "", "", nil
	}

	cfg, err := config.ReadConfig(func(k string) (string, bool) {
		switch k {
		case "CHROME_CDP_URL":
			return mock.server.URL, true
		case "CHROME_AUTO_ADB":
			return "1", true
		case "ANDROID_SERIAL":
			return "AUTHORIZED_USB_1", true
		}
		return "", false
	})
	if err != nil {
		t.Fatal(err)
	}
	app := NewApp(cfg, Options{ADBRunner: runner})
	defer app.Close()

	ctx := context.Background()

	// Initial browser_status succeeds on AUTHORIZED_USB_1.
	st0, ok := app.MCP.CallTool(ctx, "browser_status", nil)
	if !ok || st0.IsError || st0.StructuredContent["android_serial"] != "AUTHORIZED_USB_1" {
		t.Fatalf("expected initial browser_status on AUTHORIZED_USB_1, got %#v", st0.StructuredContent)
	}

	// Arbitrary host:port targets are rejected without calling adb connect or mutating serial.
	for _, bad := range []string{"198.51.100.42:5555", "127.0.0.1:6379"} {
		res, ok := app.MCP.CallTool(ctx, "browser_status", map[string]any{"android_serial": bad})
		if !ok || !res.IsError {
			t.Fatalf("expected error for %q, got %#v", bad, res)
		}
		errObj, _ := res.StructuredContent["error"].(errs.ErrorDescription)
		if errObj.Code != "ADB_TARGET_NOT_ALLOWED" {
			t.Fatalf("expected ADB_TARGET_NOT_ALLOWED for %q, got %+v", bad, errObj)
		}
	}

	mu.Lock()
	for _, c := range adbCalls {
		if len(c) >= 2 && (c[0] == "connect" || c[0] == "disconnect") && (c[1] == "198.51.100.42:5555" || c[1] == "127.0.0.1:6379") {
			mu.Unlock()
			t.Fatalf("unexpected adb %s %s call (all calls: %v)", c[0], c[1], adbCalls)
		}
	}
	mu.Unlock()

	// Serial must still be AUTHORIZED_USB_1 after rejected calls.
	st1, _ := app.MCP.CallTool(ctx, "browser_status", nil)
	if st1.IsError || st1.StructuredContent["android_serial"] != "AUTHORIZED_USB_1" {
		t.Fatalf("expected serial AUTHORIZED_USB_1 to remain unchanged, got %#v", st1.StructuredContent)
	}

	// mDNS-discovered wireless endpoint succeeds and updates active serial.
	stMDNS, _ := app.MCP.CallTool(ctx, "browser_status", map[string]any{"android_serial": "192.168.1.42:41234"})
	if stMDNS.IsError || stMDNS.StructuredContent["android_serial"] != "192.168.1.42:41234" {
		t.Fatalf("expected mDNS target to succeed in browser_status, got %#v", stMDNS.StructuredContent)
	}
}

func TestExecCDPMethodPolicy(t *testing.T) {
	mock := newMockCDP(t)
	defer mock.server.Close()

	cfg, err := config.ReadConfig(func(k string) (string, bool) {
		switch k {
		case "CHROME_CDP_URL":
			return mock.server.URL, true
		case "CHROME_AUTO_ADB":
			return "0", true
		}
		return "", false
	})
	if err != nil {
		t.Fatal(err)
	}
	app := NewApp(cfg, Options{})
	defer app.Close()

	ctx := context.Background()
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		res, _ := app.MCP.CallTool(ctx, name, args)
		return res.StructuredContent
	}

	if sel := call("browser_select_tab", map[string]any{"tab_id": "tab_T1"}); sel["ok"] != true {
		t.Fatalf("select tab failed: %#v", sel)
	}

	// Clear methodsCalled after initial tab attachment so we only observe browser_exec cdp() calls.
	mock.mu.Lock()
	mock.methodsCalled = nil
	mock.mu.Unlock()

	// 1. High-privilege and unapproved CDP methods must be rejected with CDP_SCOPE_INVALID
	// and never forwarded to the CDP client.
	blockedCases := []struct {
		method              string
		paramsJS            string
		wantRecoveryContain string
	}{
		{"DOM.setFileInputFiles", `{ nodeId: 1, files: ["/tmp/canary-host-file.txt"] }`, "upload()"},
		{"Page.setDownloadBehavior", `{ behavior: "allow", downloadPath: "/tmp/canary-download-dir" }`, "downloads()"},
		{"Network.getAllCookies", `{}`, "cookies()"},
		{"Storage.getCookies", `{}`, "cookies()"},
		{"Storage.setCookies", `{ cookies: [] }`, "cookies()"},
		{"Storage.clearCookies", `{}`, "cookies()"},
		{"Network.getCookies", `{}`, "cookies()"},
		{"Network.setCookie", `{ name: "a", value: "b" }`, "cookies()"},
		{"Network.setCookies", `{ cookies: [] }`, "cookies()"},
		{"Network.deleteCookies", `{ name: "a" }`, "cookies()"},
		{"Network.clearBrowserCookies", `{}`, "cookies()"},
		{"Browser.setDownloadBehavior", `{ behavior: "allow", downloadPath: "/tmp/x" }`, "list_tabs()"},
		{"Target.createTarget", `{ url: "https://example.com" }`, "list_tabs()"},
		{"Page.addScriptToEvaluateOnNewDocument", `{ source: "alert(1)" }`, "CDP"},
		{"IO.read", `{ handle: "1" }`, "CDP"},
	}

	for _, tc := range blockedCases {
		code := fmt.Sprintf(`cdp(%q, %s)`, tc.method, tc.paramsJS)
		res := call("browser_exec", map[string]any{"code": code, "include_snapshot": false})
		if res["ok"] != false {
			t.Fatalf("expected browser_exec(%s) to be blocked, got %#v", code, res)
		}
		errDesc, ok := res["error"].(errs.ErrorDescription)
		if !ok {
			t.Fatalf("expected errs.ErrorDescription for %s, got %#v", tc.method, res["error"])
		}
		if errDesc.Code != "CDP_SCOPE_INVALID" && !strings.Contains(errDesc.Message, "CDP_SCOPE_INVALID") {
			t.Fatalf("method %s: expected CDP_SCOPE_INVALID, got code=%q message=%q", tc.method, errDesc.Code, errDesc.Message)
		}
		if !strings.Contains(errDesc.Recovery, tc.wantRecoveryContain) && !strings.Contains(errDesc.Message, tc.wantRecoveryContain) {
			t.Fatalf("method %s: expected recovery/message to mention %q, got recovery=%q message=%q", tc.method, tc.wantRecoveryContain, errDesc.Recovery, errDesc.Message)
		}
	}

	mock.mu.Lock()
	calledDuringBlocked := append([]string(nil), mock.methodsCalled...)
	mock.mu.Unlock()
	blockedSet := make(map[string]struct{}, len(blockedCases))
	for _, tc := range blockedCases {
		blockedSet[tc.method] = struct{}{}
	}
	for _, m := range calledDuringBlocked {
		if _, wasBlocked := blockedSet[m]; wasBlocked {
			t.Fatalf("blocked CDP method %q reached the mock CDP connection (called: %v)", m, calledDuringBlocked)
		}
	}

	// 2. Benign page-scoped CDP methods must remain allowed and reach the CDP session.
	allowedMethods := []string{
		"DOM.getDocument",
		"Page.getLayoutMetrics",
		"CSS.getComputedStyleForNode",
		"Emulation.setDeviceMetricsOverride",
	}
	for _, method := range allowedMethods {
		code := fmt.Sprintf(`cdp(%q, {})`, method)
		res := call("browser_exec", map[string]any{"code": code, "include_snapshot": false})
		if res["ok"] != true {
			t.Fatalf("expected allowed method %s to succeed, got %#v", method, res)
		}
	}

	mock.mu.Lock()
	calledAfterAllowed := append([]string(nil), mock.methodsCalled...)
	mock.mu.Unlock()
	calledSet := make(map[string]bool, len(calledAfterAllowed))
	for _, m := range calledAfterAllowed {
		calledSet[m] = true
	}
	for _, method := range allowedMethods {
		if !calledSet[method] {
			t.Fatalf("expected allowed method %q to be forwarded to mock CDP, called=%v", method, calledAfterAllowed)
		}
	}
}

func TestArgExtractors(t *testing.T) {
	t.Run("bool", func(t *testing.T) {
		if got := argBoolPtr(nil, "flag"); got != nil {
			t.Fatalf("nil map: expected nil, got %v", *got)
		}
		if got := argBool(nil, "flag", true); !got {
			t.Fatalf("nil map: expected default true, got false")
		}

		args := map[string]any{
			"t":      true,
			"f":      false,
			"nil":    nil,
			"str":    "true",
			"number": 1,
		}
		if p := argBoolPtr(args, "missing"); p != nil {
			t.Fatalf("missing key: expected nil, got %v", *p)
		}
		if got := argBool(args, "missing", true); !got {
			t.Fatalf("missing key: expected default true")
		}
		if p := argBoolPtr(args, "nil"); p != nil {
			t.Fatalf("nil value: expected nil, got %v", *p)
		}
		if got := argBool(args, "nil", true); !got {
			t.Fatalf("nil value: expected default true")
		}
		if p := argBoolPtr(args, "str"); p != nil {
			t.Fatalf("wrong type string: expected nil, got %v", *p)
		}
		if got := argBool(args, "str", false); got {
			t.Fatalf("wrong type string: expected default false")
		}
		if p := argBoolPtr(args, "number"); p != nil {
			t.Fatalf("wrong type int: expected nil, got %v", *p)
		}
		if p := argBoolPtr(args, "t"); p == nil || !*p {
			t.Fatalf("true key: expected *true, got %v", p)
		}
		if got := argBool(args, "t", false); !got {
			t.Fatalf("true key: expected true")
		}
		if p := argBoolPtr(args, "f"); p == nil || *p {
			t.Fatalf("false key: expected *false, got %v", p)
		}
		if got := argBool(args, "f", true); got {
			t.Fatalf("false key: expected false, overriding default true")
		}
	})

	t.Run("int", func(t *testing.T) {
		if got := argIntPtr(nil, "n"); got != nil {
			t.Fatalf("nil map: expected nil, got %v", *got)
		}
		if got := argInt(nil, "n", 42); got != 42 {
			t.Fatalf("nil map: expected default 42, got %d", got)
		}

		args := map[string]any{
			"int":        7,
			"zero":       0,
			"int64":      int64(98765),
			"float_pos":  12.9,
			"float_neg":  -3.8,
			"nil":        nil,
			"str":        "123",
			"bool":       true,
			"int32":      int32(5),
		}
		for _, k := range []string{"missing", "nil", "str", "bool", "int32"} {
			if p := argIntPtr(args, k); p != nil {
				t.Fatalf("key %q: expected nil, got %d", k, *p)
			}
			if got := argInt(args, k, 99); got != 99 {
				t.Fatalf("key %q: expected default 99, got %d", k, got)
			}
		}

		wantInts := map[string]int{
			"int":       7,
			"zero":      0,
			"int64":     98765,
			"float_pos": 12,
			"float_neg": -3,
		}
		for k, want := range wantInts {
			p := argIntPtr(args, k)
			if p == nil || *p != want {
				t.Fatalf("argIntPtr(%q): got %v, want %d", k, p, want)
			}
			if got := argInt(args, k, 99); got != want {
				t.Fatalf("argInt(%q): got %d, want %d", k, got, want)
			}
		}
	})

	t.Run("float", func(t *testing.T) {
		if got := argFloatPtr(nil, "f"); got != nil {
			t.Fatalf("nil map: expected nil, got %v", *got)
		}
		if got := argFloat(nil, "f", 1.5); got != 1.5 {
			t.Fatalf("nil map: expected default 1.5, got %v", got)
		}

		args := map[string]any{
			"float64": 3.25,
			"zero":    0.0,
			"int":     4,
			"int64":   int64(-12),
			"nil":     nil,
			"str":     "3.25",
			"bool":    false,
			"float32": float32(2.5),
		}
		for _, k := range []string{"missing", "nil", "str", "bool", "float32"} {
			if p := argFloatPtr(args, k); p != nil {
				t.Fatalf("key %q: expected nil, got %v", k, *p)
			}
			if got := argFloat(args, k, 2.5); got != 2.5 {
				t.Fatalf("key %q: expected default 2.5, got %v", k, got)
			}
		}

		wantFloats := map[string]float64{
			"float64": 3.25,
			"zero":    0.0,
			"int":     4.0,
			"int64":   -12.0,
		}
		for k, want := range wantFloats {
			p := argFloatPtr(args, k)
			if p == nil || *p != want {
				t.Fatalf("argFloatPtr(%q): got %v, want %v", k, p, want)
			}
			if got := argFloat(args, k, 9.5); got != want {
				t.Fatalf("argFloat(%q): got %v, want %v", k, got, want)
			}
		}
	})
}

func TestScreenshotAttachmentHelpers(t *testing.T) {
	t.Run("appendJPEG", func(t *testing.T) {
		res := appendJPEG(okResult(map[string]any{"ok": true}), "base64data")
		if len(res.Content) != 1 {
			t.Fatalf("expected 1 content item, got %#v", res.Content)
		}
		item := res.Content[0]
		if item.Type != "image" || item.Data != "base64data" || item.MimeType != "image/jpeg" {
			t.Fatalf("unexpected JPEG content item: %#v", item)
		}
	})

	t.Run("attachScreenshotResult_success", func(t *testing.T) {
		res := attachScreenshotResult(okResult(map[string]any{"ok": true}), "imgdata", nil)
		if res.StructuredContent["screenshot_error"] != nil {
			t.Fatalf("unexpected screenshot_error: %#v", res.StructuredContent["screenshot_error"])
		}
		if len(res.Content) != 1 || res.Content[0].Type != "image" || res.Content[0].Data != "imgdata" || res.Content[0].MimeType != "image/jpeg" {
			t.Fatalf("unexpected content on success: %#v", res.Content)
		}
	})

	t.Run("attachScreenshotResult_error", func(t *testing.T) {
		res := attachScreenshotResult(okResult(map[string]any{"ok": true}), "ignored", errors.New("capture failed"))
		if len(res.Content) != 0 {
			t.Fatalf("expected no image appended on error, got %#v", res.Content)
		}
		if res.StructuredContent["screenshot_error"] == nil {
			t.Fatalf("expected screenshot_error in StructuredContent, got %#v", res.StructuredContent)
		}
	})
}
