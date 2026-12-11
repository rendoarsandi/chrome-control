package browser

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rendoarsandi/chrome-control/internal/config"
	"github.com/rendoarsandi/chrome-control/internal/errs"
)

// matchCDPURLPattern implements Chromium's CDP Fetch.RequestPattern urlPattern
// wildcard semantics: '*' matches 0 or more of any character, '?' matches any
// single character, and '\' escapes the next character.
func matchCDPURLPattern(pattern, target string) bool {
	if pattern == "" {
		return true
	}
	// Tokenize pattern into wildcards and escaped/literal bytes.
	type tok struct {
		kind byte // '*', '?', or 'L' (literal)
		ch   byte
	}
	var toks []tok
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '\\':
			if i+1 < len(pattern) {
				i++
				toks = append(toks, tok{kind: 'L', ch: pattern[i]})
			} else {
				toks = append(toks, tok{kind: 'L', ch: '\\'})
			}
		case '*':
			toks = append(toks, tok{kind: '*'})
		case '?':
			toks = append(toks, tok{kind: '?'})
		default:
			toks = append(toks, tok{kind: 'L', ch: pattern[i]})
		}
	}

	// Standard two-pointer wildcard matching.
	ti, pi := 0, 0
	starIdx, matchIdx := -1, 0
	for ti < len(target) {
		if pi < len(toks) && (toks[pi].kind == '?' || (toks[pi].kind == 'L' && toks[pi].ch == target[ti])) {
			ti++
			pi++
		} else if pi < len(toks) && toks[pi].kind == '*' {
			starIdx = pi
			matchIdx = ti
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			ti = matchIdx
		} else {
			return false
		}
	}
	for pi < len(toks) && toks[pi].kind == '*' {
		pi++
	}
	return pi == len(toks)
}

func TestGlobToCDPURLPatternAndSuperset(t *testing.T) {
	translationCases := []struct {
		glob string
		want string
	}{
		{glob: "**/api/v1/service-00/items/*", want: "*/api/v1/service-00/items/*"},
		{glob: "*", want: "*"},
		{glob: "**", want: "*"},
		{glob: "***", want: "*"},
		{glob: "https://example.com/a?b=1&c=*", want: "https://example.com/a?b=1&c=*"},
		{glob: `https://example.com/a\b`, want: `https://example.com/a\\b`},
		{glob: `https://example.com/a\*b`, want: `https://example.com/a\\*b`},
		{glob: `https://example.com/a\?b`, want: `https://example.com/a\\?b`},
		{glob: `https://example.com/a\\b`, want: `https://example.com/a\\\\b`},
		{glob: `https://example.com/a.b+c(d)[e]{f}^g$h|i`, want: `https://example.com/a.b+c(d)[e]{f}^g$h|i`},
	}
	for _, tc := range translationCases {
		if got := globToCDPURLPattern(tc.glob); got != tc.want {
			t.Errorf("globToCDPURLPattern(%q) = %q, want %q", tc.glob, got, tc.want)
		}
	}

	patterns := []string{
		"**/api/v1/service-00/items/*",
		"**/api/v1/service-00/items/**",
		"*://example.com/users/*/profile",
		"**://example.com/users/?/profile",
		"https://example.com/a.b+c(d)[e]{f}^g$h|i",
		`https://example.com/path\with\slashes/*`,
		`https://example.com/escaped\*star`,
		`https://example.com/escaped\?q`,
		"*",
		"**",
		"***",
		"**/static/*.js",
		"https://api.example.com/v?/items/*",
	}
	urls := []string{
		"https://app.example.com/api/v1/service-00/items/123",
		"https://app.example.com/api/v1/service-00/items/123/details",
		"https://app.example.com/api/v1/service-01/items/123",
		"https://example.com/users/alice/profile",
		"https://example.com/users/a/profile",
		"https://example.com/users/a/b/profile",
		"https://example.com/a.b+c(d)[e]{f}^g$h|i",
		"https://example.com/axb+c(d)[e]{f}^g$h|i",
		`https://example.com/path\with\slashes/file.txt`,
		`https://example.com/path\with\slashes/dir/file.txt`,
		`https://example.com/escaped\abcstar`,
		`https://example.com/escaped\xq`,
		"https://cdn.example.com/static/app.js",
		"https://cdn.example.com/static/nested/app.js",
		"https://api.example.com/v1/items/42",
		"https://api.example.com/v10/items/42",
		"http://localhost:8080/index.html",
	}

	for _, pat := range patterns {
		re, err := compileURLGlob(pat)
		if err != nil {
			t.Fatalf("compileURLGlob(%q) error: %v", pat, err)
		}
		cdpPat := globToCDPURLPattern(pat)
		for _, u := range urls {
			orig := matchURLGlob(pat, u)
			precompiled := re.MatchString(u)
			if orig != precompiled {
				t.Errorf("pattern %q on %q: matchURLGlob=%v != precompiled=%v", pat, u, orig, precompiled)
			}
			cdpMatch := matchCDPURLPattern(cdpPat, u)
			if orig && !cdpMatch {
				t.Errorf("CDP pattern %q (from %q) under-matched URL %q (matchURLGlob=true, cdp=false)", cdpPat, pat, u)
			}
		}
	}
}

