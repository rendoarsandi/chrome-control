package exec

import (
	"fmt"
	"testing"
	"time"

	"github.com/dop251/goja"
)

func makeBenchSnapshot(n int) map[string]any {
	elements := make([]map[string]any, n)
	for i := 0; i < n; i++ {
		role := "link"
		tag := "a"
		name := fmt.Sprintf("Item %d", i)
		if i == n-1 {
			role = "button"
			tag = "button"
			name = "Submit Order"
		} else if i%5 == 0 {
			role = "textbox"
			tag = "input"
			name = fmt.Sprintf("Field %d", i)
		}
		elements[i] = map[string]any{
			"ref":         fmt.Sprintf("s1:e%d", i+1),
			"role":        role,
			"tag":         tag,
			"name":        name,
			"placeholder": "",
			"value":       "",
			"href":        fmt.Sprintf("https://example.com/item/%d", i),
			"frame_id":    "frame_0",
			"in_viewport": i < 40 || i == n-1,
			"disabled":    false,
			"focused":     false,
		}
	}
	return map[string]any{
		"ok":                 true,
		"snapshot_id":        "s1",
		"tab_id":             "tab_1",
		"url":                "https://example.com/checkout",
		"title":              "Checkout",
		"format":             "json",
		"element_count":      n,
		"elements_truncated": false,
		"frames": []map[string]any{
			{"frame_id": "frame_0", "url": "https://example.com/checkout", "title": "Checkout", "text": "Checkout page"},
		},
		"elements": elements,
	}
}

func BenchmarkToJSValue(b *testing.B) {
	for _, n := range []int{80, 250, 500} {
		b.Run(fmt.Sprintf("elements=%d", n), func(b *testing.B) {
			vm := goja.New()
			snap := makeBenchSnapshot(n)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_ = toJSValue(vm, snap)
			}
		})
	}
}

func BenchmarkPageInfoBridge(b *testing.B) {
	for _, n := range []int{80, 250, 500} {
		b.Run(fmt.Sprintf("elements=%d", n), func(b *testing.B) {
			ex := New([]string{"page_info", "click", "fill"})
			snap := makeBenchSnapshot(n)
			invoke := func(name string, args []any) (any, error) {
				return snap, nil
			}
			// Warm up VM once.
			if _, err := ex.Run(`page_info().elements.length`, invoke, 5*time.Second, RunOptions{}); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := ex.Run(`page_info().elements.length`, invoke, 5*time.Second, RunOptions{}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkBuiltinFindAndClick(b *testing.B) {
	for _, n := range []int{80, 250, 500} {
		snap := makeBenchSnapshot(n)
		invoke := func(name string, args []any) (any, error) {
			switch name {
			case "page_info":
				return snap, nil
			case "click":
				return map[string]any{"ok": true, "executed": true, "ref": args[0]}, nil
			}
			return nil, nil
		}

		b.Run(fmt.Sprintf("find_element/elements=%d", n), func(b *testing.B) {
			ex := New([]string{"page_info", "click", "fill"})
			if _, err := ex.Run(`find_element("Submit Order").ref`, invoke, 5*time.Second, RunOptions{}); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := ex.Run(`find_element("Submit Order").ref`, invoke, 5*time.Second, RunOptions{}); err != nil {
					b.Fatal(err)
				}
			}
		})

		b.Run(fmt.Sprintf("click_text/elements=%d", n), func(b *testing.B) {
			ex := New([]string{"page_info", "click", "fill"})
			if _, err := ex.Run(`click_text("Submit Order").executed`, invoke, 5*time.Second, RunOptions{}); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := ex.Run(`click_text("Submit Order").executed`, invoke, 5*time.Second, RunOptions{}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkRunResult(b *testing.B) {
	for _, n := range []int{80, 250, 500} {
		b.Run(fmt.Sprintf("elements=%d", n), func(b *testing.B) {
			ex := New([]string{"page_info"})
			// Build a JS return payload sized proportionally (staying under MaxOutputChars for 80/250 and testing realistic result sizes).
			code := fmt.Sprintf(`(function() {
				var out = [];
				for (var i = 0; i < %d; i++) {
					out.push({ i: i, ref: "s1:e" + i, ok: true });
				}
				return { count: out.length, items: out };
			})()`, n)
			invoke := func(name string, args []any) (any, error) {
				return nil, nil
			}
			if _, err := ex.Run(code, invoke, 5*time.Second, RunOptions{}); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := ex.Run(code, invoke, 5*time.Second, RunOptions{}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
