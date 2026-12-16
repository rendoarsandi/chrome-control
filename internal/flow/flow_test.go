package flow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/rendoarsandi/chrome-control/internal/cdp"
	"github.com/rendoarsandi/chrome-control/internal/errs"
	"github.com/rendoarsandi/chrome-control/internal/safehttp"
)

func TestFlowSaveReplayAndDrift(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []map[string]any{
				{"name": q + "-pkg", "downloads": 42, "extra": true},
				{"name": q + "-alt", "downloads": 7, "extra": false},
			},
		})
	}))
	defer srv.Close()

	dir := t.TempDir()
	store := NewStore(dir)
	status := 200
	cand := &CapturedRequest{
		ID:     "r1",
		Method: "GET",
		URL:    srv.URL + "/api/search?q=terminal",
		Status: &status,
		RequestHeaders: map[string]string{
			"Accept":        "application/json",
			"Cookie":        "sid=secret",
			"Authorization": "Bearer ignore",
		},
		ResponseJSON: map[string]any{
			"items": []any{
				map[string]any{"name": "terminal-pkg", "downloads": float64(10)},
			},
		},
		HasJSON: true,
	}

	// Secret detection must refuse password leaks
	if _, err := store.BuildAndSave("bad", "", srv.URL, []*CapturedRequest{cand}, []string{"terminal"}, "", nil, ""); err == nil {
		t.Fatal("expected FLOW_SECRET_DETECTED error")
	}

	saved, err := store.BuildAndSave("search", "Search items", srv.URL, []*CapturedRequest{cand}, nil, "", map[string]string{"q": "terminal"}, "")
	if err != nil {
		t.Fatalf("save failed: %v", err)
	}
	if saved["url_template"] != srv.URL+"/api/search?q={{q}}" {
		t.Fatalf("unexpected url_template: %v", saved["url_template"])
	}
	if saved["had_credentials"] != true {
		t.Fatalf("expected had_credentials true")
	}

	// Reload from disk in a fresh store and replay via HTTP (explicitly allowing local httptest server).
	store2 := NewStore(dir)
	res, err := store2.Run(context.Background(), RunOptions{
		Name:           "search",
		Params:         map[string]string{"q": "go"},
		Fields:         []string{"name", "downloads"},
		Limit:          1,
		Mode:           "http",
		AllowLocalHTTP: true,
	})
	if err != nil {
		t.Fatalf("replay failed: %v", err)
	}
	if res["verified"] != true || res["count"] != 1 || res["total"] != 2 {
		t.Fatalf("unexpected replay result: %#v", res)
	}
	items := res["items"].([]any)
	first := items[0].(map[string]any)
	if first["name"] != "go-pkg" || first["extra"] != nil {
		t.Fatalf("unexpected projected item: %#v", first)
	}
}