func TestBuildFetchPatterns(t *testing.T) {
	routes := []RouteEntry{
		{Pattern: "**/api/v1/items/*"},
		{Pattern: "*/api/v1/items/*"}, // translates to same CDP pattern
		{Pattern: "**/static/*.css"},
	}
	got := buildFetchPatterns(routes)
	want := []map[string]any{
		{"urlPattern": "*/api/v1/items/*"},
		{"urlPattern": "*/static/*.css"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildFetchPatterns = %#v, want %#v", got, want)
	}

	// Collapses to single "*" when any route translates to "*".
	routesWithWildcard := append(routes, RouteEntry{Pattern: "**"})
	gotWild := buildFetchPatterns(routesWithWildcard)
	wantWild := []map[string]any{{"urlPattern": "*"}}
	if !reflect.DeepEqual(gotWild, wantWild) {
		t.Fatalf("buildFetchPatterns(with **) = %#v, want %#v", gotWild, wantWild)
	}
}

func TestRouteEntryJSONSerialization(t *testing.T) {
	re, err := compileURLGlob("**/api/*")
	if err != nil {
		t.Fatalf("compileURLGlob: %v", err)
	}
	entry := RouteEntry{
		Pattern:     "**/api/*",
		RouteAction: "fulfill",
		Status:      200,
		ContentType: "application/json",
		Body:        `{"ok":true}`,
		BodyBytes:   11,
		Headers:     map[string]string{"x-test": "1"},
		compiled:    re,
	}
	b, err := json.Marshal(entry)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	wantKeys := map[string]bool{
		"pattern":      true,
		"route_action": true,
		"status":       true,
		"content_type": true,
		"body_bytes":   true,
		"headers":      true,
	}
	if len(m) != len(wantKeys) {
		t.Fatalf("unexpected JSON keys: got %#v, want keys %#v", m, wantKeys)
	}
	for k := range wantKeys {
		if _, ok := m[k]; !ok {
			t.Fatalf("missing expected JSON key %q in %#v", k, m)
		}
	}
}

type recordedFetchCall struct {
	Method string
	Params map[string]any
}

type mockRouteCDP struct {
	server *httptest.Server

	mu              sync.Mutex
	conn            *websocket.Conn
	writeMu         sync.Mutex
	fetchCalls      []recordedFetchCall
	activePatterns  []string
	fetchEnabled    bool
	failFetchEnable bool
	pausedResponses chan recordedFetchCall
}

func newMockRouteCDP(t *testing.T) *mockRouteCDP {
	t.Helper()
	m := &mockRouteCDP{
		pausedResponses: make(chan recordedFetchCall, 64),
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
			case "Target.getTargets":
				resp["result"] = map[string]any{
					"targetInfos": []map[string]any{
						{"targetId": "T1", "type": "page", "title": "RouteTest", "url": "https://example.test/"},
					},
				}
			case "Target.attachToTarget":
				resp["result"] = map[string]any{"sessionId": "S_T1"}
			case "Page.getFrameTree":
				resp["result"] = map[string]any{
					"frameTree": map[string]any{
						"frame": map[string]any{"id": "F_0", "url": "https://example.test/"},
					},
				}
			case "Fetch.enable":
				m.mu.Lock()
				fail := m.failFetchEnable
				if !fail {
					m.fetchCalls = append(m.fetchCalls, recordedFetchCall{Method: req.Method, Params: req.Params})
					m.fetchEnabled = true
					m.activePatterns = nil
					if rawPats, ok := req.Params["patterns"].([]any); ok {
						for _, rp := range rawPats {
							if pm, ok := rp.(map[string]any); ok {
								if up, ok := pm["urlPattern"].(string); ok {
									m.activePatterns = append(m.activePatterns, up)
								}
							}
						}
					}
				}
				m.mu.Unlock()
				if fail {
					resp["error"] = map[string]any{"code": -32000, "message": "Fetch.enable failed"}
				} else {
					resp["result"] = map[string]any{}
				}
			case "Fetch.disable":
				m.mu.Lock()
				m.fetchCalls = append(m.fetchCalls, recordedFetchCall{Method: req.Method, Params: req.Params})
				m.fetchEnabled = false
				m.activePatterns = nil
				m.mu.Unlock()
				resp["result"] = map[string]any{}
			case "Fetch.fulfillRequest", "Fetch.continueRequest", "Fetch.failRequest":
				m.pausedResponses <- recordedFetchCall{Method: req.Method, Params: req.Params}
				resp["result"] = map[string]any{}
			default:
				resp["result"] = map[string]any{}
			}

			m.writeMu.Lock()
			_ = conn.WriteJSON(resp)
			m.writeMu.Unlock()
		}
	})

	m.server = httptest.NewServer(mux)
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockRouteCDP) sendRequestPaused(t *testing.T, requestID, url string) {
	t.Helper()
	m.mu.Lock()
	conn := m.conn
	m.mu.Unlock()
	if conn == nil {
		t.Fatal("mock CDP websocket not connected")
	}
	ev := map[string]any{
		"sessionId": "S_T1",
		"method":    "Fetch.requestPaused",
		"params": map[string]any{
			"requestId": requestID,
			"request": map[string]any{
				"url":     url,
				"headers": map[string]string{},
			},
		},
	}
	m.writeMu.Lock()
	err := conn.WriteJSON(ev)
	m.writeMu.Unlock()
	if err != nil {
		t.Fatalf("WriteJSON Fetch.requestPaused: %v", err)
	}
}

