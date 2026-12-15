package dom

import (
	"strings"
	"testing"
)

func TestFormatCompactElements(t *testing.T) {
	out := FormatCompactElements([]map[string]any{
		{
			"ref":         "s1:e1",
			"role":        "textbox",
			"name":        "Email",
			"value":       "a@b.com",
			"focused":     true,
			"required":    true,
			"in_viewport": true,
		},
		{
			"ref":         "s1:e2",
			"role":        "button",
			"name":        "Submit",
			"disabled":    true,
			"in_viewport": false,
			"frame_id":    "frame_1",
		},
	})
	if !strings.Contains(out, `[s1:e1] textbox "Email" value="a@b.com" focused required`) {
		t.Fatalf("unexpected compact line 1:\n%s", out)
	}
	if !strings.Contains(out, `[s1:e2] button "Submit" frame=frame_1 disabled offscreen`) {
		t.Fatalf("unexpected compact line 2:\n%s", out)
	}
}

func TestDiffSnapshots(t *testing.T) {
	prev := map[string]any{
		"tab_id": "t1",
		"url":    "https://example.com/a",
		"title":  "Step 1",
		"frames": []map[string]any{{"text": "Hello\nWorld"}},
		"elements": []map[string]any{
			{"ref": "s1:e1", "frame_id": "frame_0", "role": "button", "name": "Next"},
		},
	}
	curr := map[string]any{
		"tab_id": "t1",
		"url":    "https://example.com/b",
		"title":  "Step 2",
		"frames": []map[string]any{{"text": "Hello\nSaved successfully"}},
		"elements": []map[string]any{
			{"ref": "s2:e1", "frame_id": "frame_0", "role": "link", "name": "Done"},
		},
	}
	diff := DiffSnapshots(prev, curr)
	if diff["url_changed"] == nil || diff["title_changed"] == nil || diff["removed_elements"] != 1 {
		t.Fatalf("unexpected diff: %#v", diff)
	}
	if diff["new_text"] != "Saved successfully" {
		t.Fatalf("expected new_text, got %#v", diff["new_text"])
	}
	noChange := DiffSnapshots(curr, curr)
	if noChange["no_visible_change"] != true {
		t.Fatalf("expected no_visible_change, got %#v", noChange)
	}
}

func TestFormatARIATree(t *testing.T) {
	nodes := []AXNode{
		{NodeID: "1", Role: &AXValue{Value: "RootWebArea"}, Name: &AXValue{Value: "Demo"}, ChildIDs: []string{"2", "3"}},
		{NodeID: "2", Role: &AXValue{Value: "button"}, Name: &AXValue{Value: "Save"}, Properties: []AXProperty{{Name: "focused", Value: AXValue{Value: true}}}},
		{NodeID: "3", Role: &AXValue{Value: "StaticText"}, Name: &AXValue{Value: "Welcome"}},
	}
	yaml := FormatARIATree(nodes)
	if !strings.Contains(yaml, `- RootWebArea "Demo"`) || !strings.Contains(yaml, `  - button "Save" [focused]`) || !strings.Contains(yaml, `  - text: "Welcome"`) {
		t.Fatalf("unexpected ARIA tree:\n%s", yaml)
	}
}

func TestWaitForCheckJSShadowDOM(t *testing.T) {
	if !strings.Contains(WaitForCheckJS, "queryShadow(selector)") {
		t.Fatalf("expected WaitForCheckJS to use queryShadow(selector)")
	}
	if !strings.Contains(WaitForCheckJS, "el.shadowRoot.querySelector(sel)") {
		t.Fatalf("expected WaitForCheckJS to traverse open shadow roots")
	}
}