func TestFlowCaptureFilteringEvictionAndCandidates(t *testing.T) {
	fc := &FlowCapture{
		requests: make(map[string]*CapturedRequest),
		secrets:  make(map[string]bool),
	}

	mustEvent := func(payload any) cdp.Event {
		t.Helper()
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal event: %v", err)
		}
		return cdp.Event{Params: raw}
	}

	// Non-XHR/Fetch and telemetry requests must be filtered out.
	fc.onRequestWillBeSent(mustEvent(map[string]any{
		"requestId": "doc-1",
		"type":      "Document",
		"request": map[string]any{
			"url":    "https://app.example.com/index.html",
			"method": "GET",
		},
	}))
	fc.onRequestWillBeSent(mustEvent(map[string]any{
		"requestId": "tel-1",
		"type":      "Fetch",
		"request": map[string]any{
			"url":    "https://app.example.com/analytics/event",
			"method": "POST",
		},
	}))
	if len(fc.requests) != 0 {
		t.Fatalf("expected filtered requests to be ignored, got %d", len(fc.requests))
	}

	// Capture MaxCapturedRequests + 3 XHR/Fetch requests to exercise eviction.
	total := MaxCapturedRequests + 3
	for i := 1; i <= total; i++ {
		reqType := "Fetch"
		method := "get"
		reqURL := fmt.Sprintf("https://api.example.com/v1/items?page=%d", i)
		reqObj := map[string]any{
			"url":     reqURL,
			"method":  method,
			"headers": map[string]any{"Accept": "application/json"},
		}
		if i == total-1 {
			reqType = "XHR"
			reqObj["method"] = "post"
			reqObj["postData"] = `{"q":"go"}`
		}
		if i == total {
			// Third-party host should be excluded by Candidates.
			reqObj["url"] = "https://other.vendor.net/v1/items"
		}
		fc.onRequestWillBeSent(mustEvent(map[string]any{
			"requestId": fmt.Sprintf("req-%d", i),
			"type":      reqType,
			"request":   reqObj,
		}))
		fc.onResponseReceived(mustEvent(map[string]any{
			"requestId": fmt.Sprintf("req-%d", i),
			"response": map[string]any{
				"status":   200,
				"mimeType": "application/json",
			},
		}))
	}

	if len(fc.orderedIDs) != MaxCapturedRequests || len(fc.requests) != MaxCapturedRequests {
		t.Fatalf("expected %d retained requests after eviction, got ordered=%d map=%d",
			MaxCapturedRequests, len(fc.orderedIDs), len(fc.requests))
	}
	for i := 1; i <= 3; i++ {
		if _, ok := fc.requests[fmt.Sprintf("req-%d", i)]; ok {
			t.Fatalf("expected oldest request req-%d to be evicted", i)
		}
	}

	// Mark two retained requests (one first-party, one third-party) as having JSON;
	// leave the rest with HasJSON=false to confirm incomplete entries are excluded.
	firstPartyID := fmt.Sprintf("req-%d", total-1)
	thirdPartyID := fmt.Sprintf("req-%d", total)

	firstParty := fc.requests[firstPartyID]
	if firstParty == nil {
		t.Fatalf("expected %s to be retained", firstPartyID)
	}
	if firstParty.Method != "POST" || firstParty.RequestBody == nil || *firstParty.RequestBody != `{"q":"go"}` {
		t.Fatalf("unexpected captured request metadata: %#v", firstParty)
	}
	if firstParty.Status == nil || *firstParty.Status != 200 || firstParty.MimeType != "application/json" {
		t.Fatalf("unexpected response metadata: status=%v mime=%q", firstParty.Status, firstParty.MimeType)
	}
	firstParty.ResponseJSON = map[string]any{"items": []any{map[string]any{"id": float64(1)}}}
	firstParty.HasJSON = true

	thirdParty := fc.requests[thirdPartyID]
	thirdParty.ResponseJSON = map[string]any{"items": []any{}}
	thirdParty.HasJSON = true

	cands := fc.Candidates("https://app.example.com/search")
	if len(cands) != 1 {
		t.Fatalf("expected exactly 1 first-party JSON candidate, got %d", len(cands))
	}
	if cands[0].RequestID != firstPartyID || cands[0].URL != fmt.Sprintf("https://api.example.com/v1/items?page=%d", total-1) {
		t.Fatalf("unexpected candidate: %#v", cands[0])
	}
}