func (m *mockRouteCDP) waitPausedResponse(t *testing.T) recordedFetchCall {
	t.Helper()
	select {
	case c := <-m.pausedResponses:
		return c
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Fetch response to requestPaused")
		return recordedFetchCall{}
	}
}

func (m *mockRouteCDP) wouldPause(url string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.fetchEnabled {
		return false
	}
	if len(m.activePatterns) == 0 {
		return true
	}
	for _, pat := range m.activePatterns {
		if matchCDPURLPattern(pat, url) {
			return true
		}
	}
	return false
}

func (m *mockRouteCDP) popFetchCalls() []recordedFetchCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := append([]recordedFetchCall(nil), m.fetchCalls...)
	m.fetchCalls = nil
	return out
}

func newTestBrowserController(t *testing.T, mock *mockRouteCDP) *BrowserController {
	t.Helper()
	cfg := config.Config{
		Endpoint:       mock.server.URL,
		ActionTimeout:  5000,
		RequestTimeout: 10000,
		SnapshotFormat: "json",
	}
	bc := NewController(cfg, Options{})
	t.Cleanup(func() { bc.Disconnect() })
	if _, err := bc.Connect(context.Background()); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	return bc
}

func TestRouteScopedFetchEnableAndLifecycle(t *testing.T) {
	mock := newMockRouteCDP(t)
	bc := newTestBrowserController(t, mock)
	ctx := context.Background()

	// 1. Add narrow route -> Fetch.enable uses scoped pattern instead of "*".
	if _, err := bc.Route(ctx, RouteArgs{
		Operation: "add",
		Pattern:   "**/api/v1/service-00/items/*",
		Body:      `{"ok":true}`,
	}); err != nil {
		t.Fatalf("Route add 1 failed: %v", err)
	}
	calls := mock.popFetchCalls()
	if len(calls) != 1 || calls[0].Method != "Fetch.enable" {
		t.Fatalf("expected 1 Fetch.enable call, got %#v", calls)
	}
	gotJSON, _ := json.Marshal(calls[0].Params)
	wantJSON := `{"patterns":[{"urlPattern":"*/api/v1/service-00/items/*"}]}`
	if string(gotJSON) != wantJSON {
		t.Fatalf("Fetch.enable params = %s, want %s", string(gotJSON), wantJSON)
	}

	// Simulate 200-URL page load against Chrome's active Fetch.enable patterns:
	// only the 1 matching URL should pause; 199 unmatched assets bypass Fetch completely.
	pausedCount := 0
	for i := 0; i < 200; i++ {
		var u string
		if i == 42 {
			u = "https://app.example.com/api/v1/service-00/items/99"
		} else {
			u = fmt.Sprintf("https://cdn.example.com/assets/chunk-%03d.js", i)
		}
		if mock.wouldPause(u) {
			pausedCount++
		}
	}
	if pausedCount != 1 {
		t.Fatalf("expected only 1 paused URL out of 200, got %d", pausedCount)
	}

	// 2. Add a second route -> Fetch.enable updated with both deduplicated patterns.
	if _, err := bc.Route(ctx, RouteArgs{
		Operation: "add",
		Pattern:   "**/static/*.css",
		Body:      "body{}",
	}); err != nil {
		t.Fatalf("Route add 2 failed: %v", err)
	}
	calls = mock.popFetchCalls()
	if len(calls) != 1 || calls[0].Method != "Fetch.enable" {
		t.Fatalf("expected 1 Fetch.enable call on add 2, got %#v", calls)
	}
	gotJSON, _ = json.Marshal(calls[0].Params)
	wantJSON = `{"patterns":[{"urlPattern":"*/api/v1/service-00/items/*"},{"urlPattern":"*/static/*.css"}]}`
	if string(gotJSON) != wantJSON {
		t.Fatalf("Fetch.enable params after add 2 = %s, want %s", string(gotJSON), wantJSON)
	}

	// 3. Add a route whose CDP pattern duplicates an existing one -> deduplicated.
	if _, err := bc.Route(ctx, RouteArgs{
		Operation: "add",
		Pattern:   "*/api/v1/service-00/items/*",
		Body:      `{"dup":true}`,
	}); err != nil {
		t.Fatalf("Route add 3 failed: %v", err)
	}
	calls = mock.popFetchCalls()
	if len(calls) != 1 || calls[0].Method != "Fetch.enable" {
		t.Fatalf("expected 1 Fetch.enable call on add 3, got %#v", calls)
	}
	gotJSON, _ = json.Marshal(calls[0].Params)
	if string(gotJSON) != wantJSON {
		t.Fatalf("Fetch.enable params after duplicate CDP pattern = %s, want %s", string(gotJSON), wantJSON)
	}

	// 4. Add catch-all route "**" -> collapses Fetch.enable to single "*".
	if _, err := bc.Route(ctx, RouteArgs{
		Operation: "add",
		Pattern:   "**",
		Body:      "catchall",
	}); err != nil {
		t.Fatalf("Route add catchall failed: %v", err)
	}
	calls = mock.popFetchCalls()
	gotJSON, _ = json.Marshal(calls[0].Params)
	if string(gotJSON) != `{"patterns":[{"urlPattern":"*"}]}` {
		t.Fatalf("Fetch.enable params after ** = %s, want single *", string(gotJSON))
	}

	// 5. Remove "**" -> narrows Fetch.enable back to the remaining specific patterns.
	if _, err := bc.Route(ctx, RouteArgs{Operation: "remove", Pattern: "**"}); err != nil {
		t.Fatalf("Route remove ** failed: %v", err)
	}
	calls = mock.popFetchCalls()
	if len(calls) != 1 || calls[0].Method != "Fetch.enable" {
		t.Fatalf("expected Fetch.enable on remove **, got %#v", calls)
	}
	gotJSON, _ = json.Marshal(calls[0].Params)
	if string(gotJSON) != wantJSON {
		t.Fatalf("Fetch.enable params after remove ** = %s, want %s", string(gotJSON), wantJSON)
	}

	// 6. Remove remaining routes until only one remains -> narrows to that pattern.
	if _, err := bc.Route(ctx, RouteArgs{Operation: "remove", Pattern: "**/api/v1/service-00/items/*"}); err != nil {
		t.Fatalf("Route remove 1 failed: %v", err)
	}
	_ = mock.popFetchCalls()
	if _, err := bc.Route(ctx, RouteArgs{Operation: "remove", Pattern: "*/api/v1/service-00/items/*"}); err != nil {
		t.Fatalf("Route remove 2 failed: %v", err)
	}
	calls = mock.popFetchCalls()
	if len(calls) != 1 || calls[0].Method != "Fetch.enable" {
		t.Fatalf("expected Fetch.enable on remove 2, got %#v", calls)
	}
	gotJSON, _ = json.Marshal(calls[0].Params)
	if string(gotJSON) != `{"patterns":[{"urlPattern":"*/static/*.css"}]}` {
		t.Fatalf("Fetch.enable params after narrowing = %s", string(gotJSON))
	}

	// 7. Remove last route -> calls Fetch.disable.
	if _, err := bc.Route(ctx, RouteArgs{Operation: "remove", Pattern: "**/static/*.css"}); err != nil {
		t.Fatalf("Route remove last failed: %v", err)
	}
	calls = mock.popFetchCalls()
	if len(calls) != 1 || calls[0].Method != "Fetch.disable" {
		t.Fatalf("expected Fetch.disable on last route remove, got %#v", calls)
	}
}