func TestSharedDOMJSFragments(t *testing.T) {
	for name, script := range map[string]string{
		"CollectDOMJS":    CollectDOMJS,
		"WaitForCheckJS":  WaitForCheckJS,
		"QuerySelectorJS": QuerySelectorJS,
	} {
		if !strings.Contains(script, queryShadowSelectorJS) {
			t.Fatalf("expected %s to embed queryShadowSelectorJS", name)
		}
	}
	for name, script := range map[string]string{
		"CollectDOMJS":   CollectDOMJS,
		"WaitForCheckJS": WaitForCheckJS,
	} {
		if !strings.Contains(script, collectShadowRootsJS) {
			t.Fatalf("expected %s to embed collectShadowRootsJS", name)
		}
		if !strings.Contains(script, shadowRootTextJS) {
			t.Fatalf("expected %s to embed shadowRootTextJS", name)
		}
	}
	if !strings.Contains(WaitForCheckJS, "isNodeVisible") {
		t.Fatalf("expected WaitForCheckJS to define isNodeVisible helper")
	}
}

func TestCompactSnapshot(t *testing.T) {
	full := map[string]any{
		"tab_id":         "t1",
		"snapshot_id":    "s1",
		"url":            "https://example.com",
		"reference_help": "help text",
		"elements": []map[string]any{
			{"ref": "s1:e1", "role": "button", "name": "Save", "in_viewport": true},
		},
	}
	compact := CompactSnapshot(full)
	if compact["format"] != "compact" || compact["element_count"] != 1 {
		t.Fatalf("unexpected compact snapshot: %#v", compact)
	}
	if _, hasEls := compact["elements"]; hasEls {
		t.Fatalf("expected elements array to be omitted in compact snapshot")
	}
	if _, hasHelp := compact["reference_help"]; hasHelp {
		t.Fatalf("expected reference_help to be omitted in compact snapshot")
	}
	if !strings.Contains(compact["elements_text"].(string), `[s1:e1] button "Save"`) {
		t.Fatalf("unexpected elements_text: %q", compact["elements_text"])
	}
	// Original map must remain untouched.
	if full["elements"] == nil {
		t.Fatalf("CompactSnapshot mutated input map")
	}
	// Idempotent when already compact.
	if again := CompactSnapshot(compact); again["elements_text"] != compact["elements_text"] {
		t.Fatalf("expected CompactSnapshot to be idempotent")
	}
}

func TestElideUnchangedFrameText(t *testing.T) {
	prev := map[string]any{
		"tab_id": "t1",
		"url":    "https://example.com/form",
		"frames": []map[string]any{
			{"frame_id": "frame_0", "url": "https://example.com/form", "text": "Long page prose here"},
			{"frame_id": "frame_1", "url": "https://example.com/sub", "text": "Old sub text"},
		},
	}
	curr := map[string]any{
		"tab_id": "t1",
		"url":    "https://example.com/form",
		"frames": []map[string]any{
			{"frame_id": "frame_0", "url": "https://example.com/form", "text": "Long page prose here", "text_truncated": true},
			{"frame_id": "frame_1", "url": "https://example.com/sub", "text": "Updated sub text"},
		},
	}
	elided := ElideUnchangedFrameText(prev, curr)
	frames := elided["frames"].([]map[string]any)
	if frames[0]["text_unchanged"] != true {
		t.Fatalf("expected frame_0 text_unchanged=true, got %#v", frames[0])
	}
	if _, hasText := frames[0]["text"]; hasText {
		t.Fatalf("expected frame_0 text to be omitted, got %#v", frames[0])
	}
	if frames[1]["text"] != "Updated sub text" {
		t.Fatalf("expected frame_1 updated text to be preserved, got %#v", frames[1])
	}
	// Original curr must remain unmutated.
	if curr["frames"].([]map[string]any)[0]["text"] != "Long page prose here" {
		t.Fatalf("ElideUnchangedFrameText mutated curr")
	}

	// Different URL must not elide text.
	navigated := map[string]any{
		"tab_id": "t1",
		"url":    "https://example.com/next",
		"frames": []map[string]any{
			{"frame_id": "frame_0", "url": "https://example.com/form", "text": "Long page prose here"},
		},
	}
	notElided := ElideUnchangedFrameText(prev, navigated)
	if notElided["frames"].([]map[string]any)[0]["text"] != "Long page prose here" {
		t.Fatalf("expected text preserved on URL change, got %#v", notElided)
	}
}