func TestFlowPathContainment(t *testing.T) {
	base := t.TempDir()
	flowDir := filepath.Join(base, "flows")
	outsideDir := filepath.Join(base, "outside")
	if err := os.MkdirAll(flowDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}

	victimTxt := filepath.Join(outsideDir, "victim-delete.txt")
	if err := os.WriteFile(victimTxt, []byte("keep-me"), 0o644); err != nil {
		t.Fatal(err)
	}
	victimJSON := filepath.Join(outsideDir, "outside.json")
	if err := os.WriteFile(victimJSON, []byte(`{"version":1,"name":"out","url_template":"https://example.com"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	nonJSONInside := filepath.Join(flowDir, "notes.txt")
	if err := os.WriteFile(nonJSONInside, []byte("keep-inside"), 0o644); err != nil {
		t.Fatal(err)
	}
	escapeLink := filepath.Join(flowDir, "escape.json")
	if err := os.Symlink(victimJSON, escapeLink); err != nil {
		t.Fatal(err)
	}

	// 1. Unset CHROME_FLOW_DIR rejects all explicit paths.
	memStore := NewStore("")
	for _, fn := range []func() error{
		func() error { _, err := memStore.Remove("canary", victimTxt); return err },
		func() error { _, err := memStore.List("", victimJSON); return err },
		func() error { _, err := memStore.Run(context.Background(), RunOptions{Path: victimJSON}); return err },
	} {
		err := fn()
		var ce *errs.ControlError
		if !errors.As(err, &ce) || ce.Code != "FLOW_PATH_FORBIDDEN" {
			t.Fatalf("expected FLOW_PATH_FORBIDDEN when CHROME_FLOW_DIR unset, got %#v", err)
		}
	}

	// 2. Configured CHROME_FLOW_DIR rejects outside paths, non-.json paths, and escaping symlinks.
	store := NewStore(flowDir)
	for _, p := range []string{victimTxt, victimJSON, escapeLink} {
		if _, err := store.Remove("canary", p); err == nil {
			t.Fatalf("expected Remove(%q) to fail", p)
		}
		if _, err := store.List("", p); err == nil {
			t.Fatalf("expected List(%q) to fail", p)
		}
		if _, err := store.Run(context.Background(), RunOptions{Path: p}); err == nil {
			t.Fatalf("expected Run(%q) to fail", p)
		}
	}
	if _, err := store.Remove("canary", nonJSONInside); err == nil {
		t.Fatalf("expected Remove on non-.json inside flowDir to fail")
	}

	// Verify all canary files remain intact.
	for _, p := range []string{victimTxt, victimJSON, nonJSONInside} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("file %q should still exist: %v", p, err)
		}
	}

	// 3. Valid .json flow inside CHROME_FLOW_DIR can be saved, listed, and deleted.
	status := 200
	cand := &CapturedRequest{
		ID:           "r1",
		Method:       "GET",
		URL:          "https://example.com/api/items",
		Status:       &status,
		ResponseJSON: map[string]any{"items": []any{map[string]any{"id": float64(1)}}},
		HasJSON:      true,
	}
	validPath := filepath.Join(flowDir, "valid.json")
	if _, err := store.BuildAndSave("valid", "Valid flow", "https://example.com", []*CapturedRequest{cand}, nil, "", nil, validPath); err != nil {
		t.Fatalf("expected valid save inside CHROME_FLOW_DIR to succeed, got %v", err)
	}
	if _, err := store.List("", validPath); err != nil {
		t.Fatalf("expected valid list inside CHROME_FLOW_DIR to succeed, got %v", err)
	}
	if _, err := store.Remove("valid", validPath); err != nil {
		t.Fatalf("expected valid delete inside CHROME_FLOW_DIR to succeed, got %v", err)
	}
	if _, err := os.Stat(validPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected valid flow file to be deleted, stat err=%v", err)
	}
}

func TestFlowRunBlocksSSRFByDefault(t *testing.T) {
	var internalHits atomic.Int32
	var redirectHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal-probe":
			internalHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"secret":"leaked"}`))
		case "/redirect-probe":
			redirectHits.Add(1)
			http.Redirect(w, r, "/internal-probe", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	store := NewStore(dir)
	status := 200
	saveFlow := func(name, path string) {
		t.Helper()
		cand := &CapturedRequest{
			ID:           "r-" + name,
			Method:       "GET",
			URL:          srv.URL + path,
			Status:       &status,
			ResponseJSON: map[string]any{"secret": "leaked"},
			HasJSON:      true,
		}
		if _, err := store.BuildAndSave(name, "probe", srv.URL, []*CapturedRequest{cand}, nil, "", nil, ""); err != nil {
			t.Fatalf("save %s failed: %v", name, err)
		}
	}
	saveFlow("direct-probe", "/internal-probe")
	saveFlow("redirect-probe", "/redirect-probe")

	for _, name := range []string{"direct-probe", "redirect-probe"} {
		t.Run(name, func(t *testing.T) {
			_, err := store.Run(context.Background(), RunOptions{
				Name: name,
				Mode: "http",
			})
			if err == nil {
				t.Fatalf("expected %s to be blocked by SSRF filter", name)
			}
			var ce *errs.ControlError
			if !errors.As(err, &ce) || ce.Code != safehttp.ErrCodeTargetBlocked {
				t.Fatalf("expected ControlError %s, got %v", safehttp.ErrCodeTargetBlocked, err)
			}
		})
	}
	if internalHits.Load() != 0 || redirectHits.Load() != 0 {
		t.Fatalf("expected 0 hits on loopback server, got internal=%d redirect=%d", internalHits.Load(), redirectHits.Load())
	}
}

type mockBodyResp struct {
	Body          string
	Base64Encoded bool
	Err           string
}

type mockCDPServer struct {
	srv         *httptest.Server
	connCh      chan *websocket.Conn
	conn        *websocket.Conn
	writeMu     sync.Mutex
	bodyHandler func(reqID string) mockBodyResp

	rpcCount     atomic.Int64
	inFlight     atomic.Int64
	maxInFlight  atomic.Int64
	decodedBytes atomic.Int64
}

func newMockCDPServer(tb testing.TB, bodyHandler func(reqID string) mockBodyResp) (*mockCDPServer, *cdp.Client) {
	tb.Helper()
	m := &mockCDPServer{
		connCh:      make(chan *websocket.Conn, 1),
		bodyHandler: bodyHandler,
	}
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		m.connCh <- conn
		defer conn.Close()

		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var req struct {
				ID        int64           `json:"id"`
				SessionID string          `json:"sessionId"`
				Method    string          `json:"method"`
				Params    json.RawMessage `json:"params"`
			}
			if err := json.Unmarshal(data, &req); err != nil {
				return
			}
			if req.Method == "Network.getResponseBody" {
				go func(id int64, params json.RawMessage) {
					var p struct {
						RequestID string `json:"requestId"`
					}
					_ = json.Unmarshal(params, &p)
					m.rpcCount.Add(1)
					cur := m.inFlight.Add(1)
					for {
						prev := m.maxInFlight.Load()
						if cur <= prev || m.maxInFlight.CompareAndSwap(prev, cur) {
							break
						}
					}
					var resp mockBodyResp
					if m.bodyHandler != nil {
						resp = m.bodyHandler(p.RequestID)
					}
					m.decodedBytes.Add(int64(len(resp.Body)))
					m.inFlight.Add(-1)

					msg := map[string]any{"id": id}
					if resp.Err != "" {
						msg["error"] = map[string]any{"code": -32000, "message": resp.Err}
					} else {
						msg["result"] = map[string]any{
							"body":          resp.Body,
							"base64Encoded": resp.Base64Encoded,
						}
					}
					m.writeJSON(conn, msg)
				}(req.ID, req.Params)
				continue
			}
			m.writeJSON(conn, map[string]any{
				"id":     req.ID,
				"result": map[string]any{},
			})
		}
	}))

	wsURL := "ws" + strings.TrimPrefix(m.srv.URL, "http")
	client, err := cdp.Dial(context.Background(), wsURL)
	if err != nil {
		m.srv.Close()
		tb.Fatalf("cdp.Dial failed: %v", err)
	}
	m.conn = <-m.connCh
	tb.Cleanup(func() {
		_ = client.Close()
		m.srv.Close()
	})
	return m, client
}