func TestRouteFetchEnableFailureAtomic(t *testing.T) {
	mock := newMockRouteCDP(t)
	bc := newTestBrowserController(t, mock)
	ctx := context.Background()

	// Fail Fetch.enable on first add -> no ghost route left behind.
	mock.mu.Lock()
	mock.failFetchEnable = true
	mock.mu.Unlock()

	if _, err := bc.Route(ctx, RouteArgs{Operation: "add", Pattern: "**/api/*", Body: "x"}); err == nil {
		t.Fatal("expected error when Fetch.enable fails")
	}
	listed, err := bc.Route(ctx, RouteArgs{Operation: "list"})
	if err != nil {
		t.Fatalf("Route list failed: %v", err)
	}
	if routes, ok := listed["routes"].([]RouteEntry); !ok || len(routes) != 0 {
		t.Fatalf("expected 0 routes after failed Fetch.enable, got %#v", listed["routes"])
	}

	// Succeed adding first route, then fail adding second route.
	mock.mu.Lock()
	mock.failFetchEnable = false
	mock.mu.Unlock()
	if _, err := bc.Route(ctx, RouteArgs{Operation: "add", Pattern: "**/api/one", Body: "1"}); err != nil {
		t.Fatalf("Route add 1 failed: %v", err)
	}
	mock.mu.Lock()
	mock.failFetchEnable = true
	mock.mu.Unlock()
	if _, err := bc.Route(ctx, RouteArgs{Operation: "add", Pattern: "**/api/two", Body: "2"}); err == nil {
		t.Fatal("expected error when Fetch.enable fails on 2nd add")
	}
	listed, err = bc.Route(ctx, RouteArgs{Operation: "list"})
	if err != nil {
		t.Fatalf("Route list failed: %v", err)
	}
	routes := listed["routes"].([]RouteEntry)
	if len(routes) != 1 || routes[0].Pattern != "**/api/one" {
		t.Fatalf("expected only first route to remain, got %#v", routes)
	}
}

