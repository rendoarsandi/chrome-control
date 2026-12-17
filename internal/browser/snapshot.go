package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rendoarsandi/chrome-control/internal/dom"
	"github.com/rendoarsandi/chrome-control/internal/errs"
)

const maxSnapshotFrameWorkers = 8

func runBoundedFrameWorkers(ctx context.Context, count, maxWorkers int, fn func(idx int)) {
	if count <= 0 || fn == nil || (ctx != nil && ctx.Err() != nil) {
		return
	}
	workers := minInt(count, maxWorkers)
	if workers < 1 {
		workers = 1
	}
	jobs := make(chan int, count)
	for i := 0; i < count; i++ {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if ctx != nil && ctx.Err() != nil {
					return
				}
				fn(idx)
			}
		}()
	}
	wg.Wait()
}

// SnapshotOptions configures BrowserController.Snapshot.
type SnapshotOptions struct {
	TabID        string
	FrameID      string
	MaxElements  int
	MaxText      int
	Mode         string // "dom", "aria", "both"
	Format       string // "json", "compact"
	ViewportOnly bool
	Scope        string
	Filter       string
	Roles        []string
	IncludeBBox  bool
}

type collectDOMResult struct {
	Stamp             string           `json:"stamp"`
	Title             string           `json:"title"`
	Text              string           `json:"text"`
	TextTruncated     bool             `json:"text_truncated"`
	Elements          []map[string]any `json:"elements"`
	ElementsTruncated bool             `json:"elements_truncated"`
	ScopeMatched      *bool            `json:"scope_matched,omitempty"`
	Challenge         map[string]any   `json:"challenge,omitempty"`
}

func (c *BrowserController) readFrameDOM(ctx context.Context, ps *PageState, frame FrameInfo, opts map[string]any, timeout time.Duration) (int, collectDOMResult, error) {
	fctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	optsJSON, err := json.Marshal(opts)
	if err != nil {
		return 0, collectDOMResult{}, err
	}
	expr := "(" + dom.CollectDOMJS + ")(" + string(optsJSON) + ")"
	rawData, _, ctxID, err := c.evalInFrameContext(fctx, ps, frame.ID, expr, true, false, "")
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return 0, collectDOMResult{}, errs.New("FRAME_TIMEOUT", "This frame did not answer the snapshot request.", "Keep Chrome foregrounded with the screen unlocked, then inspect again.", nil)
		}
		return 0, collectDOMResult{}, err
	}
	var data collectDOMResult
	if err := json.Unmarshal(rawData, &data); err != nil {
		return 0, collectDOMResult{}, err
	}
	return ctxID, data, nil
}

func (c *BrowserController) readARIATree(ctx context.Context, ps *PageState, cdpFrameID string, timeout time.Duration, maxBytes int) (string, bool, error) {
	actx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_ = c.ensureAccessibilityEnabled(actx, ps)
	c.mu.Lock()
	cl := c.client
	c.mu.Unlock()
	if cl == nil {
		return "", false, errs.New("NOT_CONNECTED", "Not connected to Chrome.", "Call browser_status or browser_tabs first.", nil)
	}
	var params map[string]any
	if cdpFrameID != "" {
		params = map[string]any{"frameId": cdpFrameID}
	}
	var res struct {
		Nodes []dom.AXNode `json:"nodes"`
	}
	if err := cl.Call(actx, ps.SessionID, "Accessibility.getFullAXTree", params, &res); err != nil {
		return "", false, err
	}
	tree, truncated := dom.FormatARIATreeLimited(res.Nodes, maxBytes)
	return tree, truncated, nil
}

// Snapshot inspects the page DOM and/or accessibility tree, retaining actual DOM nodes for refs.
func (c *BrowserController) Snapshot(ctx context.Context, opts SnapshotOptions) (map[string]any, error) {
	ps, id, err := c.Page(ctx, opts.TabID, false)
	if err != nil {
		return nil, err
	}
	return c.snapshotPage(ctx, ps, id, opts)
}

