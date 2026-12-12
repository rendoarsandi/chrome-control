package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/rendoarsandi/chrome-control/internal/config"
)

func TestEvaluateSubframeDoesNotEnableRuntime(t *testing.T) {
	var (
		mu             sync.Mutex
		runtimeEnabled int
		nextCtxID      = 300
		frameToCtx     = make(map[string]int)
		ctxToFrame     = make(map[int]string)
		evalContexts   []int
	)

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	mux := http.NewServeMux()
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Browser":              "Chrome/130.0.0.0",
			"webSocketDebuggerUrl": "ws://" + r.Host + "/devtools/browser/mock",
		})
	})
	mux.HandleFunc("/devtools/browser/mock", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		var writeMu sync.Mutex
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
			case "Runtime.enable":
				mu.Lock()
				runtimeEnabled++
				mu.Unlock()
				resp["result"] = map[string]any{}
			case "Target.getTargets":
				resp["result"] = map[string]any{
					"targetInfos": []map[string]any{
						{"targetId": "T1", "type": "page", "title": "Protected", "url": "https://example.test/app"},
					},
				}
			case "Target.attachToTarget":
				resp["result"] = map[string]any{"sessionId": "S_T1"}
			case "Target.activateTarget", "Page.enable", "DOM.enable", "Page.setInterceptFileChooserDialog":
				resp["result"] = map[string]any{}
			case "Page.getFrameTree":
				resp["result"] = map[string]any{
					"frameTree": map[string]any{
						"frame": map[string]any{"id": "F_0", "url": "https://example.test/app"},
						"childFrames": []map[string]any{
							{"frame": map[string]any{"id": "F_1", "parentId": "F_0", "url": "https://example.test/f1"}},
							{"frame": map[string]any{"id": "F_2", "parentId": "F_0", "url": "https://example.test/f2"}},
							{"frame": map[string]any{"id": "F_3", "parentId": "F_0", "url": "https://example.test/f3"}},
						},
					},
				}
			case "Page.createIsolatedWorld":
				frameID, _ := req.Params["frameId"].(string)
				mu.Lock()
				nextCtxID++
				cid := nextCtxID
				frameToCtx[frameID] = cid
				ctxToFrame[cid] = frameID
				mu.Unlock()
				resp["result"] = map[string]any{"executionContextId": cid}
			case "Runtime.evaluate":
				expr, _ := req.Params["expression"].(string)
				cid := 0
				if f, ok := req.Params["contextId"].(float64); ok {
					cid = int(f)
				}
				mu.Lock()
				fid := ctxToFrame[cid]
				if expr == "document.body.innerText" {
					evalContexts = append(evalContexts, cid)
				}
				mu.Unlock()
				switch {
				case strings.Contains(expr, "document.readyState"):
					resp["result"] = map[string]any{"result": map[string]any{"type": "string", "value": "complete"}}
				case strings.Contains(expr, "chrome-control.observation"):
					resp["result"] = map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{
						"stamp":              "stamp_" + fid,
						"title":              "Protected",
						"text":               "body " + fid,
						"text_truncated":     false,
						"elements_truncated": false,
						"elements": []map[string]any{
							{"index": 0, "tag": "button", "role": "button", "name": "Next", "disabled": false, "in_viewport": true},
						},
					}}}
				case expr == "document.body.innerText":
					resp["result"] = map[string]any{"result": map[string]any{"type": "string", "value": fmt.Sprintf("innerText from %s", fid)}}
				default:
					resp["result"] = map[string]any{"result": map[string]any{"type": "object", "value": map[string]any{"ok": true}}}
				}
			default:
				resp["result"] = map[string]any{}
			}

			writeMu.Lock()
			_ = conn.WriteJSON(resp)
			writeMu.Unlock()
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctrl := NewController(config.Config{
		Endpoint:       srv.URL,
		ActionTimeout:  5000,
		RequestTimeout: 10000,
		SnapshotFormat: "json",
	}, Options{})
	defer ctrl.Disconnect()

	ctx := context.Background()
	if _, err := ctrl.Connect(ctx); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	tabs, err := ctrl.Tabs(ctx)
	if err != nil || len(tabs) == 0 {
		t.Fatalf("Tabs failed: %v", err)
	}
	tabID := tabs[0].TabID
	if _, err := ctrl.SelectTab(ctx, tabID); err != nil {
		t.Fatalf("SelectTab failed: %v", err)
	}
	if _, err := ctrl.Snapshot(ctx, SnapshotOptions{TabID: tabID, Format: "json"}); err != nil {
		t.Fatalf("Snapshot failed: %v", err)
	}

	out, err := ctrl.Evaluate(ctx, tabID, "frame_3", "document.body.innerText", true)
	if err != nil {
		t.Fatalf("Evaluate on frame_3 failed: %v", err)
	}
	if out["executed"] != true {
		t.Fatalf("expected executed=true, got %#v", out)
	}
	if out["result"] != "innerText from F_3" {
		t.Fatalf("expected result from F_3 isolated world, got %#v", out["result"])
	}
	if _, ok := out["snapshot"].(map[string]any); !ok {
		t.Fatalf("expected snapshot in evaluate response, got %#v", out["snapshot"])
	}

	mu.Lock()
	gotRuntimeEnabled := runtimeEnabled
	f3Ctx := frameToCtx["F_3"]
	gotEvalContexts := append([]int(nil), evalContexts...)
	mu.Unlock()

	if gotRuntimeEnabled != 0 {
		t.Fatalf("expected 0 Runtime.enable calls on subframe browser_evaluate, got %d", gotRuntimeEnabled)
	}
	if len(gotEvalContexts) != 1 || gotEvalContexts[0] != f3Ctx {
		t.Fatalf("expected document.body.innerText to run in F_3 isolated context %d, got %v", f3Ctx, gotEvalContexts)
	}
}
