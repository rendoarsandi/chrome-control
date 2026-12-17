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
	ObsStamp  string `json:"obsStamp"`
	ObsCounts struct {
		GetBoundingClientRect int `json:"getBoundingClientRect"`
		BodyInnerText         int `json:"bodyInnerText"`
		ShadowInnerText       int `json:"shadowInnerText"`
	} `json:"obsCounts"`
	Counts struct {
		GetBoundingClientRect   int            `json:"getBoundingClientRect"`
		GetComputedStyle        int            `json:"getComputedStyle"`
		MaxRectCallsPerElement  int            `json:"maxRectCallsPerElement"`
		MaxStyleCallsPerElement int            `json:"maxStyleCallsPerElement"`
		BodyInnerText           int            `json:"bodyInnerText"`
		ShadowInnerText         int            `json:"shadowInnerText"`
		EmptyInnerText          int            `json:"emptyInnerText"`
		QuerySelectorAllStar    int            `json:"querySelectorAllStar"`
		ScrollPropReads         int            `json:"scrollPropReads"`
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
			querySelectorAllStar: 0,
			scrollPropReads: 0,
			scrollReadsById: {},
			styleCallsById: {},
		};
		const rectByEl = new Map();
		const styleByEl = new Map();
		const origRect = Element.prototype.getBoundingClientRect;
		const origStyle = window.getComputedStyle;
		const origDocQSA = Document.prototype.querySelectorAll;
		const origElQSA = Element.prototype.querySelectorAll;
		const origShadowQSA = ShadowRoot.prototype.querySelectorAll;
		const bodyDesc = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'innerText');
		const scrollProps = ['scrollHeight', 'clientHeight', 'scrollWidth', 'clientWidth'];
		const origScrollDescs = Object.fromEntries(scrollProps.map(prop => [prop, Object.getOwnPropertyDescriptor(Element.prototype, prop)]));
		Document.prototype.querySelectorAll = function(sel) {
			if (sel === '*') counts.querySelectorAllStar++;
			return origDocQSA.apply(this, arguments);
		};
		Element.prototype.querySelectorAll = function(sel) {
			if (sel === '*') counts.querySelectorAllStar++;
			return origElQSA.apply(this, arguments);
		};
		ShadowRoot.prototype.querySelectorAll = function(sel) {
			if (sel === '*') counts.querySelectorAllStar++;
			return origShadowQSA.apply(this, arguments);
		};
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
					counts.scrollPropReads++;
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
			const beforeObsRect = counts.getBoundingClientRect;
			const beforeObsBody = counts.bodyInnerText;
			const beforeObsShadow = counts.shadowInnerText;
			const obsStamp = (%s)();
			const obsCounts = {
				getBoundingClientRect: counts.getBoundingClientRect - beforeObsRect,
				bodyInnerText: counts.bodyInnerText - beforeObsBody,
				shadowInnerText: counts.shadowInnerText - beforeObsShadow,
			};
			return { result, obsStamp, obsCounts, counts: collectCounts };
		} finally {
			Element.prototype.getBoundingClientRect = origRect;
			window.getComputedStyle = origStyle;
			Document.prototype.querySelectorAll = origDocQSA;
			Element.prototype.querySelectorAll = origElQSA;
			ShadowRoot.prototype.querySelectorAll = origShadowQSA;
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

	t.Run("roles_button_zero_stage3_qsa_star_and_scroll_reads", func(t *testing.T) {
		html := buildStage3BenchHTML(5000)
		page := startHeadlessChromePage(t, html)

		// Cold run: 1 querySelectorAll('*') for shadow-root discovery, 0 for Stage 3.
		cold := page.runInstrumentedCollect(t, map[string]any{
			"maxElements": 80,
			"roles":       []string{"button"},
		})
		if len(cold.Result.Elements) != 30 {
			t.Fatalf("expected 30 buttons, got %d", len(cold.Result.Elements))
		}
		if cold.Result.Stamp != cold.ObsStamp {
			t.Fatalf("cold roles button stamp mismatch: %q != %q", cold.Result.Stamp, cold.ObsStamp)
		}
		if cold.Counts.QuerySelectorAllStar != 1 {
			t.Fatalf("expected 1 cold querySelectorAll('*') (shadow discovery only, 0 in Stage 3), got %d", cold.Counts.QuerySelectorAllStar)
		}
		for _, id := range []string{"sp0", "sp1", "sp2"} {
			if cold.Counts.ScrollReadsByID[id] != 0 {
				t.Fatalf("expected 0 scroll reads on non-button container #%s, got %d", id, cold.Counts.ScrollReadsByID[id])
			}
		}

		// Warm run: 0 querySelectorAll('*') calls and 0 scroll reads on non-button containers.
		warm := page.runInstrumentedCollect(t, map[string]any{
			"maxElements": 80,
			"roles":       []string{"button"},
		})
		if len(warm.Result.Elements) != 30 {
			t.Fatalf("expected 30 buttons on warm run, got %d", len(warm.Result.Elements))
		}
		if warm.Counts.QuerySelectorAllStar != 0 {
			t.Fatalf("expected 0 warm querySelectorAll('*') calls for roles=[button], got %d", warm.Counts.QuerySelectorAllStar)
		}
		if warm.Counts.GetComputedStyle != 0 {
			t.Fatalf("expected 0 getComputedStyle calls for roles=[button], got %d", warm.Counts.GetComputedStyle)
		}
		for _, id := range []string{"sp0", "sp1", "sp2"} {
			if warm.Counts.ScrollReadsByID[id] != 0 {
				t.Fatalf("expected 0 warm scroll reads on non-button container #%s, got %d", id, warm.Counts.ScrollReadsByID[id])
			}
		}
	})

	t.Run("large_dom_stage3_bounded_candidates_across_modes", func(t *testing.T) {
		html := buildStage3BenchHTML(5000)
		page := startHeadlessChromePage(t, html)

		// Unfiltered sparse: discovers all 30 buttons + 3 scrollable panels with bounded scroll reads.
		coldSparse := page.runInstrumentedCollect(t, map[string]any{"maxElements": 80})
		if len(coldSparse.Result.Elements) != 33 {
			t.Fatalf("expected 33 elements (30 buttons + 3 scroll panels), got %d", len(coldSparse.Result.Elements))
		}
		if coldSparse.Result.Stamp != coldSparse.ObsStamp {
			t.Fatalf("cold sparse stamp mismatch: %q != %q", coldSparse.Result.Stamp, coldSparse.ObsStamp)
		}
		if coldSparse.Counts.QuerySelectorAllStar != 1 {
			t.Fatalf("expected 1 cold querySelectorAll('*') (shadow discovery), got %d", coldSparse.Counts.QuerySelectorAllStar)
		}
		if coldSparse.Counts.ScrollPropReads > 500 {
			t.Fatalf("expected O(K_candidates) scroll property reads (<=500), got %d", coldSparse.Counts.ScrollPropReads)
		}

		warmSparse := page.runInstrumentedCollect(t, map[string]any{"maxElements": 80})
		if len(warmSparse.Result.Elements) != 33 {
			t.Fatalf("expected 33 elements on warm sparse, got %d", len(warmSparse.Result.Elements))
		}
		if warmSparse.Counts.QuerySelectorAllStar != 0 {
			t.Fatalf("expected 0 warm querySelectorAll('*') calls, got %d", warmSparse.Counts.QuerySelectorAllStar)
		}
		if warmSparse.Counts.ScrollPropReads > 500 {
			t.Fatalf("expected O(K_candidates) warm scroll property reads (<=500), got %d", warmSparse.Counts.ScrollPropReads)
		}

		// viewport_only: discovers 10 viewport buttons + 3 viewport scroll panels.
		vp := page.runInstrumentedCollect(t, map[string]any{"maxElements": 80, "viewportOnly": true})
		if len(vp.Result.Elements) != 13 {
			t.Fatalf("expected 13 viewport-only elements (10 buttons + 3 scroll panels), got %d", len(vp.Result.Elements))
		}
		if vp.Result.Stamp != vp.ObsStamp {
			t.Fatalf("viewport_only stamp mismatch: %q != %q", vp.Result.Stamp, vp.ObsStamp)
		}
		if vp.Counts.QuerySelectorAllStar != 0 {
			t.Fatalf("expected 0 querySelectorAll('*') calls for viewport_only, got %d", vp.Counts.QuerySelectorAllStar)
		}
		if vp.Counts.ScrollPropReads > 250 {
			t.Fatalf("expected O(K_candidates) scroll reads for viewport_only (<=250), got %d", vp.Counts.ScrollPropReads)
		}

		// filter: "Save" must skip scrollable() on non-matching scroll panels (#sp0, #sp1, #sp2).
		filtered := page.runInstrumentedCollect(t, map[string]any{"maxElements": 80, "filter": "Save"})
		if len(filtered.Result.Elements) != 2 {
			t.Fatalf("expected 2 filtered elements matching 'Save', got %d (%#v)", len(filtered.Result.Elements), filtered.Result.Elements)
		}
		if filtered.Result.Stamp != filtered.ObsStamp {
			t.Fatalf("filter stamp mismatch: %q != %q", filtered.Result.Stamp, filtered.ObsStamp)
		}
		if filtered.Counts.QuerySelectorAllStar != 0 {
			t.Fatalf("expected 0 querySelectorAll('*') calls for filter, got %d", filtered.Counts.QuerySelectorAllStar)
		}
		for _, id := range []string{"sp0", "sp1", "sp2"} {
			if filtered.Counts.ScrollReadsByID[id] != 0 {
				t.Fatalf("expected 0 scroll reads on filter-rejected container #%s, got %d", id, filtered.Counts.ScrollReadsByID[id])
			}
		}

		// filter matching a scrollable container's text still discovers it.
		panelFilter := page.runInstrumentedCollect(t, map[string]any{"maxElements": 80, "filter": "Scroll Panel 1"})
		if len(panelFilter.Result.Elements) != 1 || panelFilter.Result.Elements[0]["name"] != "Scroll Panel 1 content" {
			t.Fatalf("expected Scroll Panel 1 to be discovered, got %#v", panelFilter.Result.Elements)
		}
		if panelFilter.Result.Elements[0]["scroll"] == nil {
			t.Fatalf("expected scroll metadata on matched panel")
		}
	})

	t.Run("cssom_inline_media_layer_nested_and_shadow_adopted_stylesheets", func(t *testing.T) {
		html := `<!doctype html><html><head><title>CSSOM Sources</title><style>
			:root { --ov: auto; }
			.inner-v { height: 120px; }
			.inner-h { width: 400px; white-space: nowrap; }
			@media screen and (min-width: 1px) {
				.media-scroll { width: 120px; height: 28px; overflow-y: auto; }
			}
			@layer components {
				.layer-scroll::before { content: ""; }
				.layer-scroll { width: 120px; height: 28px; overflow-y: scroll; }
				.var-scroll { width: 120px; height: 28px; overflow: var(--ov); }
			}
			.parent-box {
				width: 120px;
				& .nested-scroll { height: 28px; overflow-y: auto; }
			}
		</style></head><body>
			<div id="inline-v" style="width:120px;height:28px;overflow:auto;"><div class="inner-v">Inline Vertical</div></div>
			<div id="inline-h" style="width:100px;height:28px;overflow-x:scroll;"><div class="inner-h">Inline Horizontal Overflow Content</div></div>
			<div id="media-box" class="media-scroll"><div class="inner-v">Media Scroll</div></div>
			<div id="layer-box" class="layer-scroll"><div class="inner-v">Layer Scroll</div></div>
			<div id="var-box" class="var-scroll"><div class="inner-v">Var Scroll</div></div>
			<div class="parent-box"><div id="nested-box" class="nested-scroll"><div class="inner-v">Nested Scroll</div></div></div>
			<div id="shadow-host"></div>
			<script>
				const sr = document.getElementById('shadow-host').attachShadow({ mode: 'open' });
				const sheet = new CSSStyleSheet();
				sheet.replaceSync('.adopted-scroll { width: 120px; height: 28px; overflow-y: auto; } .inner { height: 120px; }');
				sr.adoptedStyleSheets = [sheet];
				sr.innerHTML = '<div id="shadow-sc" class="adopted-scroll"><div class="inner">Shadow Adopted Scroll</div></div>';
			</script>
		</body></html>`

		page := startHeadlessChromePage(t, html)
		res := page.runInstrumentedCollect(t, map[string]any{"maxElements": 50})
		if res.Result.Stamp != res.ObsStamp {
			t.Fatalf("CSSOM sources stamp mismatch: %q != %q", res.Result.Stamp, res.ObsStamp)
		}
		gotNames := make([]string, 0, len(res.Result.Elements))
		for _, el := range res.Result.Elements {
			if el["scroll"] == nil {
				t.Fatalf("expected scroll metadata on %#v", el)
			}
			gotNames = append(gotNames, fmt.Sprint(el["name"]))
		}
		wantNames := []string{
			"Inline Vertical",
			"Inline Horizontal Overflow Content",
			"Media Scroll",
			"Layer Scroll",
			"Var Scroll",
			"Nested Scroll",
			"Shadow Adopted Scroll",
		}
		if !slices.Equal(gotNames, wantNames) {
			t.Fatalf("discovered scrollable containers = %v, want %v", gotNames, wantNames)
		}

		// Warm snapshot should run zero querySelectorAll('*').
		warm := page.runInstrumentedCollect(t, map[string]any{"maxElements": 50})
		if warm.Counts.QuerySelectorAllStar != 0 {
			t.Fatalf("expected 0 warm querySelectorAll('*') calls, got %d", warm.Counts.QuerySelectorAllStar)
		}

		// Dynamically append a <style> tag and a new scrollable container -> cache must invalidate.
		page.eval(t, `(() => {
			const st = document.createElement('style');
			st.textContent = '.dyn-scroll { width: 120px; height: 28px; overflow-y: auto; }';
			document.head.appendChild(st);
			const el = document.createElement('div');
			el.className = 'dyn-scroll';
			el.innerHTML = '<div style="height:120px;">Dynamic Style Scroll</div>';
			document.body.appendChild(el);
		})()`, nil)
		afterDyn := page.runInstrumentedCollect(t, map[string]any{"maxElements": 50})
		foundDyn := false
		for _, el := range afterDyn.Result.Elements {
			if el["name"] == "Dynamic Style Scroll" && el["scroll"] != nil {
				foundDyn = true
				break
			}
		}
		if !foundDyn {
			t.Fatalf("expected dynamically styled scrollable container to be discovered after <style> mutation, got %#v", afterDyn.Result.Elements)
		}
	})

	t.Run("cross_origin_stylesheet_fallback_and_mutation_cache", func(t *testing.T) {
		// Serve stylesheet from a separate httptest.Server (different port => cross-origin => SecurityError on cssRules).
		cssSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
			_, _ = w.Write([]byte(`
				.xo-scroll { width: 140px; height: 28px; overflow-y: auto; }
				.xo-inner { height: 120px; }
			`))
		}))
		t.Cleanup(cssSrv.Close)

		var sb strings.Builder
		fmt.Fprintf(&sb, `<!doctype html><html><head><title>Cross Origin CSS</title><link rel="stylesheet" href="%s/ext.css"></head><body>`, cssSrv.URL)
		sb.WriteString(`<button id="b1">Action</button>`)
		sb.WriteString(`<div id="xo1" role="region" class="xo-scroll"><div class="xo-inner">Cross Origin Region</div></div>`)
		sb.WriteString(`<div id="xo2" class="xo-scroll"><div class="xo-inner">Cross Origin Div</div></div>`)
		for i := 0; i < 100; i++ {
			sb.WriteString(`<div class="empty"></div>`)
		}
		sb.WriteString(`</body></html>`)

		page := startHeadlessChromePage(t, sb.String())

		// Verify Chrome really throws SecurityError on sheet.cssRules for the cross-origin link.
		var threwSecurityErr bool
		page.eval(t, `(() => {
			try { void document.styleSheets[0].cssRules; return false; }
			catch (e) { return e && e.name === 'SecurityError'; }
		})()`, &threwSecurityErr)
		if !threwSecurityErr {
			t.Fatalf("expected cross-origin stylesheet to throw SecurityError on cssRules")
		}

		// Cold fallback discovers both cross-origin scrollable containers.
		cold := page.runInstrumentedCollect(t, map[string]any{"maxElements": 50})
		if cold.Result.Stamp != cold.ObsStamp {
			t.Fatalf("cross-origin cold stamp mismatch: %q != %q", cold.Result.Stamp, cold.ObsStamp)
		}
		if len(cold.Result.Elements) != 3 {
			t.Fatalf("expected 3 elements (1 button + 2 cross-origin scrollables), got %d (%#v)", len(cold.Result.Elements), cold.Result.Elements)
		}
		if cold.Result.Elements[1]["name"] != "Cross Origin Region" || cold.Result.Elements[2]["name"] != "Cross Origin Div" {
			t.Fatalf("unexpected cross-origin elements: %#v", cold.Result.Elements)
		}

		// Warm fallback reuses mutation-cached scrollable set: 0 querySelectorAll('*') calls!
		warm := page.runInstrumentedCollect(t, map[string]any{"maxElements": 50})
		if len(warm.Result.Elements) != 3 {
			t.Fatalf("expected 3 elements on warm cross-origin fallback, got %d", len(warm.Result.Elements))
		}
		if warm.Counts.QuerySelectorAllStar != 0 {
			t.Fatalf("expected 0 querySelectorAll('*') calls on warm cross-origin fallback, got %d", warm.Counts.QuerySelectorAllStar)
		}

		// Role-targeted query on cross-origin page (roles: ["region"]) avoids '*' even after cache reset.
		page.eval(t, `delete globalThis[Symbol.for('chrome-control.observation')]`, nil)
		_ = page.runInstrumentedCollect(t, map[string]any{"maxElements": 50, "roles": []string{"button"}}) // prime shadow cache
		regionRes := page.runInstrumentedCollect(t, map[string]any{"maxElements": 50, "roles": []string{"region"}})
		if len(regionRes.Result.Elements) != 1 || regionRes.Result.Elements[0]["name"] != "Cross Origin Region" {
			t.Fatalf("expected Cross Origin Region for roles=[region], got %#v", regionRes.Result.Elements)
		}
		if regionRes.Counts.QuerySelectorAllStar != 0 {
			t.Fatalf("expected 0 querySelectorAll('*') calls for roles=[region] on cross-origin page, got %d", regionRes.Counts.QuerySelectorAllStar)
		}

		// Mutate DOM to add a new cross-origin scrollable -> fallback cache invalidates and discovers it.
		page.eval(t, `(() => {
			const d = document.createElement('div');
			d.className = 'xo-scroll';
			d.innerHTML = '<div class="xo-inner">Cross Origin Added</div>';
			document.body.appendChild(d);
		})()`, nil)
		afterMut := page.runInstrumentedCollect(t, map[string]any{"maxElements": 50})
		if len(afterMut.Result.Elements) != 4 {
			t.Fatalf("expected 4 elements after cross-origin DOM mutation, got %d (%#v)", len(afterMut.Result.Elements), afterMut.Result.Elements)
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

func buildStage3BenchHTML(totalNodes int) string {
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html><head><title>Stage 3 Bench</title><style>
		body { margin: 0; font: 12px/1.2 sans-serif; }
		.row { padding: 1px 4px; }
		.scroll-panel { width: 220px; height: 40px; overflow-y: auto; border: 1px solid #ccc; }
		.scroll-inner { height: 140px; }
		.offscreen-btn { position: absolute; top: 5000px; left: 0; }
	</style></head><body><main id="app">`)
	for i := 0; i < 30; i++ {
		cls := ""
		if i >= 10 {
			cls = ` class="offscreen-btn"`
		}
		label := fmt.Sprintf("Action %d", i)
		if i == 2 || i == 5 {
			label = fmt.Sprintf("Save Item %d", i)
		}
		fmt.Fprintf(&sb, `<button id="b%d"%s>%s</button>`, i, cls, label)
	}
	for i := 0; i < 3; i++ {
		fmt.Fprintf(&sb, `<div id="sp%d" class="scroll-panel"><div class="scroll-inner">Scroll Panel %d content</div></div>`, i, i)
	}
	remaining := totalNodes - 45
	if remaining < 0 {
		remaining = 0
	}
	for i := 0; i < remaining; i++ {
		fmt.Fprintf(&sb, `<div class="row">Row %d text</div>`, i)
	}
	sb.WriteString(`</main></body></html>`)
	return sb.String()
}

func TestCollectDOMStage3Benchmark(t *testing.T) {
	if os.Getenv("CHROME_DOM_BENCH") != "1" {
		t.Skip("set CHROME_DOM_BENCH=1 to run headless Chrome Stage 3 scaling benchmark")
	}

	sizes := []int{5000, 15000}
	scenarios := []struct {
		name string
		opts map[string]any
	}{
		{"unfiltered_30btn", map[string]any{"maxElements": 80}},
		{"viewport_only", map[string]any{"maxElements": 80, "viewportOnly": true}},
		{"filter_save", map[string]any{"maxElements": 80, "filter": "Save"}},
		{"roles_button", map[string]any{"maxElements": 80, "roles": []string{"button"}}},
	}

	for _, n := range sizes {
		html := buildStage3BenchHTML(n)
		page := startHeadlessChromePage(t, html)
		var actualNodes int
		page.eval(t, `document.querySelectorAll('*').length`, &actualNodes)

		for _, sc := range scenarios {
			t.Run(fmt.Sprintf("nodes_%d/%s", n, sc.name), func(t *testing.T) {
				page.eval(t, `delete globalThis[Symbol.for('chrome-control.observation')]`, nil)
				cold := page.runInstrumentedCollect(t, sc.opts)
				if cold.Result.Stamp != cold.ObsStamp {
					t.Fatalf("cold stamp mismatch: %q != %q", cold.Result.Stamp, cold.ObsStamp)
				}
				warm := page.runInstrumentedCollect(t, sc.opts)
				if warm.Result.Stamp != warm.ObsStamp {
					t.Fatalf("warm stamp mismatch: %q != %q", warm.Result.Stamp, warm.ObsStamp)
				}

				optsJSON, _ := json.Marshal(sc.opts)
				benchExpr := fmt.Sprintf(`(() => {
					const fn = %s;
					const opts = %s;
					for (let i = 0; i < 2; i++) fn(opts);
					const times = [];
					for (let i = 0; i < 7; i++) {
						const t0 = performance.now();
						fn(opts);
						times.push(performance.now() - t0);
					}
					return times;
				})()`, dom.CollectDOMJS, string(optsJSON))
				var times []float64
				page.eval(t, benchExpr, &times)
				slices.Sort(times)
				median := times[len(times)/2]

				t.Logf("nodes=%d scenario=%s median=%.2fms elements=%d cold_qsaStar=%d cold_scrollReads=%d warm_qsaStar=%d warm_scrollReads=%d styleCalls=%d",
					actualNodes, sc.name, median, len(warm.Result.Elements),
					cold.Counts.QuerySelectorAllStar, cold.Counts.ScrollPropReads,
					warm.Counts.QuerySelectorAllStar, warm.Counts.ScrollPropReads,
					warm.Counts.GetComputedStyle)
			})
		}
	}
}

type instrumentedWaitResult struct {
	Result bool `json:"result"`
	Counts struct {
		BodyInnerText         int `json:"bodyInnerText"`
		ShadowInnerText       int `json:"shadowInnerText"`
		GetBoundingClientRect int `json:"getBoundingClientRect"`
		CheckVisibility       int `json:"checkVisibility"`
		QuerySelectorAllStar  int `json:"querySelectorAllStar"`
	} `json:"counts"`
}

func (p *chromeTestPage) runInstrumentedWait(t *testing.T, cond map[string]any) instrumentedWaitResult {
	t.Helper()
	condJSON, err := json.Marshal(cond)
	if err != nil {
		t.Fatalf("marshal cond: %v", err)
	}
	expr := fmt.Sprintf(`(() => {
		const counts = {
			bodyInnerText: 0,
			shadowInnerText: 0,
			getBoundingClientRect: 0,
			checkVisibility: 0,
			querySelectorAllStar: 0,
		};
		const origRect = Element.prototype.getBoundingClientRect;
		const origVis = Element.prototype.checkVisibility;
		const origDocQSA = Document.prototype.querySelectorAll;
		const origShadowQSA = ShadowRoot.prototype.querySelectorAll;
		const innerTextDesc = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'innerText');

		Element.prototype.getBoundingClientRect = function() {
			counts.getBoundingClientRect++;
			return origRect.apply(this, arguments);
		};
		if (origVis) {
			Element.prototype.checkVisibility = function() {
				counts.checkVisibility++;
				return origVis.apply(this, arguments);
			};
		}
		Document.prototype.querySelectorAll = function(sel) {
			if (sel === '*') counts.querySelectorAllStar++;
			return origDocQSA.apply(this, arguments);
		};
		ShadowRoot.prototype.querySelectorAll = function(sel) {
			if (sel === '*') counts.querySelectorAllStar++;
			return origShadowQSA.apply(this, arguments);
		};
		Object.defineProperty(HTMLElement.prototype, 'innerText', {
			configurable: true,
			get() {
				if (this === document.body) counts.bodyInnerText++;
				if (this.getRootNode() instanceof ShadowRoot) counts.shadowInnerText++;
				return innerTextDesc.get.call(this);
			},
			set(v) { return innerTextDesc.set.call(this, v); }
		});
		try {
			const result = (%s)(%s);
			return { result, counts };
		} finally {
			Element.prototype.getBoundingClientRect = origRect;
			if (origVis) Element.prototype.checkVisibility = origVis;
			Document.prototype.querySelectorAll = origDocQSA;
			ShadowRoot.prototype.querySelectorAll = origShadowQSA;
			Object.defineProperty(HTMLElement.prototype, 'innerText', innerTextDesc);
		}
	})()`, dom.WaitForCheckJS, string(condJSON))

	var out instrumentedWaitResult
	p.eval(t, expr, &out)
	return out
}

func TestWaitForCheckJSMarkers(t *testing.T) {
	if strings.Contains(dom.WaitForCheckJS, "chrome-control.observation") {
		t.Fatalf("WaitForCheckJS must not contain 'chrome-control.observation' (used by mock CDP handlers to identify CollectDOMJS)")
	}
	if !strings.Contains(dom.WaitForCheckJS, "chrome-control.wait") {
		t.Fatalf("WaitForCheckJS must use 'chrome-control.wait' symbol key")
	}
	if !strings.Contains(dom.WaitForCheckJS, "queryShadow(selector)") {
		t.Fatalf("WaitForCheckJS must retain 'queryShadow(selector)'")
	}
	if !strings.Contains(dom.WaitForCheckJS, "el.shadowRoot.querySelector(sel)") {
		t.Fatalf("WaitForCheckJS must retain 'el.shadowRoot.querySelector(sel)'")
	}
}

func TestWaitForCheckJSChromeBehaviorAndShortCircuit(t *testing.T) {
	html := `<!doctype html><html><head><title>Wait Test</title><style>
		.hidden { display: none; }
		.zero { width: 0; height: 0; overflow: hidden; }
		.upper { text-transform: uppercase; }
	</style></head><body>
		<main>
			<p id="visible-text">Light DOM Ready</p>
			<div class="upper">transformed banner</div>
			<p id="ws-text">multi    
    space</p>
			<div id="hidden-text" class="hidden">Hidden Secret Text</div>
			<button id="btn-ok">Submit</button>
			<button id="btn-disabled" disabled>Disabled</button>
			<button id="btn-aria-disabled" aria-disabled="true">Aria Disabled</button>
			<div inert><button id="btn-inert">Inert</button></div>
			<div id="box-hidden" class="hidden">Hidden Box</div>
			<div id="box-zero" class="zero"></div>
		</main>
	</body></html>`

	page := startHeadlessChromePage(t, html)

	t.Run("url_short_circuits_before_text_and_selector", func(t *testing.T) {
		res := page.runInstrumentedWait(t, map[string]any{
			"url":      "/never-matches",
			"text":     "Light DOM Ready",
			"selector": "#btn-ok",
		})
		if res.Result {
			t.Fatalf("expected false for mismatched URL")
		}
		if res.Counts.BodyInnerText != 0 {
			t.Fatalf("expected 0 body.innerText reads on URL mismatch, got %d", res.Counts.BodyInnerText)
		}
		if res.Counts.GetBoundingClientRect != 0 {
			t.Fatalf("expected 0 getBoundingClientRect calls on URL mismatch, got %d", res.Counts.GetBoundingClientRect)
		}
		if res.Counts.QuerySelectorAllStar != 0 {
			t.Fatalf("expected 0 querySelectorAll('*') calls on URL mismatch, got %d", res.Counts.QuerySelectorAllStar)
		}

		okRes := page.runInstrumentedWait(t, map[string]any{
			"url": "http://127.0.0.1",
		})
		if !okRes.Result {
			t.Fatalf("expected true for matching URL")
		}
	})

	t.Run("selector_states_and_attached_skips_layout", func(t *testing.T) {
		// attached on hidden element: true and skips layout/visibility calls.
		att := page.runInstrumentedWait(t, map[string]any{
			"selector": "#box-hidden",
			"state":    "attached",
		})
		if !att.Result {
			t.Fatalf("expected attached=true for hidden DOM element")
		}
		if att.Counts.GetBoundingClientRect != 0 || att.Counts.CheckVisibility != 0 {
			t.Fatalf("expected attached state to skip layout/visibility checks, got rect=%d vis=%d",
				att.Counts.GetBoundingClientRect, att.Counts.CheckVisibility)
		}

		// selector mismatch short-circuits before text evaluation.
		miss := page.runInstrumentedWait(t, map[string]any{
			"selector": "#does-not-exist",
			"text":     "Light DOM Ready",
		})
		if miss.Result {
			t.Fatalf("expected false for missing selector")
		}
		if miss.Counts.BodyInnerText != 0 {
			t.Fatalf("expected 0 body.innerText reads when selector fails, got %d", miss.Counts.BodyInnerText)
		}

		cases := []struct {
			selector string
			state    string
			want     bool
		}{
			{"#btn-ok", "visible", true},
			{"#btn-ok", "enabled", true},
			{"#btn-ok", "hidden", false},
			{"#btn-ok", "attached", true},
			{"#box-hidden", "visible", false},
			{"#box-hidden", "hidden", true},
			{"#box-hidden", "enabled", false},
			{"#box-zero", "visible", false},
			{"#box-zero", "hidden", true},
			{"#does-not-exist", "hidden", true},
			{"#does-not-exist", "attached", false},
			{"#btn-disabled", "visible", true},
			{"#btn-disabled", "enabled", false},
			{"#btn-aria-disabled", "enabled", false},
			{"#btn-inert", "enabled", false},
		}
		for _, tc := range cases {
			r := page.runInstrumentedWait(t, map[string]any{
				"selector": tc.selector,
				"state":    tc.state,
			})
			if r.Result != tc.want {
				t.Errorf("selector=%q state=%q: got %v, want %v", tc.selector, tc.state, r.Result, tc.want)
			}
		}
	})

	t.Run("textContent_precheck_and_css_semantics", func(t *testing.T) {
		// Absent text excluded by textContent pre-check -> 0 innerText reads.
		absent := page.runInstrumentedWait(t, map[string]any{
			"text": "Order Confirmation #99999",
		})
		if absent.Result {
			t.Fatalf("expected false for absent text")
		}
		if absent.Counts.BodyInnerText != 0 {
			t.Fatalf("expected 0 body.innerText reads when textContent pre-check excludes match, got %d", absent.Counts.BodyInnerText)
		}

		// text_absent excluded by textContent pre-check -> true with 0 innerText reads.
		absentOK := page.runInstrumentedWait(t, map[string]any{
			"text_absent": "Spinner Loading #99999",
		})
		if !absentOK.Result {
			t.Fatalf("expected true for absent text_absent")
		}
		if absentOK.Counts.BodyInnerText != 0 {
			t.Fatalf("expected 0 body.innerText reads when textContent pre-check excludes text_absent, got %d", absentOK.Counts.BodyInnerText)
		}

		// CSS text-transform: uppercase.
		upper := page.runInstrumentedWait(t, map[string]any{
			"text": "TRANSFORMED BANNER",
		})
		if !upper.Result {
			t.Fatalf("expected true for CSS text-transform uppercase match")
		}

		// Collapsed whitespace.
		ws := page.runInstrumentedWait(t, map[string]any{
			"text": "multi space",
		})
		if !ws.Result {
			t.Fatalf("expected true for collapsed whitespace match")
		}

		// display: none text is present in textContent but excluded from innerText.
		hiddenText := page.runInstrumentedWait(t, map[string]any{
			"text": "Hidden Secret Text",
		})
		if hiddenText.Result {
			t.Fatalf("expected false for display:none text")
		}
		hiddenAbsent := page.runInstrumentedWait(t, map[string]any{
			"text_absent": "Hidden Secret Text",
		})
		if !hiddenAbsent.Result {
			t.Fatalf("expected true for text_absent on display:none text")
		}

		// Empty string edge cases.
		if !page.runInstrumentedWait(t, map[string]any{"text": ""}).Result {
			t.Fatalf("expected true for empty text")
		}
		if page.runInstrumentedWait(t, map[string]any{"text_absent": ""}).Result {
			t.Fatalf("expected false for empty text_absent")
		}

		// In-place characterData mutation invalidates cached textContent immediately.
		page.eval(t, `document.getElementById('visible-text').firstChild.data = 'Updated Via CharacterData'`, nil)
		charDataRes := page.runInstrumentedWait(t, map[string]any{
			"text": "Updated Via CharacterData",
		})
		if !charDataRes.Result {
			t.Fatalf("expected true after in-place characterData mutation")
		}
		// Restore original text for subsequent subtests.
		page.eval(t, `document.getElementById('visible-text').firstChild.data = 'Light DOM Ready'`, nil)

		// Unhiding a display:none element via style attribute (no childList/characterData) still matches.
		page.eval(t, `document.getElementById('hidden-text').style.display = 'block'`, nil)
		unhidden := page.runInstrumentedWait(t, map[string]any{
			"text": "Hidden Secret Text",
		})
		if !unhidden.Result {
			t.Fatalf("expected true after unhiding previously display:none text via style change")
		}
		page.eval(t, `document.getElementById('hidden-text').style.display = ''`, nil)
	})

	t.Run("shadow_host_cache_and_dynamic_open_shadow_roots", func(t *testing.T) {
		// Prime cache (may already be primed by earlier subtests).
		_ = page.runInstrumentedWait(t, map[string]any{"selector": "#missing-shadow"})

		// Dirty layout via style attribute change (no childList mutation) -> 0 querySelectorAll('*') scans.
		page.eval(t, `document.getElementById('btn-ok').style.marginLeft = '4px'`, nil)
		cached := page.runInstrumentedWait(t, map[string]any{"selector": "#missing-shadow"})
		if cached.Result {
			t.Fatalf("expected false for missing selector on no-shadow page")
		}
		if cached.Counts.QuerySelectorAllStar != 0 {
			t.Fatalf("expected 0 querySelectorAll('*') scans when no childList mutations occurred, got %d", cached.Counts.QuerySelectorAllStar)
		}

		// Dynamically append an open shadow host with a nested open shadow root.
		page.eval(t, `(() => {
			const host = document.createElement('div');
			host.id = 'dyn-host';
			const sr = host.attachShadow({ mode: 'open' });
			sr.innerHTML = '<div id="outer-shadow">Outer Shadow Text</div><div id="nested-host"></div>';
			const nested = sr.getElementById('nested-host').attachShadow({ mode: 'open' });
			nested.innerHTML = '<button id="nested-btn">Nested Shadow Button</button>';
			document.body.appendChild(host);
		})()`, nil)

		// Cache invalidated by childList -> nested shadow selector & shadow text found.
		nestedSel := page.runInstrumentedWait(t, map[string]any{
			"selector": "#nested-btn",
			"state":    "enabled",
		})
		if !nestedSel.Result {
			t.Fatalf("expected true for dynamically attached nested open shadow selector")
		}

		shadowText := page.runInstrumentedWait(t, map[string]any{
			"text": "Nested Shadow Button",
		})
		if !shadowText.Result {
			t.Fatalf("expected true for text inside dynamically attached nested open shadow root")
		}
		if shadowText.Counts.ShadowInnerText == 0 {
			t.Fatalf("expected shadow innerText scan for shadow-only text")
		}

		shadowAbsent := page.runInstrumentedWait(t, map[string]any{
			"text_absent": "Outer Shadow Text",
		})
		if shadowAbsent.Result {
			t.Fatalf("expected false for text_absent when text exists in shadow DOM")
		}

		// Light DOM match short-circuits shadow text scans for both text and text_absent.
		lightText := page.runInstrumentedWait(t, map[string]any{
			"text": "Light DOM Ready",
		})
		if !lightText.Result {
			t.Fatalf("expected true for light DOM text")
		}
		if lightText.Counts.ShadowInnerText != 0 {
			t.Fatalf("expected 0 shadow innerText reads when text matches in light DOM, got %d", lightText.Counts.ShadowInnerText)
		}

		lightAbsent := page.runInstrumentedWait(t, map[string]any{
			"text_absent": "Light DOM Ready",
		})
		if lightAbsent.Result {
			t.Fatalf("expected false for text_absent when text matches in light DOM")
		}
		if lightAbsent.Counts.ShadowInnerText != 0 {
			t.Fatalf("expected 0 shadow innerText reads when text_absent matches in light DOM, got %d", lightAbsent.Counts.ShadowInnerText)
		}
	})
}

func TestWaitForCheckJSChromeBenchmark(t *testing.T) {
	if os.Getenv("CHROME_DOM_BENCH") != "1" {
		t.Skip("set CHROME_DOM_BENCH=1 to run headless Chrome WaitForCheckJS benchmark")
	}

	var sb strings.Builder
	sb.WriteString(`<!doctype html><html><head><title>Wait Bench</title><style>.row{padding:2px;font-size:12px;}</style></head><body><div id="root">`)
	// 4,992 rows + html, head, title, style, body, div#root = ~4,998 elements (~4,996 elements).
	for i := 0; i < 4990; i++ {
		fmt.Fprintf(&sb, `<div class="row" id="r%d">Item %d description text for DOM polling benchmark</div>`, i, i)
	}
	sb.WriteString(`</div></body></html>`)

	page := startHeadlessChromePage(t, sb.String())

	var elCount int
	page.eval(t, `document.querySelectorAll('*').length`, &elCount)

	runBench := func(name string, cond map[string]any) float64 {
		condJSON, _ := json.Marshal(cond)
		expr := fmt.Sprintf(`(() => {
			const fn = %s;
			const cond = %s;
			const root = document.getElementById('root');
			// Warm up 1 poll to initialize tracker if needed, then measure 50 polls with dirty layout.
			let total = 0;
			for (let i = 0; i < 50; i++) {
				root.style.paddingLeft = (i %% 2) + 'px';
				const t0 = performance.now();
				fn(cond);
				total += performance.now() - t0;
			}
			return total / 50;
		})()`, dom.WaitForCheckJS, string(condJSON))
		var avgMS float64
		page.eval(t, expr, &avgMS)
		t.Logf("elements=%d scenario=%s avg=%.4f ms/poll (50 polls=%.2f ms)", elCount, name, avgMS, avgMS*50)
		return avgMS
	}

	urlTextMS := runBench("url_mismatch_plus_text", map[string]any{
		"url":  "/checkout/complete",
		"text": "Order Confirmed",
	})
	absentTextMS := runBench("absent_text_dirty_layout", map[string]any{
		"text": "Order Confirmed",
	})
	unattachedSelMS := runBench("unattached_selector", map[string]any{
		"selector": "#confirmation-banner",
		"state":    "visible",
	})

	if urlTextMS >= 0.10 {
		t.Errorf("url+text mismatch avg=%.4f ms/poll exceeds 0.10 ms/poll target", urlTextMS)
	}
	if absentTextMS >= 0.25 {
		t.Errorf("absent text avg=%.4f ms/poll exceeds 0.25 ms/poll target", absentTextMS)
	}
	if unattachedSelMS >= 0.10 {
		t.Errorf("unattached selector avg=%.4f ms/poll exceeds 0.10 ms/poll target", unattachedSelMS)
	}
}
func TestObservationStampTextHashCaching(t *testing.T) {
	t.Run("zero_text_reads_on_unchanged_full_document_and_compact_tracker", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString(`<!doctype html><html><head><title>Stamp Cache</title></head><body><main>`)
		for i := 0; i < 60; i++ {
			fmt.Fprintf(&sb, `<p>Paragraph %d with repeated prose content for full document text hashing verification.</p>`, i)
		}
		sb.WriteString(`<button id="b1">Action</button><div id="host"></div><script>
			const sr = document.getElementById('host').attachShadow({ mode: 'open' });
			sr.innerHTML = '<p>Shadow paragraph one</p><button id="sb1">Shadow Action</button>';
		</script></main></body></html>`)

		page := startHeadlessChromePage(t, sb.String())
		res := page.runInstrumentedCollect(t, map[string]any{"maxElements": 50})
		if res.Result.Stamp != res.ObsStamp {
			t.Fatalf("stamp mismatch: CollectDOMJS=%q ObservationStampJS=%q", res.Result.Stamp, res.ObsStamp)
		}
		if res.ObsCounts.BodyInnerText != 0 {
			t.Fatalf("expected 0 document.body.innerText reads during unchanged ObservationStampJS, got %d", res.ObsCounts.BodyInnerText)
		}
		if res.ObsCounts.ShadowInnerText != 0 {
			t.Fatalf("expected 0 shadow innerText reads during unchanged ObservationStampJS, got %d", res.ObsCounts.ShadowInnerText)
		}

		// Verify tracker does not retain large raw page text strings.
		var trackerInfo struct {
			HasDigest bool `json:"hasDigest"`
			DigestLen int  `json:"digestLen"`
			FullDoc   bool `json:"fullDoc"`
			MaxStrLen int  `json:"maxStrLen"`
		}
		page.eval(t, `(() => {
			const tracker = globalThis[Symbol.for('chrome-control.observation')];
			let maxStrLen = 0;
			for (const v of Object.values(tracker || {})) {
				if (typeof v === 'string' && v.length > maxStrLen) maxStrLen = v.length;
			}
			return {
				hasDigest: typeof tracker?.textDigest === 'string' && tracker.textDigest.length > 0,
				digestLen: typeof tracker?.textDigest === 'string' ? tracker.textDigest.length : 0,
				fullDoc: Boolean(tracker?.fullDocument),
				maxStrLen,
			};
		})()`, &trackerInfo)
		if !trackerInfo.HasDigest || trackerInfo.DigestLen > 16 {
			t.Fatalf("expected compact textDigest on tracker, got %+v", trackerInfo)
		}
		if !trackerInfo.FullDoc {
			t.Fatalf("expected tracker.fullDocument=true for full-document capture")
		}
		if trackerInfo.MaxStrLen > 64 {
			t.Fatalf("tracker retained a large string of length %d; expected O(1) metadata only", trackerInfo.MaxStrLen)
		}
	})

	t.Run("dom_mutation_returns_mismatch_without_text_reads", func(t *testing.T) {
		html := `<!doctype html><html><head><title>Mutate</title></head><body>
			<p id="p1">Initial text</p>
			<button id="b1">Click</button>
			<div id="host"></div>
			<script>
				const sr = document.getElementById('host').attachShadow({ mode: 'open' });
				sr.innerHTML = '<p id="sp">Shadow text</p><button>Shadow Btn</button>';
			</script>
		</body></html>`
		page := startHeadlessChromePage(t, html)
		init := page.runInstrumentedCollect(t, map[string]any{"maxElements": 20})

		var mutRes struct {
			Stamp           string `json:"stamp"`
			BodyInnerText   int    `json:"bodyInnerText"`
			ShadowInnerText int    `json:"shadowInnerText"`
		}
		// Synchronous DOM mutation followed immediately by ObservationStampJS (relies on takeRecords flush).
		page.eval(t, fmt.Sprintf(`(() => {
			let bodyInnerText = 0, shadowInnerText = 0;
			const desc = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'innerText');
			Object.defineProperty(HTMLElement.prototype, 'innerText', {
				configurable: true,
				get() {
					if (this === document.body) bodyInnerText++;
					if (this.getRootNode() instanceof ShadowRoot) shadowInnerText++;
					return desc.get.call(this);
				},
				set(v) { return desc.set.call(this, v); }
			});
			try {
				document.getElementById('p1').textContent = 'Mutated text';
				const stamp = (%s)();
				return { stamp, bodyInnerText, shadowInnerText };
			} finally {
				Object.defineProperty(HTMLElement.prototype, 'innerText', desc);
			}
		})()`, dom.ObservationStampJS), &mutRes)
		if mutRes.Stamp == "" || mutRes.Stamp == init.Result.Stamp {
			t.Fatalf("expected distinct non-empty stamp after DOM mutation, got %q (initial %q)", mutRes.Stamp, init.Result.Stamp)
		}
		if mutRes.BodyInnerText != 0 {
			t.Fatalf("expected 0 document.body.innerText reads on mutated revision, got %d", mutRes.BodyInnerText)
		}
		if mutRes.ShadowInnerText != 0 {
			t.Fatalf("expected 0 shadow innerText reads on mutated revision, got %d", mutRes.ShadowInnerText)
		}

		// Re-collect and verify shadow DOM mutation also invalidates with zero text reads.
		re := page.runInstrumentedCollect(t, map[string]any{"maxElements": 20})
		page.eval(t, fmt.Sprintf(`(() => {
			let bodyInnerText = 0, shadowInnerText = 0;
			const desc = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'innerText');
			Object.defineProperty(HTMLElement.prototype, 'innerText', {
				configurable: true,
				get() {
					if (this === document.body) bodyInnerText++;
					if (this.getRootNode() instanceof ShadowRoot) shadowInnerText++;
					return desc.get.call(this);
				},
				set(v) { return desc.set.call(this, v); }
			});
			try {
				document.getElementById('host').shadowRoot.getElementById('sp').textContent = 'Shadow mutated';
				const stamp = (%s)();
				return { stamp, bodyInnerText, shadowInnerText };
			} finally {
				Object.defineProperty(HTMLElement.prototype, 'innerText', desc);
			}
		})()`, dom.ObservationStampJS), &mutRes)
		if mutRes.Stamp == "" || mutRes.Stamp == re.Result.Stamp {
			t.Fatalf("expected distinct non-empty stamp after shadow DOM mutation, got %q (initial %q)", mutRes.Stamp, re.Result.Stamp)
		}
		if mutRes.BodyInnerText != 0 || mutRes.ShadowInnerText != 0 {
			t.Fatalf("expected 0 text reads after shadow mutation, got body=%d shadow=%d", mutRes.BodyInnerText, mutRes.ShadowInnerText)
		}
	})

	t.Run("non_dom_mutation_live_state_changes_detected_without_text_reads", func(t *testing.T) {
		html := `<!doctype html><html><head><title>Live State</title><style>
			body { height: 3000px; }
		</style></head><body>
			<input id="inp" type="text" value="alpha" />
			<input id="cb" type="checkbox" />
			<button id="btn">Go</button>
		</body></html>`
		page := startHeadlessChromePage(t, html)
		init := page.runInstrumentedCollect(t, map[string]any{"maxElements": 20})
		if init.Result.Stamp != init.ObsStamp {
			t.Fatalf("initial stamp mismatch: %q vs %q", init.Result.Stamp, init.ObsStamp)
		}

		evalStampWithCounts := func(setupJS string) (string, int) {
			var res struct {
				Stamp         string `json:"stamp"`
				BodyInnerText int    `json:"bodyInnerText"`
			}
			page.eval(t, fmt.Sprintf(`(() => {
				let bodyInnerText = 0;
				const desc = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'innerText');
				Object.defineProperty(HTMLElement.prototype, 'innerText', {
					configurable: true,
					get() {
						if (this === document.body) bodyInnerText++;
						return desc.get.call(this);
					},
					set(v) { return desc.set.call(this, v); }
				});
				try {
					%s
					return { stamp: (%s)(), bodyInnerText };
				} finally {
					Object.defineProperty(HTMLElement.prototype, 'innerText', desc);
				}
			})()`, setupJS, dom.ObservationStampJS), &res)
			return res.Stamp, res.BodyInnerText
		}

		// 1. Programmatic input.value change
		s1, reads := evalStampWithCounts(`document.getElementById('inp').value = 'beta';`)
		if s1 == init.Result.Stamp {
			t.Fatalf("expected stamp change after programmatic input.value update")
		}
		if reads != 0 {
			t.Fatalf("expected 0 body.innerText reads on input.value update, got %d", reads)
		}

		// 2. Programmatic checkbox.checked change
		s2, reads := evalStampWithCounts(`document.getElementById('cb').checked = true;`)
		if s2 == s1 {
			t.Fatalf("expected stamp change after programmatic checkbox.checked update")
		}
		if reads != 0 {
			t.Fatalf("expected 0 body.innerText reads on checkbox.checked update, got %d", reads)
		}

		// 3. Window scroll change
		s3, reads := evalStampWithCounts(`window.scrollTo(0, 400);`)
		if s3 == s2 {
			t.Fatalf("expected stamp change after window.scrollTo")
		}
		if reads != 0 {
			t.Fatalf("expected 0 body.innerText reads on window scroll, got %d", reads)
		}

		// 4. Viewport resize via CDP Emulation.setDeviceMetricsOverride
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := page.client.Call(ctx, page.sessionID, "Emulation.setDeviceMetricsOverride", map[string]any{
			"width":             640,
			"height":            480,
			"deviceScaleFactor": 1,
			"mobile":            false,
		}, nil); err != nil {
			t.Fatalf("Emulation.setDeviceMetricsOverride: %v", err)
		}
		s4, reads := evalStampWithCounts(``)
		if s4 == s3 {
			t.Fatalf("expected stamp change after viewport resize")
		}
		if reads != 0 {
			t.Fatalf("expected 0 body.innerText reads on viewport resize, got %d", reads)
		}
	})

	t.Run("scoped_capture_detects_outside_body_text_change", func(t *testing.T) {
		html := `<!doctype html><html><body>
			<p id="outside">Outside original</p>
			<section id="panel"><p>Inside</p><button>Panel Btn</button></section>
		</body></html>`
		page := startHeadlessChromePage(t, html)
		res := page.runInstrumentedCollect(t, map[string]any{
			"maxElements": 20,
			"scope":       "#panel",
		})
		if res.Result.Stamp != res.ObsStamp {
			t.Fatalf("scoped stamp mismatch: %q vs %q", res.Result.Stamp, res.ObsStamp)
		}

		var afterOutside string
		page.eval(t, fmt.Sprintf(`(() => {
			document.getElementById('outside').textContent = 'Outside changed';
			return (%s)();
		})()`, dom.ObservationStampJS), &afterOutside)
		if afterOutside == res.Result.Stamp {
			t.Fatalf("expected scoped ObservationStampJS to detect text change outside scopedRoot")
		}
	})
}

func TestObservationStampChromeBenchmark(t *testing.T) {
	if os.Getenv("CHROME_DOM_BENCH") != "1" {
		t.Skip("set CHROME_DOM_BENCH=1 to run headless Chrome ObservationStampJS benchmark")
	}

	// Build text fixtures of ~18 KB, ~200 KB, and ~1,240 KB.
	targetsKB := []int{18, 200, 1240}
	chunk := "The quick brown fox jumps over the lazy dog while observing DOM state across frames. "
	for _, kb := range targetsKB {
		t.Run(fmt.Sprintf("text_%dKB", kb), func(t *testing.T) {
			var sb strings.Builder
			sb.WriteString(`<!doctype html><html><head><title>Stamp Bench</title></head><body><div id="controls">`)
			for i := 0; i < 80; i++ {
				fmt.Fprintf(&sb, `<button id="b%d">Button %d</button>`, i, i)
			}
			sb.WriteString(`</div><article id="content">`)
			targetBytes := kb * 1024
			para := strings.Repeat(chunk, 12) // ~1 KB per paragraph
			for written := 0; written < targetBytes; written += len(para) {
				sb.WriteString("<p>")
				sb.WriteString(para)
				sb.WriteString("</p>\n")
			}
			sb.WriteString(`</article><div id="host"></div><script>
				const sr = document.getElementById('host').attachShadow({ mode: 'open' });
				sr.innerHTML = '<p>Shadow benchmark text</p><button>Shadow Btn</button>';
			</script></body></html>`)

			page := startHeadlessChromePage(t, sb.String())
			res := page.runInstrumentedCollect(t, map[string]any{"maxElements": 160})
			if res.Result.Stamp != res.ObsStamp {
				t.Fatalf("stamp mismatch: %q vs %q", res.Result.Stamp, res.ObsStamp)
			}

			benchExpr := fmt.Sprintf(`(() => {
				const collect = %s;
				const stamp = %s;
				collect({ maxElements: 160 });
				for (let i = 0; i < 3; i++) stamp();
				const stampTimes = [];
				for (let i = 0; i < 15; i++) {
					const t0 = performance.now();
					stamp();
					stampTimes.push(performance.now() - t0);
				}
				const collectTimes = [];
				for (let i = 0; i < 5; i++) {
					const t0 = performance.now();
					collect({ maxElements: 160 });
					collectTimes.push(performance.now() - t0);
				}
				return { stampTimes, collectTimes, textLen: document.body.innerText.length };
			})()`, dom.CollectDOMJS, dom.ObservationStampJS)
			var bench struct {
				StampTimes   []float64 `json:"stampTimes"`
				CollectTimes []float64 `json:"collectTimes"`
				TextLen      int       `json:"textLen"`
			}
			page.eval(t, benchExpr, &bench)
			slices.Sort(bench.StampTimes)
			slices.Sort(bench.CollectTimes)
			stampMedian := bench.StampTimes[len(bench.StampTimes)/2]
			collectMedian := bench.CollectTimes[len(bench.CollectTimes)/2]
			t.Logf("textLen=%dB (~%dKB): ObservationStampJS median=%.3fms CollectDOMJS median=%.3fms obsBodyInnerText=%d obsShadowInnerText=%d",
				bench.TextLen, bench.TextLen/1024, stampMedian, collectMedian, res.ObsCounts.BodyInnerText, res.ObsCounts.ShadowInnerText)
			if kb == 1240 && stampMedian >= 1.5 {
				t.Errorf("1240KB ObservationStampJS median=%.3fms exceeds 1.5ms target", stampMedian)
			}
		})
	}
}

func TestCollectDOMZeroBudgetFastPath(t *testing.T) {
	t.Run("zero_elements_and_zero_text_preserves_metadata_and_retains_no_nodes", func(t *testing.T) {
		html := `<!doctype html><html><head><title>Zero Budget</title></head><body>
			<div class="g-recaptcha"></div>
			<section id="target">
				<p>Hello world from a rich frame with interactive controls.</p>
				<button id="b1">First</button>
				<button id="b2">Second</button>
				<button id="b3">Third</button>
			</section>
		</body></html>`
		page := startHeadlessChromePage(t, html)

		// First collect with positive budget so tracker.nodes is populated.
		initial := page.runInstrumentedCollect(t, map[string]any{"maxElements": 10, "maxText": 200})
		if len(initial.Result.Elements) != 3 {
			t.Fatalf("expected 3 initial elements, got %d", len(initial.Result.Elements))
		}

		// Now collect with maxElements=0, maxText=0 and verify zero retention + full metadata.
		var raw struct {
			Result struct {
				Stamp             string           `json:"stamp"`
				Title             string           `json:"title"`
				Text              string           `json:"text"`
				TextTruncated     bool             `json:"text_truncated"`
				Elements          []map[string]any `json:"elements"`
				ElementsTruncated bool             `json:"elements_truncated"`
				ScopeMatched      *bool            `json:"scope_matched"`
				Challenge         map[string]any   `json:"challenge"`
			} `json:"result"`
			ObsStamp  string `json:"obsStamp"`
			NodeCount int    `json:"nodeCount"`
			RectCount int    `json:"rectCount"`
		}
		expr := fmt.Sprintf(`(() => {
			let rectCount = 0;
			const origRect = Element.prototype.getBoundingClientRect;
			Element.prototype.getBoundingClientRect = function() {
				rectCount++;
				return origRect.apply(this, arguments);
			};
			try {
				const result = (%s)({ maxElements: 0, maxText: 0, scope: '#target' });
				const tracker = globalThis[Symbol.for('chrome-control.observation')];
				const nodeCount = Array.isArray(tracker?.nodes) ? tracker.nodes.length : -1;
				const obsStamp = (%s)();
				return { result, obsStamp, nodeCount, rectCount };
			} finally {
				Element.prototype.getBoundingClientRect = origRect;
			}
		})()`, dom.CollectDOMJS, dom.ObservationStampJS)
		page.eval(t, expr, &raw)

		if len(raw.Result.Elements) != 0 {
			t.Fatalf("expected 0 elements, got %d", len(raw.Result.Elements))
		}
		if raw.Result.Text != "" {
			t.Fatalf("expected empty text, got %q", raw.Result.Text)
		}
		if raw.NodeCount != 0 {
			t.Fatalf("expected 0 retained DOM nodes in tracker.nodes, got %d", raw.NodeCount)
		}
		if raw.RectCount != 1 {
			t.Fatalf("expected zero-budget fast path to stop at 1st qualifying element (1 rect call), got %d", raw.RectCount)
		}
		if raw.Result.Title != "Zero Budget" {
			t.Fatalf("expected title 'Zero Budget', got %q", raw.Result.Title)
		}
		if !raw.Result.ElementsTruncated {
			t.Fatalf("expected elements_truncated=true when qualifying elements exist")
		}
		if !raw.Result.TextTruncated {
			t.Fatalf("expected text_truncated=true when non-empty text exists")
		}
		if raw.Result.ScopeMatched == nil || !*raw.Result.ScopeMatched {
			t.Fatalf("expected scope_matched=true, got %v", raw.Result.ScopeMatched)
		}
		if raw.Result.Challenge == nil || raw.Result.Challenge["kind"] != "recaptcha" {
			t.Fatalf("expected recaptcha challenge preserved, got %#v", raw.Result.Challenge)
		}
		if raw.Result.Stamp == "" || raw.Result.Stamp != raw.ObsStamp {
			t.Fatalf("expected stamp to match ObservationStampJS: %q vs %q", raw.Result.Stamp, raw.ObsStamp)
		}

		// Unmatched scope with zero budget reports scope_matched=false and no truncation.
		miss := page.runInstrumentedCollect(t, map[string]any{
			"maxElements": 0,
			"maxText":     0,
			"scope":       "#missing",
		})
		if miss.Result.ScopeMatched == nil || *miss.Result.ScopeMatched {
			t.Fatalf("expected scope_matched=false for missing scope")
		}
		if miss.Result.ElementsTruncated || miss.Result.TextTruncated {
			t.Fatalf("expected no truncation for unmatched scope, got el=%v text=%v", miss.Result.ElementsTruncated, miss.Result.TextTruncated)
		}
		if miss.Result.Stamp != miss.ObsStamp {
			t.Fatalf("unmatched scope zero-budget stamp mismatch: %q vs %q", miss.Result.Stamp, miss.ObsStamp)
		}

		// Negative budgets clamp safely to zero.
		neg := page.runInstrumentedCollect(t, map[string]any{"maxElements": -5, "maxText": -10})
		if len(neg.Result.Elements) != 0 || neg.Result.Text != "" {
			t.Fatalf("expected empty elements and text for negative budgets, got els=%d text=%q", len(neg.Result.Elements), neg.Result.Text)
		}
		if !neg.Result.ElementsTruncated || !neg.Result.TextTruncated {
			t.Fatalf("expected truncation flags true for negative budgets on non-empty page")
		}
	})

	t.Run("partial_zero_budgets_and_empty_frame", func(t *testing.T) {
		html := `<!doctype html><html><head><title>Partial</title></head><body>
			<p>Some visible body text for partial budget testing.</p>
			<button id="b1">One</button>
			<button id="b2">Two</button>
			<button id="b3">Three</button>
		</body></html>`
		page := startHeadlessChromePage(t, html)

		// maxElements=0, maxText>0: skip element collection, retain 0 nodes, collect bounded text.
		textOnly := page.runInstrumentedCollect(t, map[string]any{"maxElements": 0, "maxText": 12})
		if len(textOnly.Result.Elements) != 0 {
			t.Fatalf("expected 0 elements with maxElements=0, got %d", len(textOnly.Result.Elements))
		}
		if !textOnly.Result.ElementsTruncated {
			t.Fatalf("expected elements_truncated=true with maxElements=0")
		}
		if len(textOnly.Result.Text) != 12 || !textOnly.Result.TextTruncated {
			t.Fatalf("expected 12-char truncated text, got len=%d truncated=%v (%q)", len(textOnly.Result.Text), textOnly.Result.TextTruncated, textOnly.Result.Text)
		}
		if textOnly.Result.Stamp != textOnly.ObsStamp {
			t.Fatalf("text-only stamp mismatch: %q vs %q", textOnly.Result.Stamp, textOnly.ObsStamp)
		}
		var nodeCount int
		page.eval(t, `globalThis[Symbol.for('chrome-control.observation')].nodes.length`, &nodeCount)
		if nodeCount != 0 {
			t.Fatalf("expected 0 retained nodes when maxElements=0, got %d", nodeCount)
		}

		// maxElements>0, maxText=0: collect elements, return empty text with text_truncated=true.
		elsOnly := page.runInstrumentedCollect(t, map[string]any{"maxElements": 2, "maxText": 0})
		if len(elsOnly.Result.Elements) != 2 || !elsOnly.Result.ElementsTruncated {
			t.Fatalf("expected 2 elements with elements_truncated=true, got %d trunc=%v", len(elsOnly.Result.Elements), elsOnly.Result.ElementsTruncated)
		}
		if elsOnly.Result.Text != "" || !elsOnly.Result.TextTruncated {
			t.Fatalf("expected empty text with text_truncated=true, got %q trunc=%v", elsOnly.Result.Text, elsOnly.Result.TextTruncated)
		}
		if elsOnly.Result.Stamp != elsOnly.ObsStamp {
			t.Fatalf("elements-only stamp mismatch: %q vs %q", elsOnly.Result.Stamp, elsOnly.ObsStamp)
		}
		page.eval(t, `globalThis[Symbol.for('chrome-control.observation')].nodes.length`, &nodeCount)
		if nodeCount != 2 {
			t.Fatalf("expected 2 retained nodes when maxElements=2, got %d", nodeCount)
		}

		// Empty page with maxElements=0, maxText=0 -> neither flag truncated.
		emptyPage := startHeadlessChromePage(t, `<!doctype html><html><head><title>Empty</title></head><body></body></html>`)
		emptyRes := emptyPage.runInstrumentedCollect(t, map[string]any{"maxElements": 0, "maxText": 0})
		if len(emptyRes.Result.Elements) != 0 || emptyRes.Result.Text != "" {
			t.Fatalf("expected empty output on empty page, got %#v", emptyRes.Result)
		}
		if emptyRes.Result.ElementsTruncated || emptyRes.Result.TextTruncated {
			t.Fatalf("expected no truncation on empty page, got el=%v text=%v", emptyRes.Result.ElementsTruncated, emptyRes.Result.TextTruncated)
		}
		if emptyRes.Result.Stamp != emptyRes.ObsStamp {
			t.Fatalf("empty page stamp mismatch: %q vs %q", emptyRes.Result.Stamp, emptyRes.ObsStamp)
		}
	})
}
