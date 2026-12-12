package media_test

import (
	"testing"

	"github.com/dop251/goja"
	"github.com/rendoarsandi/chrome-control/internal/media"
)

func TestCountAndFindMediaElementAtMatchFindFrameMediaElementsJS(t *testing.T) {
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
		const findAll = ` + media.FindFrameMediaElementsJS + `;
		const countAll = ` + media.CountFrameMediaElementsJS + `;
		const findAt = ` + media.FindFrameMediaElementAtJS + `;
	`
	if _, err := vm.RunString(setup); err != nil {
		t.Fatalf("failed to compile media JS helpers: %v", err)
	}

	for _, mediaType := range []string{"any", "video", "audio"} {
		t.Run("mediaType="+mediaType, func(t *testing.T) {
			allVal, err := vm.RunString(`findAll({mediaType: '` + mediaType + `'}).map(e => e.id)`)
			if err != nil {
				t.Fatalf("findAll failed: %v", err)
			}
			allIDs, ok := allVal.Export().([]any)
			if !ok {
				t.Fatalf("unexpected findAll export: %T", allVal.Export())
			}

			cntVal, err := vm.RunString(`countAll({mediaType: '` + mediaType + `'})`)
			if err != nil {
				t.Fatalf("countAll failed: %v", err)
			}
			if got := cntVal.ToInteger(); got != int64(len(allIDs)) {
				t.Fatalf("countAll = %d, want %d", got, len(allIDs))
			}

			for i, wantID := range allIDs {
				elVal, err := vm.RunString(`(() => { const el = findAt({mediaType: '` + mediaType + `', index: ` + string(rune('0'+i)) + `}); return el ? el.id : null; })()`)
				if err != nil {
					t.Fatalf("findAt(%d) failed: %v", i, err)
				}
				if got := elVal.Export(); got != wantID {
					t.Fatalf("findAt(%d) = %v, want %v", i, got, wantID)
				}
			}

			// Out-of-bounds and negative index return null.
			oobVal, err := vm.RunString(`findAt({mediaType: '` + mediaType + `', index: 99}) === null`)
			if err != nil || !oobVal.ToBoolean() {
				t.Fatalf("expected findAt(99) === null, got %v err=%v", oobVal, err)
			}
			negVal, err := vm.RunString(`findAt({mediaType: '` + mediaType + `', index: -1}) === null`)
			if err != nil || !negVal.ToBoolean() {
				t.Fatalf("expected findAt(-1) === null, got %v err=%v", negVal, err)
			}
		})
	}
}
