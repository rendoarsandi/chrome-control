package dom_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rendoarsandi/chrome-control/internal/cdp"
	"github.com/rendoarsandi/chrome-control/internal/dom"
)

type chromeTestPage struct {
	client    *cdp.Client
	sessionID string
	frameID   string
	ctxID     int
}

func findChromeBinary() string {
	for _, candidate := range []string{
		"/usr/bin/google-chrome",
		"/usr/bin/chromium",
		"/usr/bin/chromium-browser",
	} {
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	for _, name := range []string{"google-chrome", "chromium", "chromium-browser"} {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	return ""
}

func startHeadlessChromePage(t *testing.T, html string) *chromeTestPage {
	t.Helper()
	chromeBin := findChromeBinary()
	if chromeBin == "" {
		t.Skip("headless Chrome binary not found; skipping browser DOM test")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(html))
	}))
	t.Cleanup(srv.Close)

	userDataDir, err := os.MkdirTemp("", "chrome-dom-test-*")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	cmd := exec.Command(chromeBin,
		"--headless=new",
		"--no-sandbox",
		"--disable-gpu",
		"--disable-dev-shm-usage",
		"--remote-debugging-port=0",
		"--user-data-dir="+userDataDir,
		"about:blank",
	)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = os.RemoveAll(userDataDir)
		t.Fatalf("stderr pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(userDataDir)
		t.Fatalf("start chrome: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = os.RemoveAll(userDataDir)
	})

	wsURLCh := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			line := scanner.Text()
			if idx := strings.Index(line, "DevTools listening on "); idx >= 0 {
				wsURLCh <- strings.TrimSpace(line[idx+len("DevTools listening on "):])
				return
			}
		}
	}()

	var wsURL string
	select {
	case wsURL = <-wsURLCh:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for Chrome DevTools WebSocket URL")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)

	client, err := cdp.Dial(ctx, wsURL)
	if err != nil {
		t.Fatalf("cdp.Dial: %v", err)
	}
	t.Cleanup(func() { client.Close() })

	var targetRes struct {
		TargetID string `json:"targetId"`
	}
	if err := client.Call(ctx, "", "Target.createTarget", map[string]any{"url": srv.URL}, &targetRes); err != nil {
		t.Fatalf("Target.createTarget: %v", err)
	}
	var attachRes struct {
		SessionID string `json:"sessionId"`
	}
	if err := client.Call(ctx, "", "Target.attachToTarget", map[string]any{
		"targetId": targetRes.TargetID,
		"flatten":  true,
	}, &attachRes); err != nil {
		t.Fatalf("Target.attachToTarget: %v", err)
	}
	sessionID := attachRes.SessionID
	if err := client.Call(ctx, sessionID, "Page.enable", nil, nil); err != nil {
		t.Fatalf("Page.enable: %v", err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var evalRes struct {
			Result struct {
				Value bool `json:"value"`
			} `json:"result"`
		}
		err := client.Call(ctx, sessionID, "Runtime.evaluate", map[string]any{
			"expression":    fmt.Sprintf("document.readyState === 'complete' && location.href.startsWith(%q)", srv.URL),
			"returnByValue": true,
		}, &evalRes)
		if err == nil && evalRes.Result.Value {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	var frameTree struct {
		FrameTree struct {
			Frame struct {
				ID string `json:"id"`
			} `json:"frame"`
		} `json:"frameTree"`
	}
	if err := client.Call(ctx, sessionID, "Page.getFrameTree", nil, &frameTree); err != nil {
		t.Fatalf("Page.getFrameTree: %v", err)
	}
	var world struct {
		ExecutionContextID int `json:"executionContextId"`
	}
	if err := client.Call(ctx, sessionID, "Page.createIsolatedWorld", map[string]any{
		"frameId":             frameTree.FrameTree.Frame.ID,
		"worldName":           "chrome-control-test",
		"grantUniveralAccess": true,
	}, &world); err != nil {
		t.Fatalf("Page.createIsolatedWorld: %v", err)
	}

	return &chromeTestPage{
		client:    client,
		sessionID: sessionID,
		frameID:   frameTree.FrameTree.Frame.ID,
		ctxID:     world.ExecutionContextID,
	}
}

func (p *chromeTestPage) eval(t *testing.T, expr string, out any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var res struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := p.client.Call(ctx, p.sessionID, "Runtime.evaluate", map[string]any{
		"expression":    expr,
		"contextId":     p.ctxID,
		"returnByValue": true,
	}, &res); err != nil {
		t.Fatalf("Runtime.evaluate failed: %v", err)
	}
	if res.ExceptionDetails != nil {
		t.Fatalf("JS exception: %s", res.ExceptionDetails.Text)
	}
	if out != nil && len(res.Result.Value) > 0 {
		if err := json.Unmarshal(res.Result.Value, out); err != nil {
			t.Fatalf("unmarshal eval result %s: %v", string(res.Result.Value), err)
		}
	}
}

type instrumentedCollectResult struct {
	Result struct {
		Stamp             string           `json:"stamp"`
		Title             string           `json:"title"`
		Text              string           `json:"text"`
		TextTruncated     bool             `json:"text_truncated"`
		Elements          []map[string]any `json:"elements"`
		ElementsTruncated bool             `json:"elements_truncated"`
		ScopeMatched      *bool            `json:"scope_matched"`
	} `json:"result"`
	ObsStamp string `json:"obsStamp"`
	Counts struct {
		GetBoundingClientRect   int            `json:"getBoundingClientRect"`
		GetComputedStyle        int            `json:"getComputedStyle"`
		MaxRectCallsPerElement  int            `json:"maxRectCallsPerElement"`
		MaxStyleCallsPerElement int            `json:"maxStyleCallsPerElement"`
		BodyInnerText           int            `json:"bodyInnerText"`
		ShadowInnerText         int            `json:"shadowInnerText"`
		EmptyInnerText          int            `json:"emptyInnerText"`
		ScrollReadsByID         map[string]int `json:"scrollReadsById"`
		StyleCallsByID          map[string]int `json:"styleCallsById"`
	} `json:"counts"`
}

func (p *chromeTestPage) runInstrumentedCollect(t *testing.T, opts map[string]any) instrumentedCollectResult {
	t.Helper()
	optsJSON, err := json.Marshal(opts)
	if err != nil {
		t.Fatalf("marshal opts: %v", err)
	}
	expr := fmt.Sprintf(`(() => {
		const counts = {
			getBoundingClientRect: 0,
			getComputedStyle: 0,
			maxRectCallsPerElement: 0,
			maxStyleCallsPerElement: 0,
			bodyInnerText: 0,
			shadowInnerText: 0,
			emptyInnerText: 0,
			scrollReadsById: {},
			styleCallsById: {},
		};
		const rectByEl = new Map();
		const styleByEl = new Map();
		const origRect = Element.prototype.getBoundingClientRect;
		const origStyle = window.getComputedStyle;
		const bodyDesc = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'innerText');
		const scrollProps = ['scrollHeight', 'clientHeight', 'scrollWidth', 'clientWidth'];
		const origScrollDescs = Object.fromEntries(scrollProps.map(prop => [prop, Object.getOwnPropertyDescriptor(Element.prototype, prop)]));
		Element.prototype.getBoundingClientRect = function() {
			counts.getBoundingClientRect++;
			const n = (rectByEl.get(this) || 0) + 1;
			rectByEl.set(this, n);
			if (n > counts.maxRectCallsPerElement) counts.maxRectCallsPerElement = n;
			return origRect.apply(this, arguments);
		};
		window.getComputedStyle = function(el) {
			counts.getComputedStyle++;
			const n = (styleByEl.get(el) || 0) + 1;
			styleByEl.set(el, n);
			if (n > counts.maxStyleCallsPerElement) counts.maxStyleCallsPerElement = n;
			if (el && el.id) counts.styleCallsById[el.id] = (counts.styleCallsById[el.id] || 0) + 1;
			return origStyle.apply(this, arguments);
		};
		for (const prop of scrollProps) {
			const desc = origScrollDescs[prop];
			Object.defineProperty(Element.prototype, prop, {
				configurable: true,
				get() {
					if (this.id) counts.scrollReadsById[this.id] = (counts.scrollReadsById[this.id] || 0) + 1;
					return desc.get.call(this);
				},
			});
		}
		Object.defineProperty(HTMLElement.prototype, 'innerText', {
			configurable: true,
			get() {
				if (this === document.body) counts.bodyInnerText++;
				if (this.getRootNode() instanceof ShadowRoot) counts.shadowInnerText++;
				if (this !== document.body && !(this.parentNode instanceof ShadowRoot) && !(this.textContent && this.textContent.trim())) {
					counts.emptyInnerText++;
				}
				return bodyDesc.get.call(this);
			},
			set(v) { return bodyDesc.set.call(this, v); }
		});
		try {
			const result = (%s)(%s);
			const collectCounts = {
				...counts,
				scrollReadsById: { ...counts.scrollReadsById },
				styleCallsById: { ...counts.styleCallsById },
			};
			const obsStamp = (%s)();
			return { result, obsStamp, counts: collectCounts };
		} finally {
			Element.prototype.getBoundingClientRect = origRect;
			window.getComputedStyle = origStyle;
			for (const prop of scrollProps) {
				Object.defineProperty(Element.prototype, prop, origScrollDescs[prop]);
			}
			Object.defineProperty(HTMLElement.prototype, 'innerText', bodyDesc);
		}
	})()`, dom.CollectDOMJS, string(optsJSON), dom.ObservationStampJS)

	var out instrumentedCollectResult
	p.eval(t, expr, &out)
	return out
}

func TestCollectDOMJSScriptMarkers(t *testing.T) {
	if !strings.Contains(dom.CollectDOMJS, "tracker.nodes = nodes") {
		t.Fatalf("CollectDOMJS must retain 'tracker.nodes = nodes' marker used by browser tests")
	}
	if !strings.Contains(dom.CollectDOMJS, "chrome-control.observation") {
		t.Fatalf("CollectDOMJS must retain 'chrome-control.observation' symbol key")
	}
	if !strings.Contains(dom.ObservationStampJS, "tracker.stamp(tracker.nodes)") {
		t.Fatalf("ObservationStampJS must retain 'tracker.stamp(tracker.nodes)' call")
	}
}

func TestCollectDOMChromeParityAndReuse(t *testing.T) {
	t.Run("capped_and_exact_cap_and_filtered_tail", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString(`<!doctype html><html><head><title>Cap Test</title><style>
			.scrollbox { width: 120px; height: 24px; overflow-y: auto; }
			.scrollinner { height: 80px; }
			.hidden { display: none; }
			.offscreen { position: absolute; top: 5000px; left: 0; }
		</style></head><body><main>`)
		for i := 0; i < 15; i++ {
			fmt.Fprintf(&sb, `<button id="vis%d">Visible %d</button>`, i, i)
		}
		sb.WriteString(`<div id="sc1" class="scrollbox"><div class="scrollinner">Scrollable content</div></div>`)
		for i := 0; i < 10; i++ {
			fmt.Fprintf(&sb, `<button class="hidden">Hidden %d</button>`, i)
			fmt.Fprintf(&sb, `<button class="offscreen">Offscreen %d</button>`, i)
		}
		sb.WriteString(`</main></body></html>`)

		page := startHeadlessChromePage(t, sb.String())

		// Capped at 5: must break at 6th qualifying element (6 getBoundingClientRect calls) and match ObservationStampJS.
		capped := page.runInstrumentedCollect(t, map[string]any{
			"maxElements": 5,
			"includeBbox": true,
		})
		if len(capped.Result.Elements) != 5 {
			t.Fatalf("expected 5 elements, got %d", len(capped.Result.Elements))
		}
		if !capped.Result.ElementsTruncated {
			t.Fatalf("expected elements_truncated=true when capped")
		}
		if capped.Result.Stamp != capped.ObsStamp {
			t.Fatalf("stamp mismatch: CollectDOMJS=%q ObservationStampJS=%q", capped.Result.Stamp, capped.ObsStamp)
		}
		if capped.Counts.GetBoundingClientRect != 6 {
			t.Fatalf("expected exactly 6 getBoundingClientRect calls (maxElements+1), got %d", capped.Counts.GetBoundingClientRect)
		}
		if capped.Counts.BodyInnerText != 1 {
			t.Fatalf("expected body.innerText read once, got %d", capped.Counts.BodyInnerText)
		}
		if capped.Counts.MaxRectCallsPerElement != 1 {
			t.Fatalf("expected getBoundingClientRect called at most once per element, got max=%d", capped.Counts.MaxRectCallsPerElement)
		}
		if capped.Counts.GetComputedStyle != 0 {
			t.Fatalf("expected zero getComputedStyle calls when interactive elements fill cap, got %d", capped.Counts.GetComputedStyle)
		}
		if capped.Counts.ScrollReadsByID["sc1"] != 0 {
			t.Fatalf("expected zero scrollable layout reads on excluded scrollbox #sc1 when capped, got %d", capped.Counts.ScrollReadsByID["sc1"])
		}
		if capped.Result.Elements[0]["bbox"] == nil {
			t.Fatalf("expected bbox populated when includeBbox=true")
		}

		// Exact cap with trailing hidden/offscreen elements that fail filters -> elements_truncated must stay false.
		exact := page.runInstrumentedCollect(t, map[string]any{
			"maxElements":  16, // 15 visible buttons + 1 visible scrollbox
			"viewportOnly": true,
		})
		if len(exact.Result.Elements) != 16 {
			t.Fatalf("expected 16 viewport-visible elements, got %d", len(exact.Result.Elements))
		}
		if exact.Result.ElementsTruncated {
			t.Fatalf("expected elements_truncated=false when all trailing candidates fail visibility/viewport filters")
		}
		if exact.Result.Stamp != exact.ObsStamp {
			t.Fatalf("exact-cap stamp mismatch: CollectDOMJS=%q ObservationStampJS=%q", exact.Result.Stamp, exact.ObsStamp)
		}
		// Scrollable container should have scroll metadata and still at most 1 getComputedStyle call per element.
		lastEl := exact.Result.Elements[len(exact.Result.Elements)-1]
		if lastEl["scroll"] == nil {
			t.Fatalf("expected scroll metadata on scrollable container, got %#v", lastEl)
		}
		if exact.Counts.MaxStyleCallsPerElement != 1 {
			t.Fatalf("expected getComputedStyle cached (max 1 call per element), got %d", exact.Counts.MaxStyleCallsPerElement)
		}
	})

	t.Run("roles_filter_skips_layout_and_filter_needle", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString(`<!doctype html><html><body>`)
		for i := 0; i < 40; i++ {
			fmt.Fprintf(&sb, `<button>Btn %d</button>`, i)
		}
		sb.WriteString(`<a href="https://example.com/1">Alpha Link</a>`)
		sb.WriteString(`<a href="https://example.com/2">Special Link</a>`)
		sb.WriteString(`<a href="https://example.com/3">Omega Link</a>`)
		sb.WriteString(`</body></html>`)

		page := startHeadlessChromePage(t, sb.String())

		// roles: ["link"] must skip getBoundingClientRect on all 40 buttons.
		roleRes := page.runInstrumentedCollect(t, map[string]any{
			"maxElements": 10,
			"roles":       []string{"link"},
		})
		if len(roleRes.Result.Elements) != 3 {
			t.Fatalf("expected 3 link elements, got %d", len(roleRes.Result.Elements))
		}
		if roleRes.Result.ElementsTruncated {
			t.Fatalf("expected elements_truncated=false")
		}
		if roleRes.Result.Stamp != roleRes.ObsStamp {
			t.Fatalf("roles stamp mismatch: CollectDOMJS=%q ObservationStampJS=%q", roleRes.Result.Stamp, roleRes.ObsStamp)
		}
		if roleRes.Counts.GetBoundingClientRect != 3 {
			t.Fatalf("expected getBoundingClientRect called only for 3 links (not 40 buttons), got %d", roleRes.Counts.GetBoundingClientRect)
		}

		// filter: "special"
		filterRes := page.runInstrumentedCollect(t, map[string]any{
			"maxElements": 10,
			"filter":      "special",
		})
		if len(filterRes.Result.Elements) != 1 || filterRes.Result.Elements[0]["name"] != "Special Link" {
			t.Fatalf("unexpected filter elements: %#v", filterRes.Result.Elements)
		}
		if filterRes.Result.ElementsTruncated {
			t.Fatalf("expected elements_truncated=false for filtered result")
		}
		if filterRes.Result.Stamp != filterRes.ObsStamp {
			t.Fatalf("filter stamp mismatch: CollectDOMJS=%q ObservationStampJS=%q", filterRes.Result.Stamp, filterRes.ObsStamp)
		}
	})

	t.Run("scoped_root_and_scrollable_interactive_root", func(t *testing.T) {
		html := `<!doctype html><html><head><style>
			#scroll-btn { display: block; width: 100px; height: 24px; overflow: auto; white-space: nowrap; }
		</style></head><body>
			<p>Outside body text</p>
			<button>Outside Button</button>
			<section id="panel">
				<p>Inside panel text</p>
				<button>Panel Action</button>
			</section>
			<div id="scroll-btn" role="button" tabindex="0">Very long scrollable button text that overflows horizontally</div>
		</body></html>`

		page := startHeadlessChromePage(t, html)

		// Non-document scope: text is scoped to #panel, stamp must still match ObservationStampJS (which reads document.body.innerText).
		panelRes := page.runInstrumentedCollect(t, map[string]any{
			"maxElements": 20,
			"scope":       "#panel",
		})
		if panelRes.Result.ScopeMatched == nil || !*panelRes.Result.ScopeMatched {
			t.Fatalf("expected scope_matched=true")
		}
		if !strings.Contains(panelRes.Result.Text, "Inside panel text") || strings.Contains(panelRes.Result.Text, "Outside body text") {
			t.Fatalf("expected text scoped to #panel, got %q", panelRes.Result.Text)
		}
		if len(panelRes.Result.Elements) != 1 || panelRes.Result.Elements[0]["name"] != "Panel Action" {
			t.Fatalf("unexpected scoped elements: %#v", panelRes.Result.Elements)
		}
		if panelRes.Result.Stamp != panelRes.ObsStamp {
			t.Fatalf("scoped stamp mismatch: CollectDOMJS=%q ObservationStampJS=%q", panelRes.Result.Stamp, panelRes.ObsStamp)
		}

		// Scoped root matching interactive AND scrollable: memoized scrollable helper must handle root itself and cache getComputedStyle.
		scrollRootRes := page.runInstrumentedCollect(t, map[string]any{
			"maxElements": 20,
			"scope":       "#scroll-btn",
		})
		if len(scrollRootRes.Result.Elements) != 1 {
			t.Fatalf("expected 1 element for interactive scoped root, got %d", len(scrollRootRes.Result.Elements))
		}
		if scrollRootRes.Result.Elements[0]["scroll"] == nil {
			t.Fatalf("expected scroll metadata on scrollable interactive scoped root")
		}
		if scrollRootRes.Counts.GetComputedStyle != 1 {
			t.Fatalf("expected getComputedStyle called once for scrollable scoped root, got %d", scrollRootRes.Counts.GetComputedStyle)
		}
		if scrollRootRes.Result.Stamp != scrollRootRes.ObsStamp {
			t.Fatalf("scrollable scoped root stamp mismatch: CollectDOMJS=%q ObservationStampJS=%q", scrollRootRes.Result.Stamp, scrollRootRes.ObsStamp)
		}

		// Unmatched scope.
		missRes := page.runInstrumentedCollect(t, map[string]any{
			"maxElements": 20,
			"scope":       "#does-not-exist",
		})
		if missRes.Result.ScopeMatched == nil || *missRes.Result.ScopeMatched {
			t.Fatalf("expected scope_matched=false")
		}
		if len(missRes.Result.Elements) != 0 || missRes.Result.ElementsTruncated {
			t.Fatalf("unexpected elements for missing scope: %#v", missRes.Result)
		}
		if missRes.Result.Stamp != missRes.ObsStamp {
			t.Fatalf("unmatched scope stamp mismatch: CollectDOMJS=%q ObservationStampJS=%q", missRes.Result.Stamp, missRes.ObsStamp)
		}
	})

	t.Run("shadow_dom_and_live_stamp_mutation", func(t *testing.T) {
		html := `<!doctype html><html><head><title>Shadow</title></head><body>
			<div>Light text</div>
			<input id="inp" value="initial" />
			<div id="host"></div>
			<script>
				const sr = document.getElementById('host').attachShadow({ mode: 'open' });
				sr.innerHTML = '<p>Shadow prose</p><button id="sbtn">Shadow Click</button>';
			</script>
		</body></html>`

		page := startHeadlessChromePage(t, html)
		res := page.runInstrumentedCollect(t, map[string]any{"maxElements": 20})
		if !strings.Contains(res.Result.Text, "Light text") || !strings.Contains(res.Result.Text, "Shadow prose") {
			t.Fatalf("expected both light and shadow text, got %q", res.Result.Text)
		}
		if res.Result.Stamp != res.ObsStamp {
			t.Fatalf("shadow DOM stamp mismatch: CollectDOMJS=%q ObservationStampJS=%q", res.Result.Stamp, res.ObsStamp)
		}
		if res.Counts.BodyInnerText != 1 {
			t.Fatalf("expected body.innerText read once, got %d", res.Counts.BodyInnerText)
		}
		// 2 shadow children read once during root walk + 1 shadow button innerText for label = 3 (vs 5 before caching).
		if res.Counts.ShadowInnerText != 3 {
			t.Fatalf("expected shadow innerText read 3 times (no repeat in stamp), got %d", res.Counts.ShadowInnerText)
		}

		// Mutate retained input value and verify ObservationStampJS detects the live change.
		var afterStamp string
		page.eval(t, fmt.Sprintf(`(() => {
			document.getElementById('inp').value = 'changed';
			return (%s)();
		})()`, dom.ObservationStampJS), &afterStamp)
		if afterStamp == res.Result.Stamp {
			t.Fatalf("expected ObservationStampJS to change after mutating retained input value")
		}
	})

	t.Run("null_document_body_preserves_undefined_stamp", func(t *testing.T) {
		html := `<!doctype html><html><head><title>NoBody</title></head><body><button>Gone</button></body></html>`
		page := startHeadlessChromePage(t, html)

		// Remove document.body so document.body === null.
		page.eval(t, `(() => { document.body.remove(); return document.body === null; })()`, nil)

		res := page.runInstrumentedCollect(t, map[string]any{"maxElements": 20})
		if res.Result.Text != "" {
			t.Fatalf("expected empty text when document.body is null, got %q", res.Result.Text)
		}
		if res.Result.Stamp != res.ObsStamp {
			t.Fatalf("null-body stamp mismatch: CollectDOMJS=%q ObservationStampJS=%q", res.Result.Stamp, res.ObsStamp)
		}
	})

	t.Run("roles_button_skips_scroll_layout_reads_and_excluded_stages", func(t *testing.T) {
		html := `<!doctype html><html><head><style>
			.scrollbox { width: 120px; height: 24px; overflow-y: auto; }
			.scrollinner { height: 80px; }
			.hidden-cb { display: none; }
		</style></head><body>
			<button id="btn1">Save</button>
			<button id="btn2">Cancel</button>
			<input id="cb1" type="checkbox" class="hidden-cb" />
			<label for="cb1">Hidden Checkbox Label</label>
			<div id="sc1" class="scrollbox"><div class="scrollinner">Panel 1</div></div>
			<section id="sc2" class="scrollbox"><div class="scrollinner">Panel 2</div></section>
			<img id="img1" alt="Banner" src="data:image/gif;base64,R0lGODlhAQABAAAAACw=" width="10" height="10" />
		</body></html>`

		page := startHeadlessChromePage(t, html)
		res := page.runInstrumentedCollect(t, map[string]any{
			"maxElements": 50,
			"roles":       []string{"button"},
		})
		if len(res.Result.Elements) != 2 {
			t.Fatalf("expected 2 button elements, got %d (%#v)", len(res.Result.Elements), res.Result.Elements)
		}
		if res.Result.ElementsTruncated {
			t.Fatalf("expected elements_truncated=false")
		}
		if res.Result.Stamp != res.ObsStamp {
			t.Fatalf("roles button stamp mismatch: CollectDOMJS=%q ObservationStampJS=%q", res.Result.Stamp, res.ObsStamp)
		}
		for _, id := range []string{"sc1", "sc2"} {
			if res.Counts.ScrollReadsByID[id] != 0 {
				t.Fatalf("expected zero scroll layout reads on excluded container #%s, got %d", id, res.Counts.ScrollReadsByID[id])
			}
			if res.Counts.StyleCallsByID[id] != 0 {
				t.Fatalf("expected zero getComputedStyle calls on excluded container #%s, got %d", id, res.Counts.StyleCallsByID[id])
			}
		}
		if res.Counts.GetComputedStyle != 0 {
			t.Fatalf("expected zero getComputedStyle calls for roles=[button], got %d", res.Counts.GetComputedStyle)
		}
	})

	t.Run("icon_only_and_empty_candidates_skip_inner_text", func(t *testing.T) {
		html := `<!doctype html><html><body>
			<button id="empty-btn" style="width:24px;height:24px;"></button>
			<button id="svg-btn" title="Settings"><svg width="16" height="16"><path d="M0 0h16v16H0z"/></svg></button>
			<button id="img-btn"><img alt="Close" src="data:image/gif;base64,R0lGODlhAQABAAAAACw=" width="16" height="16" /></button>
			<label for="icon-input"><svg width="12" height="12"><circle cx="6" cy="6" r="5"/></svg></label>
			<input id="icon-input" type="text" placeholder="Search" />
			<button id="text-btn">Submit</button>
		</body></html>`

		page := startHeadlessChromePage(t, html)
		res := page.runInstrumentedCollect(t, map[string]any{"maxElements": 20})
		if res.Counts.EmptyInnerText != 0 {
			t.Fatalf("expected zero innerText reads on empty/icon-only candidates, got %d", res.Counts.EmptyInnerText)
		}
		if res.Result.Stamp != res.ObsStamp {
			t.Fatalf("icon-only stamp mismatch: CollectDOMJS=%q ObservationStampJS=%q", res.Result.Stamp, res.ObsStamp)
		}
		wantNames := []string{"", "Settings", "Close", "Search", "Submit", "Close"}
		if len(res.Result.Elements) != len(wantNames) {
			t.Fatalf("expected %d elements, got %d (%#v)", len(wantNames), len(res.Result.Elements), res.Result.Elements)
		}
		for i, want := range wantNames {
			if got := res.Result.Elements[i]["name"]; got != want {
				t.Fatalf("element[%d] name = %q, want %q", i, got, want)
			}
		}
	})

	t.Run("staged_priority_order_and_truncation_across_stages", func(t *testing.T) {
		html := `<!doctype html><html><head><style>
			.scrollbox { width: 120px; height: 24px; overflow-y: auto; }
			.scrollinner { height: 80px; }
			.hidden-cb { display: none; }
		</style></head><body>
			<button id="btn1">First Interactive</button>
			<input id="cb1" type="checkbox" class="hidden-cb" />
			<label id="lbl1" for="cb1">Toggle Option</label>
			<div id="sc1" class="scrollbox"><div class="scrollinner">Scrollable Panel</div></div>
			<svg id="svg1" width="20" height="20"><rect width="20" height="20"/></svg>
			<img id="img1" alt="Hero Image" src="data:image/gif;base64,R0lGODlhAQABAAAAACw=" width="20" height="20" />
		</body></html>`

		page := startHeadlessChromePage(t, html)
		full := page.runInstrumentedCollect(t, map[string]any{"maxElements": 10})
		if len(full.Result.Elements) != 4 {
			t.Fatalf("expected 4 elements across all stages, got %d (%#v)", len(full.Result.Elements), full.Result.Elements)
		}
		if full.Result.ElementsTruncated {
			t.Fatalf("expected elements_truncated=false")
		}
		wantOrder := []struct {
			tag  string
			role string
			name string
		}{
			{"button", "button", "First Interactive"},
			{"label", "checkbox", "Toggle Option"},
			{"div", "div", "Scrollable Panel"},
			{"img", "img", "Hero Image"},
		}
		for i, want := range wantOrder {
			el := full.Result.Elements[i]
			if el["tag"] != want.tag || el["role"] != want.role || el["name"] != want.name {
				t.Fatalf("element[%d] = (%v, %v, %v), want (%s, %s, %s)", i, el["tag"], el["role"], el["name"], want.tag, want.role, want.name)
			}
		}
		if full.Counts.ScrollReadsByID["svg1"] != 0 {
			t.Fatalf("expected zero scroll layout reads on SVG element #svg1, got %d", full.Counts.ScrollReadsByID["svg1"])
		}
		if full.Result.Stamp != full.ObsStamp {
			t.Fatalf("staged order stamp mismatch: CollectDOMJS=%q ObservationStampJS=%q", full.Result.Stamp, full.ObsStamp)
		}

		// Capping at 2 should keep interactive + label and confirm truncation on scroll stage without reading img stage.
		cap2 := page.runInstrumentedCollect(t, map[string]any{"maxElements": 2})
		if len(cap2.Result.Elements) != 2 || !cap2.Result.ElementsTruncated {
			t.Fatalf("expected 2 elements with elements_truncated=true, got %d truncated=%v", len(cap2.Result.Elements), cap2.Result.ElementsTruncated)
		}
		if cap2.Result.Stamp != cap2.ObsStamp {
			t.Fatalf("cap2 stamp mismatch: CollectDOMJS=%q ObservationStampJS=%q", cap2.Result.Stamp, cap2.ObsStamp)
		}
	})
}

func TestCollectDOMChromeBenchmark(t *testing.T) {
	if os.Getenv("CHROME_DOM_BENCH") != "1" {
		t.Skip("set CHROME_DOM_BENCH=1 to run headless Chrome scaling benchmark")
	}

	sizes := []int{80, 500, 2000, 5000}
	for _, n := range sizes {
		t.Run(fmt.Sprintf("candidates_%d", n), func(t *testing.T) {
			var sb strings.Builder
			sb.WriteString(`<!doctype html><html><head><style>
				.box { width: 120px; height: 24px; overflow: auto; }
				.inner { height: 60px; }
			</style></head><body><div id="root">`)
			for i := 0; i < n; i++ {
				if i%10 == 0 {
					fmt.Fprintf(&sb, `<div class="box"><div class="inner">Scroll %d</div></div>`, i)
				} else {
					fmt.Fprintf(&sb, `<button id="b%d">Button %d</button>`, i, i)
				}
			}
			sb.WriteString(`</div><div id="host"></div><script>
				const sr = document.getElementById('host').attachShadow({mode: 'open'});
				sr.innerHTML = '<div>Shadow text content</div><button>Shadow Btn</button>';
			</script></body></html>`)

			page := startHeadlessChromePage(t, sb.String())
			countRes := page.runInstrumentedCollect(t, map[string]any{
				"maxElements": 80,
				"includeBbox": true,
			})
			if countRes.Result.Stamp != countRes.ObsStamp {
				t.Fatalf("stamp mismatch between CollectDOMJS and ObservationStampJS")
			}

			benchExpr := fmt.Sprintf(`(() => {
				const fn = %s;
				for (let i = 0; i < 2; i++) fn({ maxElements: 80 });
				const times = [];
				for (let i = 0; i < 7; i++) {
					const t0 = performance.now();
					fn({ maxElements: 80 });
					times.push(performance.now() - t0);
				}
				return times;
			})()`, dom.CollectDOMJS)
			var times []float64
			page.eval(t, benchExpr, &times)
			slices.Sort(times)
			median := times[len(times)/2]

			t.Logf("candidates=%d maxElements=80: median=%.2fms elements=%d truncated=%v rectCalls=%d styleCalls=%d bodyInnerText=%d shadowInnerText=%d",
				n, median, len(countRes.Result.Elements), countRes.Result.ElementsTruncated,
				countRes.Counts.GetBoundingClientRect, countRes.Counts.GetComputedStyle,
				countRes.Counts.BodyInnerText, countRes.Counts.ShadowInnerText)
		})
	}
}