// SnapshotForPage inspects an already-resolved page without repeating Target.getTargets.
func (c *BrowserController) SnapshotForPage(ctx context.Context, ps *PageState, id string, opts SnapshotOptions) (map[string]any, error) {
	return c.snapshotPage(ctx, ps, id, opts)
}

func (c *BrowserController) snapshotPage(ctx context.Context, ps *PageState, id string, opts SnapshotOptions) (map[string]any, error) {
	if opts.MaxElements <= 0 {
		opts.MaxElements = 80
	}
	if opts.MaxText <= 0 {
		opts.MaxText = 4000
	}
	if opts.Mode == "" {
		opts.Mode = "dom"
	}
	if opts.Format == "" {
		if c.Config.SnapshotFormat != "" {
			opts.Format = c.Config.SnapshotFormat
		} else {
			opts.Format = "compact"
		}
	}

	if ps.isCrashed() {
		return nil, targetCrashedError(id)
	}
	c.mu.Lock()
	c.snapshotCount++
	c.mu.Unlock()

	if dlg := ps.getDialog(); dlg != nil {
		c.ClearRefs()
		rec := map[string]any{
			"tab_id":   id,
			"url":      ps.currentURL(),
			"dialog":   dlg,
			"frames":   []any{},
			"elements": []any{},
			"recovery": "Call browser_handle_dialog to accept or dismiss this dialog before interacting with the page.",
		}
		c.mu.Lock()
		c.lastSnapshot = rec
		c.mu.Unlock()
		return rec, nil
	}

	if opts.Mode == "aria" {
		var ariaCDPFrameID string
		if opts.FrameID != "" {
			f, _, err := c.ResolveFrame(ps, opts.FrameID)
			if err != nil {
				return nil, err
			}
			ariaCDPFrameID = f.ID
		}
		c.ClearRefs()
		snapshotID := fmt.Sprintf("snapshot_%s_%d", c.prefix, c.sequence.Add(1))
		timeout := time.Duration(minInt(c.Config.ActionTimeout, 5000)) * time.Millisecond
		ariaTree, ariaTruncated, err := c.readARIATree(ctx, ps, ariaCDPFrameID, timeout, opts.MaxText)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, errs.New("SNAPSHOT_TIMEOUT", "The selected tab did not answer the accessibility snapshot request.", "Call browser_status with reconnect: true, then select the intended tab.", map[string]any{"tab_id": id})
			}
			return nil, err
		}
		title := ps.currentTitle()
		if rawTitle, _, terr := c.evalInFrame(ctx, ps, ps.mainFrameID, `document.title`, true, false, ""); terr == nil {
			var t string
			if json.Unmarshal(rawTitle, &t) == nil && t != "" {
				title = t
				ps.mu.Lock()
				ps.title = t
				ps.mu.Unlock()
			}
		}
		out := map[string]any{
			"tab_id":      id,
			"snapshot_id": snapshotID,
			"mode":        "aria",
			"url":         ps.currentURL(),
			"title":       title,
			"aria_tree":   ariaTree,
			"frames":      []any{},
			"elements":    []any{},
		}
		if opts.FrameID != "" {
			out["frame_id"] = opts.FrameID
		}
		if ariaTruncated {
			out["aria_truncated"] = true
		}
		if hints := c.FlowStore.HintsForURL(ps.currentURL()); len(hints) > 0 {
			out["saved_flows"] = hints
		}
		return out, nil
	}

	var scopeVal any
	if opts.Scope != "" {
		scopeVal = opts.Scope
	}
	var filterVal any
	if opts.Filter != "" {
		filterVal = opts.Filter
	}
	var rolesVal any
	if len(opts.Roles) > 0 {
		rolesVal = opts.Roles
	}
	var frameIDVal any
	if opts.FrameID != "" {
		frameIDVal = opts.FrameID
	}
	filterKeyBytes, _ := json.Marshal(map[string]any{
		"viewport_only": opts.ViewportOnly,
		"scope":         scopeVal,
		"filter":        filterVal,
		"roles":         rolesVal,
		"include_bbox":  opts.IncludeBBox,
		"frame_id":      frameIDVal,
	})
	filterKey := string(filterKeyBytes)

	for attempt := 0; attempt < 2; attempt++ {
		snapshotID := fmt.Sprintf("snapshot_%s_%d", c.prefix, c.sequence.Add(1))
		pageFrames := ps.orderedFrames()
		if len(pageFrames) == 0 {
			pageFrames = []FrameInfo{{ID: ps.getMainFrameID(), URL: ps.currentURL()}}
		}

		var frameIndices []int
		var ariaCDPFrameID string
		if opts.FrameID != "" {
			tf, tidx, err := c.ResolveFrame(ps, opts.FrameID)
			if err != nil {
				return nil, err
			}
			frameIndices = []int{tidx}
			ariaCDPFrameID = tf.ID
		} else {
			maxFrames := len(pageFrames)
			if maxFrames > 25 {
				maxFrames = 25
			}
			frameIndices = make([]int, maxFrames)
			for i := 0; i < maxFrames; i++ {
				frameIndices[i] = i
			}
		}

		c.clearRefsForSession(ps.SessionID)

		budgetMS := minInt(c.Config.ActionTimeout, c.Config.RequestTimeout-1000)
		until := time.Now().Add(time.Duration(budgetMS) * time.Millisecond)

		waveCtx, waveCancel := context.WithCancel(ctx)

		type ariaResult struct {
			tree      string
			truncated bool
			err       error
		}
		var ariaCh chan ariaResult
		if opts.Mode == "both" {
			ariaCh = make(chan ariaResult, 1)
			ariaTimeout := time.Duration(minInt(c.Config.ActionTimeout, 3000)) * time.Millisecond
			go func() {
				tree, truncated, aerr := c.readARIATree(waveCtx, ps, ariaCDPFrameID, ariaTimeout, opts.MaxText)
				ariaCh <- ariaResult{tree: tree, truncated: truncated, err: aerr}
			}()
		}

		type frameReadResult struct {
			ctxID     int
			data      collectDOMResult
			err       error
			skipped   bool
			completed bool
		}
		results := make([]frameReadResult, len(frameIndices))
		readSlot := func(slot, maxElements, maxText int) {
			idx := frameIndices[slot]
			frame := pageFrames[idx]
			isPrimary := idx == 0 || opts.FrameID != ""
			rem := time.Until(until)
			if rem <= 0 && !isPrimary {
				results[slot].skipped = true
				return
			}
			frameTimeout := time.Duration(c.Config.ActionTimeout) * time.Millisecond
			if !isPrimary {
				frameTimeout = 1500 * time.Millisecond
			}
			if rem > 0 && rem < frameTimeout {
				frameTimeout = rem
			}
			if frameTimeout < 100*time.Millisecond {
				frameTimeout = 100 * time.Millisecond
			}

			ctxID, data, rerr := c.readFrameDOM(waveCtx, ps, frame, map[string]any{
				"maxElements":  maxElements,
				"maxText":      maxText,
				"viewportOnly": opts.ViewportOnly,
				"scope":        scopeVal,
				"filter":       filterVal,
				"roles":        rolesVal,
				"includeBbox":  opts.IncludeBBox,
				"snapshotId":   snapshotID,
			}, frameTimeout)
			results[slot] = frameReadResult{ctxID: ctxID, data: data, err: rerr, completed: true}
			if rerr != nil && isPrimary {
				waveCancel()
			}
		}

		if len(frameIndices) == 1 {
			if waveCtx.Err() == nil {
				readSlot(0, opts.MaxElements, opts.MaxText)
			}
		} else if len(frameIndices) > 1 {
			if waveCtx.Err() == nil {
				readSlot(0, opts.MaxElements, opts.MaxText)
			}
			if results[0].completed && results[0].err == nil && waveCtx.Err() == nil {
				secondaryMaxElements := max(0, opts.MaxElements-len(results[0].data.Elements))
				secondaryMaxText := max(0, opts.MaxText-len(results[0].data.Text))
				runBoundedFrameWorkers(waveCtx, len(frameIndices)-1, maxSnapshotFrameWorkers, func(offset int) {
					readSlot(offset+1, secondaryMaxElements, secondaryMaxText)
				})
			}
		}

		framesOut := make([]map[string]any, 0, len(frameIndices))
		warnings := make([]map[string]any, 0)
		elements := make([]map[string]any, 0)
		remainingElements := opts.MaxElements
		remainingText := opts.MaxText
		title := ps.currentTitle()
		var challenge map[string]any
		anyScopeMatched := opts.Scope == ""
		retry := false

		for slot, idx := range frameIndices {
			frame := pageFrames[idx]
			frameID := fmt.Sprintf("frame_%d", idx)
			isMain := idx == 0
			isPrimary := isMain || opts.FrameID != ""
			res := results[slot]

			if res.skipped {
				warnings = append(warnings, map[string]any{"message": "Snapshot time budget exhausted; remaining frames were skipped."})
				break
			}
			if !res.completed {
				if err := ctx.Err(); err != nil {
					res.err = err
				} else if err := waveCtx.Err(); err != nil {
					res.err = err
				} else {
					res.err = context.Canceled
				}
			}
			if res.err != nil {
				if ctx.Err() != nil {
					waveCancel()
					if ariaCh != nil {
						<-ariaCh
					}
					return nil, ctx.Err()
				}
				if isPrimary && attempt == 0 && isContextDestroyedErr(res.err) {
					retry = true
					break
				}
				if isPrimary {
					waveCancel()
					if ariaCh != nil {
						<-ariaCh
					}
					var ce *errs.ControlError
					if errors.As(res.err, &ce) && ce.Code == "FRAME_TIMEOUT" {
						return nil, errs.New("SNAPSHOT_TIMEOUT", "The selected tab did not answer the snapshot request.", "Call browser_status with reconnect: true, then select the intended tab. Keep Chrome foregrounded with the screen unlocked.", map[string]any{"tab_id": id})
					}
					return nil, res.err
				}
				desc := errs.Describe(res.err)
				w := map[string]any{"frame_id": frameID, "error": desc.Message}
				if desc.Code != "BROWSER_ERROR" {
					w["code"] = desc.Code
					w["recovery"] = desc.Recovery
				}
				warnings = append(warnings, w)
				continue
			}

			if err := c.assertActive(); err != nil {
				waveCancel()
				if ariaCh != nil {
					<-ariaCh
				}
				return nil, err
			}

			data := res.data
			if data.ScopeMatched == nil || *data.ScopeMatched {
				anyScopeMatched = true
			}
			if challenge == nil && len(data.Challenge) > 0 {
				ch := make(map[string]any, len(data.Challenge)+1)
				for k, v := range data.Challenge {
					ch[k] = v
				}
				ch["frame_id"] = frameID
				challenge = ch
			}
			if isMain {
				title = data.Title
				ps.mu.Lock()
				ps.title = title
				ps.mu.Unlock()
			}

			els := data.Elements
			elsTruncated := data.ElementsTruncated
			if len(els) > remainingElements {
				els = els[:remainingElements]
				elsTruncated = true
			}
			text := data.Text
			textTruncated := data.TextTruncated
			if len(text) > remainingText {
				text = truncateString(text, remainingText)
				textTruncated = true
			}

			frameLabels := make([]string, 0, len(els))
			c.mu.Lock()
			for _, item := range els {
				shortID := fmt.Sprintf("e%d", len(elements)+1)
				ref := snapshotID + ":" + shortID
				nodeIdx := intFromAny(item["index"])
				c.refs[ref] = refEntry{
					SessionID: ps.SessionID,
					FrameID:   frame.ID,
					ContextID: res.ctxID,
					Index:     nodeIdx,
					TabID:     id,
				}
				frameLabels = append(frameLabels, shortID)
				elDesc := make(map[string]any, len(item)+1)
				for k, v := range item {
					if k == "index" {
						continue
					}
					elDesc[k] = v
				}
				elDesc["ref"] = ref
				elDesc["frame_id"] = frameID
				elements = append(elements, elDesc)
			}
			c.snapshotFrames = append(c.snapshotFrames, snapshotFrameEntry{
				SessionID:  ps.SessionID,
				FrameID:    frame.ID,
				ContextID:  res.ctxID,
				SnapshotID: snapshotID,
				Stamp:      data.Stamp,
				Labels:     frameLabels,
			})
			c.mu.Unlock()

			frameRec := map[string]any{
				"frame_id": frameID,
				"url":      frame.URL,
				"text":     text,
			}
			if frame.Name != "" {
				frameRec["name"] = frame.Name
			}
			if textTruncated {
				frameRec["text_truncated"] = true
			}
			if elsTruncated {
				frameRec["elements_truncated"] = true
			}
			framesOut = append(framesOut, frameRec)
			remainingElements -= len(els)
			if remainingElements < 0 {
				remainingElements = 0
			}
			remainingText -= len(text)
			if remainingText < 0 {
				remainingText = 0
			}
		}

		if retry {
			waveCancel()
			if ariaCh != nil {
				<-ariaCh
			}
			_ = c.waitForDocumentReady(ctx, ps, 1500*time.Millisecond)
			continue
		}

		if opts.Scope != "" && !anyScopeMatched {
			warnings = append(warnings, map[string]any{
				"code":    "SCOPE_NOT_FOUND",
				"message": fmt.Sprintf("No element matched scope selector %q.", opts.Scope),
			})
		}
		if opts.FrameID == "" && len(pageFrames) > 25 {
			warnings = append(warnings, map[string]any{"message": "Only the first 25 frames were inspected."})
		}

		base := map[string]any{
			"tab_id":      id,
			"snapshot_id": snapshotID,
			"url":         ps.currentURL(),
			"title":       title,
			"frames":      framesOut,
		}
		if opts.FrameID != "" {
			base["frame_id"] = opts.FrameID
		}
		if opts.Mode == "both" {
			base["mode"] = "both"
			ar := <-ariaCh
			if ar.err == nil {
				base["aria_tree"] = ar.tree
				if ar.truncated {
					base["aria_truncated"] = true
				}
			} else {
				warnings = append(warnings, map[string]any{"message": "Accessibility tree unavailable: " + ar.err.Error()})
			}
		}
		waveCancel()
		if hints := c.FlowStore.HintsForURL(ps.currentURL()); len(hints) > 0 {
			base["saved_flows"] = hints
		}
		if challenge != nil {
			challenge["recovery"] = "Human verification is required. Pause automation, ask the user to complete this challenge directly in Chrome, and then call browser_snapshot to resume."
			base["human_interaction_required"] = challenge
		}
		if len(warnings) > 0 {
			base["warnings"] = warnings
		}

		fullRecord := cloneMap(base)
		fullRecord["elements"] = elements
		fullRecord["reference_help"] = "Use ref values from this snapshot. A new snapshot or action invalidates earlier references. Offscreen elements are scrolled into view during interaction."

		c.mu.Lock()
		c.snapshotFilterKey = filterKey
		c.lastSnapshotByTab[id] = fullRecord
		if opts.Format == "compact" {
			compactRecord := cloneMap(base)
			compactRecord["format"] = "compact"
			compactRecord["element_count"] = len(elements)
			compactRecord["elements_text"] = dom.FormatCompactElements(elements)
			c.lastSnapshot = compactRecord
			c.mu.Unlock()
			return compactRecord, nil
		}
		c.lastSnapshot = fullRecord
		c.mu.Unlock()
		return fullRecord, nil
	}
	return nil, errs.New("SNAPSHOT_FAILED", "Snapshot failed after retry.", "Call browser_snapshot again.", nil)
}

