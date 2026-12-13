package media_test

import (
	"strconv"
	"testing"

	"github.com/dop251/goja"
	"github.com/rendoarsandi/chrome-control/internal/media"
)

func TestCountAndFindFrameMediaElementAt(t *testing.T) {
	vm := goja.New()
	setup := `
		function makeNode(id, tag, shadowRoot) {
			return { id, tag, shadowRoot: shadowRoot || null };
		}
		function makeRoot(nodes) {
			return {
				querySelectorAll(sel) {
					if (sel === '*') return nodes;
					const tags = sel.split(',').map(s => s.trim());
					return nodes.filter(n => tags.includes(n.tag));
				}
			};
		}
		const nestedShadow = makeRoot([
			makeNode('a2', 'audio'),
			makeNode('v3', 'video'),
		]);
		const hostShadow = makeRoot([
			makeNode('v2', 'video'),
			makeNode('nestedHost', 'div', nestedShadow),
		]);
		var document = makeRoot([
			makeNode('v1', 'video'),
			makeNode('a1', 'audio'),
			makeNode('host', 'div', hostShadow),
		]);
		const countAll = ` + media.CountFrameMediaElementsJS + `;
		const findAt = ` + media.FindFrameMediaElementAtJS + `;
	`
	if _, err := vm.RunString(setup); err != nil {
		t.Fatalf("failed to compile media JS helpers: %v", err)
	}

	cases := []struct {
		mediaType string
		wantIDs   []string
	}{
		{mediaType: "any", wantIDs: []string{"v1", "a1", "v2", "a2", "v3"}},
		{mediaType: "video", wantIDs: []string{"v1", "v2", "v3"}},
		{mediaType: "audio", wantIDs: []string{"a1", "a2"}},
	}

	for _, tc := range cases {
		t.Run("mediaType="+tc.mediaType, func(t *testing.T) {
			cntVal, err := vm.RunString(`countAll({mediaType: '` + tc.mediaType + `'})`)
			if err != nil {
				t.Fatalf("countAll failed: %v", err)
			}
			if got := cntVal.ToInteger(); got != int64(len(tc.wantIDs)) {
				t.Fatalf("countAll = %d, want %d", got, len(tc.wantIDs))
			}

			for i, wantID := range tc.wantIDs {
				elVal, err := vm.RunString(`(() => { const el = findAt({mediaType: '` + tc.mediaType + `', index: ` + strconv.Itoa(i) + `}); return el ? el.id : null; })()`)
				if err != nil {
					t.Fatalf("findAt(%d) failed: %v", i, err)
				}
				if got := elVal.Export(); got != wantID {
					t.Fatalf("findAt(%d) = %v, want %v", i, got, wantID)
				}
			}

			// Out-of-bounds and negative index return null.
			for _, idx := range []int{len(tc.wantIDs), 99, -1} {
				nullVal, err := vm.RunString(`findAt({mediaType: '` + tc.mediaType + `', index: ` + strconv.Itoa(idx) + `}) === null`)
				if err != nil || !nullVal.ToBoolean() {
					t.Fatalf("expected findAt(%d) === null, got %v err=%v", idx, nullVal, err)
				}
			}
		})
	}
}