func TestRouteErrorCodesAndLimit(t *testing.T) {
	mock := newMockRouteCDP(t)
	bc := newTestBrowserController(t, mock)
	ctx := context.Background()

	_, err := bc.Route(ctx, RouteArgs{Operation: "add", Pattern: ""})
	var te *errs.ControlError
	if !errors.As(err, &te) || te.Code != "ROUTE_PATTERN_REQUIRED" {
		t.Fatalf("expected ROUTE_PATTERN_REQUIRED, got %v", err)
	}

	for i := 0; i < 50; i++ {
		if _, err := bc.Route(ctx, RouteArgs{
			Operation: "add",
			Pattern:   fmt.Sprintf("**/api/v1/service-%02d/*", i),
			Body:      "ok",
		}); err != nil {
			t.Fatalf("add route %d failed: %v", i, err)
		}
	}
	_, err = bc.Route(ctx, RouteArgs{Operation: "add", Pattern: "**/api/v1/service-50/*", Body: "ok"})
	if !errors.As(err, &te) || te.Code != "ROUTE_LIMIT" {
		t.Fatalf("expected ROUTE_LIMIT on 51st route, got %v", err)
	}
}

func TestRouteHandleFetchPausedLIFOAndSingleStar(t *testing.T) {
	mock := newMockRouteCDP(t)
	bc := newTestBrowserController(t, mock)
	ctx := context.Background()

	// Add broad route, then narrower single-* override route.
	if _, err := bc.Route(ctx, RouteArgs{
		Operation: "add",
		Pattern:   "**/api/**",
		Body:      "broad",
	}); err != nil {
		t.Fatalf("add broad failed: %v", err)
	}
	if _, err := bc.Route(ctx, RouteArgs{
		Operation: "add",
		Pattern:   "**/api/v1/items/*",
		Body:      "narrow",
	}); err != nil {
		t.Fatalf("add narrow failed: %v", err)
	}

	// 1. Matches both -> LIFO selects "narrow".
	mock.sendRequestPaused(t, "req-1", "https://example.test/api/v1/items/42")
	resp := mock.waitPausedResponse(t)
	if resp.Method != "Fetch.fulfillRequest" {
		t.Fatalf("req-1: got %s, want Fetch.fulfillRequest", resp.Method)
	}
	bodyBytes, _ := base64.StdEncoding.DecodeString(resp.Params["body"].(string))
	if string(bodyBytes) != "narrow" {
		t.Fatalf("req-1: got body %q, want %q", string(bodyBytes), "narrow")
	}

	// 2. Single-* does not cross '/', so falls back to "broad".
	mock.sendRequestPaused(t, "req-2", "https://example.test/api/v1/items/42/sub")
	resp = mock.waitPausedResponse(t)
	if resp.Method != "Fetch.fulfillRequest" {
		t.Fatalf("req-2: got %s, want Fetch.fulfillRequest", resp.Method)
	}
	bodyBytes, _ = base64.StdEncoding.DecodeString(resp.Params["body"].(string))
	if string(bodyBytes) != "broad" {
		t.Fatalf("req-2: got body %q, want %q", string(bodyBytes), "broad")
	}

	// 3. Remove broad route. Now conservative CDP pattern "*/api/v1/items/*"
	// still pauses ".../items/42/sub", but precompiled single-* regex rejects it
	// and handleFetchPaused sends Fetch.continueRequest.
	if _, err := bc.Route(ctx, RouteArgs{Operation: "remove", Pattern: "**/api/**"}); err != nil {
		t.Fatalf("remove broad failed: %v", err)
	}
	mock.sendRequestPaused(t, "req-3", "https://example.test/api/v1/items/42/sub")
	resp = mock.waitPausedResponse(t)
	if resp.Method != "Fetch.continueRequest" || resp.Params["requestId"] != "req-3" {
		t.Fatalf("req-3: got %#v, want Fetch.continueRequest", resp)
	}

	// 4. Remove last route; an in-flight Fetch.requestPaused still gets Fetch.continueRequest.
	if _, err := bc.Route(ctx, RouteArgs{Operation: "remove", Pattern: "**/api/v1/items/*"}); err != nil {
		t.Fatalf("remove narrow failed: %v", err)
	}
	mock.sendRequestPaused(t, "req-4", "https://example.test/api/v1/items/42")
	resp = mock.waitPausedResponse(t)
	if resp.Method != "Fetch.continueRequest" || resp.Params["requestId"] != "req-4" {
		t.Fatalf("req-4: got %#v, want Fetch.continueRequest", resp)
	}
}

