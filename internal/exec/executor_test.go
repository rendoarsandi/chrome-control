package exec

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dop251/goja"
	"github.com/rendoarsandi/chrome-control/internal/helpers"
)

func TestStripAsyncAwait(t *testing.T) {
	in := `async function go(x) { var p = await page_info(); var s = "await keep"; return await click(p.ref); }`
	got := StripAsyncAwait(in)
	if strings.Contains(got, "async function") || strings.Contains(got, "await page_info") || !strings.Contains(got, `"await keep"`) {
		t.Fatalf("unexpected StripAsyncAwait output: %s", got)
	}
}

func TestExecutorPersistenceHelpersAndTimeout(t *testing.T) {
	ex := New([]string{"page_info", "click", "fill"})
	var clickedRef string
	var filledText string
	invoke := func(name string, args []any) (any, error) {
		switch name {
		case "page_info":
			return map[string]any{
				"snapshot_id": "s1",
				"tab_id":      "t1",
				"frames":      []any{map[string]any{"frame_id": "frame_0", "text": "hi"}},
				"elements": []any{
					map[string]any{"ref": "s1:e1", "role": "textbox", "tag": "input", "name": "Username", "in_viewport": true},
					map[string]any{"ref": "s1:e2", "role": "button", "tag": "button", "name": "Sign In", "in_viewport": true},
				},
			}, nil
		case "fill":
			filledText = args[1].(string)
			return map[string]any{"executed": true}, nil
		case "click":
			clickedRef = args[0].(string)
			return map[string]any{"executed": true}, nil
		}
		return nil, nil
	}

	// Test helper file loading + persistent var + async/await + built-in click_text/fill_label
	tmp := t.TempDir()
	hf := filepath.Join(tmp, "h.js")
	if err := os.WriteFile(hf, []byte(`function greet(name) { return "hi " + name; }`), 0o644); err != nil {
		t.Fatal(err)
	}
	sources, err := helpers.LoadHelperFiles([]string{hf}, helpers.LoadPolicy{AllowedFiles: []string{hf}})
	if err != nil {
		t.Fatal(err)
	}

	prog, err := ex.Run(`
		var saved = greet("agent");
		await fill_label("Username", "alice");
		await click_text("Sign In");
		print(saved);
		saved;
	`, invoke, 2*time.Second, RunOptions{HelperSources: sources, SummarizeSnapshots: true})
	if err != nil {
		t.Fatalf("exec failed: %v", err)
	}
	if prog.Result != "hi agent" || !strings.Contains(prog.Output, "hi agent") || filledText != "alice" || clickedRef != "s1:e2" {
		t.Fatalf("unexpected exec outcome: prog=%+v filled=%q clicked=%q", prog, filledText, clickedRef)
	}

	// Persistent variable survives into next run
	prog2, err := ex.Run(`saved + "!"`, invoke, 2*time.Second, RunOptions{})
	if err != nil || prog2.Result != "hi agent!" {
		t.Fatalf("expected persisted var, got %+v err=%v", prog2, err)
	}

	// Timeout cleanly interrupts infinite loop and resets namespace
	_, err = ex.Run(`while (true) {}`, invoke, 120*time.Millisecond, RunOptions{})
	if err == nil || !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("expected timeout error, got %v", err)
	}
	if !ex.CurrentProgress().SessionReset {
		t.Fatal("expected SessionReset after timeout")
	}
}