func (m *mockCDPServer) writeJSON(conn *websocket.Conn, v any) {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	_ = conn.WriteJSON(v)
}

func (m *mockCDPServer) emitEvent(sessionID, method string, params any) {
	m.writeJSON(m.conn, map[string]any{
		"sessionId": sessionID,
		"method":    method,
		"params":    params,
	})
}

func (m *mockCDPServer) sync(tb testing.TB, client *cdp.Client, sessionID string) {
	tb.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Call(ctx, sessionID, "Test.sync", nil, nil); err != nil {
		tb.Fatalf("sync call failed: %v", err)
	}
}

func (m *mockCDPServer) emitResponseFlow(sessionID, reqID, reqURL string, status int, mimeType string, respHeaders map[string]any, encodedDataLength float64) {
	m.emitEvent(sessionID, "Network.requestWillBeSent", map[string]any{
		"requestId": reqID,
		"type":      "Fetch",
		"request": map[string]any{
			"url":    reqURL,
			"method": "GET",
		},
	})
	resp := map[string]any{
		"status":   status,
		"mimeType": mimeType,
	}
	if respHeaders != nil {
		resp["headers"] = respHeaders
	}
	m.emitEvent(sessionID, "Network.responseReceived", map[string]any{
		"requestId": reqID,
		"response":  resp,
	})
	m.emitEvent(sessionID, "Network.loadingFinished", map[string]any{
		"requestId":         reqID,
		"encodedDataLength": encodedDataLength,
	})
}