func makeBenchRoutesAndURLs() ([]RouteEntry, []string) {
	routes := make([]RouteEntry, 50)
	for i := range routes {
		pat := fmt.Sprintf("**/api/v1/service-%02d/items/*", i)
		re, err := compileURLGlob(pat)
		if err != nil {
			panic(err)
		}
		routes[i] = RouteEntry{
			Pattern:     pat,
			RouteAction: "fulfill",
			compiled:    re,
		}
	}
	urls := make([]string, 200)
	for i := range urls {
		if i == 199 {
			urls[i] = "https://app.example.com/api/v1/service-00/items/123"
		} else {
			urls[i] = fmt.Sprintf("https://cdn.example.com/static/assets/bundle-%03d.js", i)
		}
	}
	return routes, urls
}

func BenchmarkRouteMatchOriginal(b *testing.B) {
	routes, urls := makeBenchRoutesAndURLs()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, u := range urls {
			for j := len(routes) - 1; j >= 0; j-- {
				if matchURLGlob(routes[j].Pattern, u) {
					break
				}
			}
		}
	}
}

func BenchmarkRouteMatchPrecompiled(b *testing.B) {
	routes, urls := makeBenchRoutesAndURLs()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, u := range urls {
			_ = matchRoute(routes, u)
		}
	}
}