func TestToJSValueSemanticsAndIsolation(t *testing.T) {
	type taggedItem struct {
		ID      string `json:"item_id"`
		Count   int    `json:"count"`
		Skipped string `json:"skipped,omitempty"`
	}

	vm := goja.New()
	var nilMap map[string]any
	var nilMapSlice []map[string]any
	var nilAnySlice []any
	var nilStrSlice []string

	origChild := map[string]any{"ref": "s1:e1", "name": "Save", "enabled": true}
	origTags := []string{"primary", "cta"}
	orig := map[string]any{
		"nil_val":       nil,
		"nil_map":       nilMap,
		"nil_map_slice": nilMapSlice,
		"nil_any_slice": nilAnySlice,
		"nil_str_slice": nilStrSlice,
		"flag":          true,
		"title":         "Checkout",
		"count":         42,
		"big":           int64(9001),
		"ratio":         0.5,
		"tags":          origTags,
		"elements":      []map[string]any{origChild},
		"mixed":         []any{"a", 2, nil, map[string]any{"k": "v"}},
		"struct_val":    taggedItem{ID: "x1", Count: 3},
		"struct_slice":  []taggedItem{{ID: "x2", Count: 7}},
	}

	_ = vm.Set("data", toJSValue(vm, orig))
	v, err := vm.RunString(`(function() {
		if (data.nil_val !== null || data.nil_map !== null || data.nil_map_slice !== null || data.nil_any_slice !== null || data.nil_str_slice !== null) {
			throw new Error("expected null for nil values");
		}
		if (data.flag !== true || data.title !== "Checkout" || data.count !== 42 || data.big !== 9001 || data.ratio !== 0.5) {
			throw new Error("primitive mismatch");
		}
		if (!Array.isArray(data.tags) || !Array.isArray(data.elements) || !Array.isArray(data.mixed) || !Array.isArray(data.struct_slice)) {
			throw new Error("Array.isArray failed");
		}
		if (data.tags.map(function(s) { return s.toUpperCase(); }).join(",") !== "PRIMARY,CTA") {
			throw new Error("array .map failed");
		}
		if (data.elements.filter(function(e) { return e.enabled; }).length !== 1) {
			throw new Error("array .filter failed");
		}
		if (data.struct_val.item_id !== "x1" || data.struct_val.count !== 3 || ("skipped" in data.struct_val)) {
			throw new Error("struct json tag / omitempty failed: " + JSON.stringify(data.struct_val));
		}
		if (data.struct_slice[0].item_id !== "x2" || data.struct_slice[0].count !== 7) {
			throw new Error("struct slice conversion failed");
		}
		var keys = Object.keys(data.elements[0]).sort().join(",");
		if (keys !== "enabled,name,ref") {
			throw new Error("Object.keys mismatch: " + keys);
		}
		var seen = [];
		for (var k in data.elements[0]) {
			seen.push(k);
		}
		if (seen.sort().join(",") !== "enabled,name,ref") {
			throw new Error("for..in mismatch: " + seen.join(","));
		}

		// Mutate JS objects and arrays to verify Go cache isolation.
		data.title = "Mutated";
		data.extra = "added";
		data.elements[0].name = "Hacked";
		delete data.elements[0].enabled;
		data.tags.push("injected");

		var serialized = JSON.stringify(data.elements[0]);
		if (serialized !== '{"name":"Hacked","ref":"s1:e1"}' && serialized !== '{"ref":"s1:e1","name":"Hacked"}') {
			throw new Error("unexpected JSON.stringify after delete/mutate: " + serialized);
		}
		return "ok";
	})()`)
	if err != nil {
		t.Fatalf("JS semantics check failed: %v", err)
	}
	if v.String() != "ok" {
		t.Fatalf("unexpected JS return: %v", v)
	}

	// Verify underlying Go maps and slices were NOT mutated.
	if orig["title"] != "Checkout" {
		t.Fatalf("Go map top-level field was mutated: %v", orig["title"])
	}
	if _, exists := orig["extra"]; exists {
		t.Fatal("Go map gained JS-assigned property")
	}
	if origChild["name"] != "Save" || origChild["enabled"] != true {
		t.Fatalf("Go nested element map was mutated: %#v", origChild)
	}
	if len(origTags) != 2 {
		t.Fatalf("Go string slice was mutated: %#v", origTags)
	}
}