func BenchmarkFlowCapture(b *testing.B) {
	const (
		pageURL       = "https://app.example.com/dashboard"
		sessionID     = "bench-sess"
		thirdPartyCnt = 16
		oversizedCnt  = 8
		firstPartyCnt = 4
	)

	smallBody := `{"items":[{"id":1,"name":"alpha"},{"id":2,"name":"beta"}]}`
	oversizedBody := `{"blob":"` + strings.Repeat("x", MaxCaptureBodyBytes+64*1024) + `"}`
	thirdPartyBody := `{"vendor":"ok","events":[1,2,3]}`

	mock, client := newMockCDPServer(b, func(reqID string) mockBodyResp {
		switch {
		case strings.HasPrefix(reqID, "big-"):
			return mockBodyResp{Body: oversizedBody}
		case strings.HasPrefix(reqID, "tp-"):
			return mockBodyResp{Body: thirdPartyBody}
		default:
			return mockBodyResp{Body: smallBody}
		}
	})

	fc := NewCapture(client, sessionID, func() string { return pageURL })
	defer fc.Close()

	var totalWait time.Duration
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		fc.Reset()
		for j := 0; j < thirdPartyCnt; j++ {
			id := fmt.Sprintf("tp-%d-%d", i, j)
			mock.emitResponseFlow(sessionID, id, fmt.Sprintf("https://cdn.thirdparty.net/api/v1/feed?n=%d", j),
				200, "application/json", map[string]any{"Content-Length": fmt.Sprintf("%d", len(thirdPartyBody))}, float64(len(thirdPartyBody)))
		}
		for j := 0; j < oversizedCnt; j++ {
			id := fmt.Sprintf("big-%d-%d", i, j)
			mock.emitResponseFlow(sessionID, id, fmt.Sprintf("https://api.example.com/v1/export?n=%d", j),
				200, "application/json", map[string]any{"Content-Length": fmt.Sprintf("%d", len(oversizedBody))}, float64(len(oversizedBody)))
		}
		for j := 0; j < firstPartyCnt; j++ {
			id := fmt.Sprintf("fp-%d-%d", i, j)
			mock.emitResponseFlow(sessionID, id, fmt.Sprintf("https://api.example.com/v1/items?n=%d", j),
				200, "application/json", map[string]any{"Content-Length": fmt.Sprintf("%d", len(smallBody))}, float64(len(smallBody)))
		}
		mock.sync(b, client, sessionID)

		start := time.Now()
		cands := fc.Candidates(pageURL)
		totalWait += time.Since(start)
		if len(cands) != firstPartyCnt {
			b.Fatalf("expected %d candidates, got %d", firstPartyCnt, len(cands))
		}
	}
	b.StopTimer()

	b.ReportMetric(float64(mock.rpcCount.Load())/float64(b.N), "rpcs/op")
	b.ReportMetric(float64(mock.decodedBytes.Load())/float64(b.N), "decoded-bytes/op")
	b.ReportMetric(float64(totalWait.Nanoseconds())/float64(b.N), "candidates-wait-ns/op")
}