// CurrentSnapshotForPage returns the cached snapshot if it is still valid for an
// already-resolved page without repeating Target.getTargets.
func (c *BrowserController) CurrentSnapshotForPage(ctx context.Context, ps *PageState, id string) (map[string]any, error) {
	c.mu.Lock()
	cached := c.lastSnapshot
	filterKey := c.snapshotFilterKey
	frames := append([]snapshotFrameEntry(nil), c.snapshotFrames...)
	c.mu.Unlock()

	if cached == nil || filterKey != defaultSnapshotKey {
		return nil, nil
	}
	if cached["tab_id"] != id || cached["url"] != ps.currentURL() {
		return nil, nil
	}
	if cached["dialog"] != nil {
		if ps.hasDialog() {
			return cached, nil
		}
		return nil, nil
	}
	if ps.hasDialog() || len(frames) != len(ps.orderedFrames()) {
		return nil, nil
	}

	if len(frames) > 0 {
		checkCtx, cancelAll := context.WithCancel(ctx)
		defer cancelAll()

		var invalid atomic.Bool
		stampExpr := "(" + dom.ObservationStampJS + ")()"
		runBoundedFrameWorkers(checkCtx, len(frames), maxSnapshotFrameWorkers, func(idx int) {
			if invalid.Load() {
				return
			}
			f := frames[idx]
			if f.SessionID != ps.SessionID {
				invalid.Store(true)
				cancelAll()
				return
			}
			sctx, scancel := context.WithTimeout(checkCtx, 500*time.Millisecond)
			raw, _, err := c.evalWithContext(sctx, ps, f.ContextID, stampExpr, true, false, "")
			scancel()
			if err != nil {
				invalid.Store(true)
				cancelAll()
				return
			}
			var stamp string
			if json.Unmarshal(raw, &stamp) != nil || stamp == "" || stamp != f.Stamp {
				invalid.Store(true)
				cancelAll()
				return
			}
		})
		if invalid.Load() {
			return nil, nil
		}
	}

	c.mu.Lock()
	stillSame := c.lastSnapshot != nil && c.lastSnapshot["snapshot_id"] == cached["snapshot_id"]
	wantFormat := c.Config.SnapshotFormat
	fullRecord := c.lastSnapshotByTab[id]
	c.mu.Unlock()
	if !stillSame {
		return nil, nil
	}
	if wantFormat == "json" {
		if cached["format"] == "compact" {
			if fullRecord != nil && fullRecord["snapshot_id"] == cached["snapshot_id"] {
				return fullRecord, nil
			}
			return nil, nil
		}
		return cached, nil
	}
	return dom.CompactSnapshot(cached), nil
}

// Summary returns lightweight page metadata without collecting DOM elements or issuing refs.
func (c *BrowserController) Summary(ctx context.Context, tabID string) (map[string]any, error) {
	ps, id, err := c.Page(ctx, tabID, false)
	if err != nil {
		return nil, err
	}
	if dlg := ps.getDialog(); dlg != nil {
		return map[string]any{"tab_id": id, "url": ps.currentURL(), "dialog": dlg}, nil
	}
	raw, _, err := c.evalInFrame(ctx, ps, ps.mainFrameID, `({
		title: document.title,
		viewport: { width: innerWidth, height: innerHeight },
		scroll: { x: scrollX, y: scrollY },
		page: { width: document.scrollingElement?.scrollWidth || innerWidth, height: document.scrollingElement?.scrollHeight || innerHeight }
	})`, true, false, "")
	if err != nil {
		return nil, err
	}
	var info map[string]any
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, err
	}
	info["tab_id"] = id
	info["url"] = ps.currentURL()
	return info, nil
}

func cloneMap(src map[string]any) map[string]any {
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func truncateString(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}

func intFromAny(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	default:
		return 0
	}
}