func TestExecutorLimitsAndResultFormatting(t *testing.T) {
	ex := New([]string{"noop"})
	invoke := func(name string, args []any) (any, error) {
		return map[string]any{"ok": true}, nil
	}

	// 1. MaxArgBytes: exact limit succeeds, 1 byte over fails.
	// JSON for a single string arg is `["<payload>"]` -> 4 bytes overhead.
	atLimit := strings.Repeat("a", MaxArgBytes-4)
	if exceedsMaxArgBytes([]any{atLimit}, MaxArgBytes) {
		t.Fatal("expected exact MaxArgBytes payload to be allowed")
	}
	if !exceedsMaxArgBytes([]any{atLimit + "b"}, MaxArgBytes) {
		t.Fatal("expected MaxArgBytes+1 payload to be rejected")
	}

	_, err := ex.Run(`noop("`+atLimit+`b")`, invoke, 2*time.Second, RunOptions{})
	if err == nil || !strings.Contains(err.Error(), "Browser helper arguments exceed one megabyte.") {
		t.Fatalf("expected MaxArgBytes error, got %v", err)
	}

	// 2. MaxSteps: 100 calls succeed, 101st fails with EXEC_STEP_LIMIT.
	progOK, err := ex.Run(`for (var i = 0; i < 100; i++) { noop(); } "done"`, invoke, 2*time.Second, RunOptions{})
	if err != nil || progOK.Result != "done" || len(progOK.Steps) != 100 {
		t.Fatalf("expected 100 steps to succeed, got prog=%+v err=%v", progOK, err)
	}
	_, err = ex.Run(`for (var i = 0; i < 101; i++) { noop(); }`, invoke, 2*time.Second, RunOptions{})
	if err == nil || !strings.Contains(err.Error(), "at most 100 browser helpers") {
		t.Fatalf("expected MaxSteps error, got %v", err)
	}

	// 3. Result normalization (int64 -> float64) without json.Unmarshal.
	progNorm, err := ex.Run(`({ count: 7, nested: [1, 2, { n: 3 }] })`, invoke, 2*time.Second, RunOptions{})
	if err != nil || !progNorm.HasResult || progNorm.ResultTruncated || progNorm.ResultText != "" {
		t.Fatalf("unexpected normalized result: prog=%+v err=%v", progNorm, err)
	}
	resMap, ok := progNorm.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map[string]any result, got %T", progNorm.Result)
	}
	if c, ok := resMap["count"].(float64); !ok || c != 7 {
		t.Fatalf("expected count to be float64(7), got %T(%v)", resMap["count"], resMap["count"])
	}
	nested, ok := resMap["nested"].([]any)
	if !ok || len(nested) != 3 {
		t.Fatalf("expected nested []any of len 3, got %#v", resMap["nested"])
	}
	if n0, ok := nested[0].(float64); !ok || n0 != 1 {
		t.Fatalf("expected nested[0] to be float64(1), got %T(%v)", nested[0], nested[0])
	}
	innerMap, ok := nested[2].(map[string]any)
	if !ok {
		t.Fatalf("expected nested[2] map, got %T", nested[2])
	}
	if n3, ok := innerMap["n"].(float64); !ok || n3 != 3 {
		t.Fatalf("expected nested[2].n to be float64(3), got %T(%v)", innerMap["n"], innerMap["n"])
	}

	// 4. MaxOutputChars exact boundary: JSON string `"xxxx"` has 2 quote bytes.
	exactStr := strings.Repeat("x", MaxOutputChars-2)
	progExact, err := ex.Run(`"`+exactStr+`"`, invoke, 2*time.Second, RunOptions{})
	if err != nil || !progExact.HasResult || progExact.ResultTruncated || progExact.ResultText != "" || progExact.Result != exactStr {
		t.Fatalf("expected exact MaxOutputChars result to stay structured, got HasResult=%v Truncated=%v TextLen=%d err=%v",
			progExact.HasResult, progExact.ResultTruncated, len(progExact.ResultText), err)
	}

	progOver, err := ex.Run(`"`+exactStr+`y"`, invoke, 2*time.Second, RunOptions{})
	if err != nil || progOver.HasResult || !progOver.ResultTruncated || len(progOver.ResultText) != MaxOutputChars {
		t.Fatalf("expected MaxOutputChars+1 result to truncate, got HasResult=%v Truncated=%v TextLen=%d err=%v",
			progOver.HasResult, progOver.ResultTruncated, len(progOver.ResultText), err)
	}
}

func TestFindElementAllocRegression(t *testing.T) {
	ex := New([]string{"page_info", "click", "fill"})
	snap := makeBenchSnapshot(500)
	invoke := func(name string, args []any) (any, error) {
		return snap, nil
	}

	// Warm up VM and JIT/caches.
	prog, err := ex.Run(`find_element("Submit Order").ref`, invoke, 5*time.Second, RunOptions{})
	if err != nil || prog.Result != "s1:e500" {
		t.Fatalf("warmup find_element failed: prog=%+v err=%v", prog, err)
	}

	const maxAllowedAllocs = 5000.0
	allocs := testing.AllocsPerRun(20, func() {
		p, rerr := ex.Run(`find_element("Submit Order").ref`, invoke, 5*time.Second, RunOptions{})
		if rerr != nil || p.Result != "s1:e500" {
			t.Fatalf("find_element failed during alloc check: prog=%+v err=%v", p, rerr)
		}
	})
	if allocs > maxAllowedAllocs {
		t.Fatalf("find_element(500 elements) allocated %.0f allocs/run, exceeding cap %.0f (JSON round-trip regression?)", allocs, maxAllowedAllocs)
	}
}