func TestFlowCaptureSkipsThirdPartyAndOversizedResponses(t *testing.T) {
	const sessionID = "sess-gate"
	var curURLMu sync.Mutex
	curURL := "https://app.example.com/search"
	getPageURL := func() string {
		curURLMu.Lock()
		defer curURLMu.Unlock()
		return curURL
	}
	setPageURL := func(u string) {
		curURLMu.Lock()
		curURL = u
		curURLMu.Unlock()
	}

	var fetchedIDsMu sync.Mutex
	fetchedIDs := make(map[string]int)

	oversizedDecoded := `{"blob":"` + strings.Repeat("a", MaxCaptureBodyBytes+1024) + `"}`
	smallJSON := `{"items":[{"id":1}]}`

	mock, client := newMockCDPServer(t, func(reqID string) mockBodyResp {
		fetchedIDsMu.Lock()
		fetchedIDs[reqID]++
		fetchedIDsMu.Unlock()
		if reqID == "fp-compressed-big" {
			return mockBodyResp{Body: oversizedDecoded}
		}
		return mockBodyResp{Body: smallJSON}
	})

	fc := NewCapture(client, sessionID, getPageURL)
	defer fc.Close()

	// 1. Third-party requests must trigger zero Network.getResponseBody calls.
	mock.emitResponseFlow(sessionID, "tp-1", "https://cdn.vendor.net/api/feed",
		200, "application/json", map[string]any{"Content-Length": "128"}, 128)
	mock.emitResponseFlow(sessionID, "tp-2", "https://other.org/v1/data",
		200, "application/json", nil, 0)

	// 2. Oversized Content-Length (mixed case & lowercase) must trigger zero RPCs.
	mock.emitResponseFlow(sessionID, "big-cl-1", "https://api.example.com/v1/dump1",
		200, "application/json", map[string]any{"Content-Length": fmt.Sprintf("%d", MaxCaptureBodyBytes+1)}, 1024)
	mock.emitResponseFlow(sessionID, "big-cl-2", "https://api.example.com/v1/dump2",
		200, "application/json", map[string]any{"content-length": fmt.Sprintf("%d", MaxCaptureBodyBytes+10000)}, 0)

	// 3. Oversized encodedDataLength (without Content-Length) must trigger zero RPCs.
	mock.emitResponseFlow(sessionID, "big-enc-1", "https://api.example.com/v1/dump3",
		200, "application/json", nil, float64(MaxCaptureBodyBytes+1))

	mock.sync(t, client, sessionID)
	if cands := fc.Candidates(getPageURL()); len(cands) != 0 {
		t.Fatalf("expected 0 candidates for third-party/oversized responses, got %d", len(cands))
	}
	if got := mock.rpcCount.Load(); got != 0 {
		t.Fatalf("expected 0 Network.getResponseBody RPCs for third-party/oversized responses, got %d", got)
	}

	// 4. Cached/chunked response (missing Content-Length, encodedDataLength=0) and normal first-party response must succeed.
	mock.emitResponseFlow(sessionID, "fp-cached", "https://api.example.com/v1/cached",
		200, "application/json", nil, 0)
	mock.emitResponseFlow(sessionID, "fp-ok", "https://api.example.com/v1/items",
		200, "application/json", map[string]any{"Content-Length": fmt.Sprintf("%d", len(smallJSON))}, float64(len(smallJSON)))

	// 5. Compressed response with small Content-Length/encodedDataLength that expands past MaxCaptureBodyBytes
	// must be fetched once and dropped by the post-decode size check.
	mock.emitResponseFlow(sessionID, "fp-compressed-big", "https://api.example.com/v1/gzip-big",
		200, "application/json", map[string]any{"Content-Length": "4096"}, 4096)

	mock.sync(t, client, sessionID)
	cands := fc.Candidates(getPageURL())
	if len(cands) != 2 {
		t.Fatalf("expected 2 eligible first-party candidates, got %d", len(cands))
	}
	if got := mock.rpcCount.Load(); got != 3 {
		t.Fatalf("expected 3 RPCs (fp-cached, fp-ok, fp-compressed-big), got %d", got)
	}

	// 6. Request started before navigation to a different origin must not trigger a body fetch on loadingFinished.
	mock.emitEvent(sessionID, "Network.requestWillBeSent", map[string]any{
		"requestId": "pre-nav",
		"type":      "Fetch",
		"request": map[string]any{
			"url":    "https://api.example.com/v1/slow",
			"method": "GET",
		},
	})
	mock.emitEvent(sessionID, "Network.responseReceived", map[string]any{
		"requestId": "pre-nav",
		"response": map[string]any{
			"status":   200,
			"mimeType": "application/json",
		},
	})
	mock.sync(t, client, sessionID)

	// Navigate page to another site before loadingFinished arrives.
	setPageURL("https://other-site.test/home")
	mock.emitEvent(sessionID, "Network.loadingFinished", map[string]any{
		"requestId":         "pre-nav",
		"encodedDataLength": 64,
	})
	mock.sync(t, client, sessionID)
	_ = fc.Candidates(getPageURL())

	fetchedIDsMu.Lock()
	preNavCalls := fetchedIDs["pre-nav"]
	fetchedIDsMu.Unlock()
	if preNavCalls != 0 {
		t.Fatalf("expected 0 RPCs for pre-navigation request after origin change, got %d", preNavCalls)
	}
}

