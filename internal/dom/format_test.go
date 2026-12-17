package dom

import (
	"fmt"
	"strconv"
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
	yaml, _ := FormatARIATreeLimited(nodes, 0)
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

func makeSyntheticAXTree(n int) []AXNode {
	if n <= 0 {
		return nil
	}
	nodes := make([]AXNode, n)
	nodes[0] = AXNode{
		NodeID: "0",
		Role:   &AXValue{Value: "RootWebArea"},
		Name:   &AXValue{Value: "Benchmark Page"},
	}
	if n == 1 {
		return nodes
	}
	// Create a balanced-ish hierarchy: root -> sections -> items (buttons, links, text, inputs).
	const itemsPerSection = 20
	numSections := (n - 1 + itemsPerSection) / (itemsPerSection + 1)
	if numSections < 1 {
		numSections = 1
	}
	rootChildren := make([]string, 0, numSections)
	nextID := 1
	for s := 0; s < numSections && nextID < n; s++ {
		secID := strconv.Itoa(nextID)
		secIdx := nextID
		nextID++
		rootChildren = append(rootChildren, secID)
		secChildren := make([]string, 0, itemsPerSection)
		for j := 0; j < itemsPerSection && nextID < n; j++ {
			id := strconv.Itoa(nextID)
			idx := nextID
			nextID++
			secChildren = append(secChildren, id)
			switch j % 4 {
			case 0:
				nodes[idx] = AXNode{
					NodeID: id,
					Role:   &AXValue{Value: "button"},
					Name:   &AXValue{Value: fmt.Sprintf("Action %d", idx)},
					Properties: []AXProperty{
						{Name: "focused", Value: AXValue{Value: j == 0}},
						{Name: "disabled", Value: AXValue{Value: false}},
					},
				}
			case 1:
				nodes[idx] = AXNode{
					NodeID: id,
					Role:   &AXValue{Value: "StaticText"},
					Name:   &AXValue{Value: fmt.Sprintf("Item description number %d with extra prose", idx)},
				}
			case 2:
				nodes[idx] = AXNode{
					NodeID: id,
					Role:   &AXValue{Value: "textbox"},
					Name:   &AXValue{Value: fmt.Sprintf("Field %d", idx)},
					Value:  &AXValue{Value: fmt.Sprintf("val-%d", idx)},
					Properties: []AXProperty{
						{Name: "required", Value: AXValue{Value: true}},
						{Name: "level", Value: AXValue{Value: float64(2)}},
					},
				}
			default:
				nodes[idx] = AXNode{
					NodeID: id,
					Role:   &AXValue{Value: "link"},
					Name:   &AXValue{Value: fmt.Sprintf("Read more %d", idx)},
				}
			}
		}
		nodes[secIdx] = AXNode{
			NodeID:   secID,
			Role:     &AXValue{Value: "region"},
			Name:     &AXValue{Value: fmt.Sprintf("Section %d", s)},
			ChildIDs: secChildren,
		}
	}
	nodes[0].ChildIDs = rootChildren
	return nodes
}

func TestFormatARIATreeLimited(t *testing.T) {
	sample := []AXNode{
		{NodeID: "1", Role: &AXValue{Value: "RootWebArea"}, Name: &AXValue{Value: "Demo"}, ChildIDs: []string{"2", "3", "4", "5"}},
		{NodeID: "2", Role: &AXValue{Value: "button"}, Name: &AXValue{Value: "Save"}, Properties: []AXProperty{
			{Name: "focused", Value: AXValue{Value: true}},
			{Name: "disabled", Value: AXValue{Value: false}},
			{Name: "checked", Value: AXValue{Value: "mixed"}},
			{Name: "level", Value: AXValue{Value: float64(3)}},
		}},
		{NodeID: "3", Role: &AXValue{Value: "StaticText"}, Name: &AXValue{Value: "Welcome"}},
		{NodeID: "4", Role: &AXValue{Value: "textbox"}, Name: &AXValue{Value: "Email"}, Value: &AXValue{Value: "a@b.com"}},
		{NodeID: "5", Role: &AXValue{Value: "generic"}, ChildIDs: []string{"6"}},
		{NodeID: "6", Role: &AXValue{Value: "link"}, Name: &AXValue{Value: "Help"}},
	}
	fullSample, _ := FormatARIATreeLimited(sample, 0)

	cyclic := []AXNode{
		{NodeID: "1", Role: &AXValue{Value: "RootWebArea"}, Name: &AXValue{Value: "Cycle"}, ChildIDs: []string{"2"}},
		{NodeID: "2", Role: &AXValue{Value: "region"}, Name: &AXValue{Value: "Loop"}, ChildIDs: []string{"1", "3"}},
		{NodeID: "3", Role: &AXValue{Value: "button"}, Name: &AXValue{Value: "Done"}},
	}
	fullCyclic, _ := FormatARIATreeLimited(cyclic, 0)

	ignoredOnly := []AXNode{
		{NodeID: "1", Role: &AXValue{Value: "generic"}, Ignored: true, ChildIDs: []string{"2"}},
		{NodeID: "2", Role: &AXValue{Value: "none"}},
	}

	large := makeSyntheticAXTree(500)

	tests := []struct {
		name     string
		nodes    []AXNode
		maxBytes int
	}{
		{name: "empty", nodes: nil, maxBytes: 100},
		{name: "empty_unlimited", nodes: nil, maxBytes: 0},
		{name: "ignored_only", nodes: ignoredOnly, maxBytes: 50},
		{name: "unlimited_zero", nodes: sample, maxBytes: 0},
		{name: "unlimited_negative", nodes: sample, maxBytes: -10},
		{name: "under_budget", nodes: sample, maxBytes: len(fullSample) + 50},
		{name: "exact_boundary", nodes: sample, maxBytes: len(fullSample)},
		{name: "one_byte_over", nodes: sample, maxBytes: len(fullSample) - 1},
		{name: "tiny_budget_1", nodes: sample, maxBytes: 1},
		{name: "mid_budget", nodes: sample, maxBytes: 30},
		{name: "cyclic_unlimited", nodes: cyclic, maxBytes: 0},
		{name: "cyclic_exact", nodes: cyclic, maxBytes: len(fullCyclic)},
		{name: "cyclic_over", nodes: cyclic, maxBytes: 25},
		{name: "large_over_budget", nodes: large, maxBytes: 4000},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			full, _ := FormatARIATreeLimited(tc.nodes, 0)
			got, truncated := FormatARIATreeLimited(tc.nodes, tc.maxBytes)

			want := full
			wantTrunc := false
			if tc.maxBytes > 0 && len(full) > tc.maxBytes {
				want = full[:tc.maxBytes]
				wantTrunc = true
			}

			if got != want {
				t.Fatalf("output mismatch (maxBytes=%d):\ngot (%d bytes):  %q\nwant (%d bytes): %q", tc.maxBytes, len(got), got, len(want), want)
			}
			if truncated != wantTrunc {
				t.Fatalf("truncated mismatch (maxBytes=%d): got %v, want %v (fullLen=%d)", tc.maxBytes, truncated, wantTrunc, len(full))
			}
		})
	}
}

func BenchmarkFormatARIATree(b *testing.B) {
	for _, n := range []int{1000, 10000, 50000} {
		nodes := makeSyntheticAXTree(n)
		b.Run(fmt.Sprintf("nodes=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_, _ = FormatARIATreeLimited(nodes, 0)
			}
		})
	}
}

func BenchmarkFormatARIATreeLimited(b *testing.B) {
	for _, n := range []int{1000, 10000, 50000} {
		nodes := makeSyntheticAXTree(n)
		b.Run(fmt.Sprintf("nodes=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_, _ = FormatARIATreeLimited(nodes, 4000)
			}
		})
	}
}