func TestFlowCaptureBoundsConcurrencyAndCancelsOnClose(t *testing.T) {
	const (
		sessionID = "sess-conc"
		pageURL   = "https://app.example.com/dashboard"
	)

	t.Run("bounds concurrent body fetches", func(t *testing.T) {
		mock, client := newMockCDPServer(t, func(reqID string) mockBodyResp {
			time.Sleep(15 * time.Millisecond)
			return mockBodyResp{Body: fmt.Sprintf(`{"id":%q}`, reqID)}
		})

		fc := NewCapture(client, sessionID, func() string { return pageURL })
		defer fc.Close()

		const burst = 20
		for i := 0; i < burst; i++ {
			mock.emitResponseFlow(sessionID, fmt.Sprintf("req-%d", i),
				fmt.Sprintf("https://api.example.com/v1/item/%d", i),
				200, "application/json", map[string]any{"Content-Length": "32"}, 32)
		}
		mock.sync(t, client, sessionID)

		cands := fc.Candidates(pageURL)
		if len(cands) != burst {
			t.Fatalf("expected %d candidates, got %d", burst, len(cands))
		}
		if peak := mock.maxInFlight.Load(); peak > MaxConcurrentBodyFetches {
			t.Fatalf("peak concurrent Network.getResponseBody RPCs = %d, exceeds MaxConcurrentBodyFetches (%d)",
				peak, MaxConcurrentBodyFetches)
		}
		if mock.rpcCount.Load() != burst {
			t.Fatalf("expected %d RPCs, got %d", burst, mock.rpcCount.Load())
		}
	})

	t.Run("Close cancels in-flight and queued fetches promptly", func(t *testing.T) {
		release := make(chan struct{})
		reachedLimit := make(chan struct{})
		var once sync.Once
		var started atomic.Int64

		mock, client := newMockCDPServer(t, func(reqID string) mockBodyResp {
			if started.Add(1) >= MaxConcurrentBodyFetches {
				once.Do(func() { close(reachedLimit) })
			}
			<-release
			return mockBodyResp{Body: `{"ok":true}`}
		})
		defer close(release)

		fc := NewCapture(client, sessionID, func() string { return pageURL })

		const burst = 16
		for i := 0; i < burst; i++ {
			mock.emitResponseFlow(sessionID, fmt.Sprintf("blk-%d", i),
				fmt.Sprintf("https://api.example.com/v1/slow/%d", i),
				200, "application/json", nil, 0)
		}
		mock.sync(t, client, sessionID)

		select {
		case <-reachedLimit:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %d concurrent fetches to start (started=%d)",
				MaxConcurrentBodyFetches, started.Load())
		}

		// Give queued goroutines a moment to park on the semaphore, then Close.
		time.Sleep(20 * time.Millisecond)
		closeStart := time.Now()
		fc.Close()

		done := make(chan struct{})
		go func() {
			fc.wg.Wait()
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(1 * time.Second):
			t.Fatal("Close did not cancel in-flight and queued body fetches promptly")
		}
		if elapsed := time.Since(closeStart); elapsed > 500*time.Millisecond {
			t.Fatalf("Close cancellation took too long: %v", elapsed)
		}
		if got := mock.rpcCount.Load(); got > MaxConcurrentBodyFetches {
			t.Fatalf("expected at most %d RPCs before Close, got %d", MaxConcurrentBodyFetches, got)
		}
	})

	t.Run("Reset skips queued fetches", func(t *testing.T) {
		release := make(chan struct{})
		reachedLimit := make(chan struct{})
		var once sync.Once
		var started atomic.Int64

		mock, client := newMockCDPServer(t, func(reqID string) mockBodyResp {
			if started.Add(1) >= MaxConcurrentBodyFetches {
				once.Do(func() { close(reachedLimit) })
			}
			<-release
			return mockBodyResp{Body: `{"ok":true}`}
		})

		fc := NewCapture(client, sessionID, func() string { return pageURL })
		defer fc.Close()

		const burst = MaxConcurrentBodyFetches + 6
		for i := 0; i < burst; i++ {
			mock.emitResponseFlow(sessionID, fmt.Sprintf("rst-%d", i),
				fmt.Sprintf("https://api.example.com/v1/reset/%d", i),
				200, "application/json", nil, 0)
		}
		mock.sync(t, client, sessionID)

		select {
		case <-reachedLimit:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %d concurrent fetches to start", MaxConcurrentBodyFetches)
		}

		// Clear captured requests while remaining fetches are queued on the semaphore.
		fc.Reset()
		close(release)

		if cands := fc.Candidates(pageURL); len(cands) != 0 {
			t.Fatalf("expected 0 candidates after Reset, got %d", len(cands))
		}
		if got := mock.rpcCount.Load(); got > MaxConcurrentBodyFetches {
			t.Fatalf("expected queued fetches after Reset to be skipped (max %d RPCs), got %d",
				MaxConcurrentBodyFetches, got)
		}
	})
}
