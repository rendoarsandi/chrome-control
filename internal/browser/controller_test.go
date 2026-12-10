package browser

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/rendoarsandi/chrome-control/internal/cdp"
	"github.com/rendoarsandi/chrome-control/internal/config"
	"github.com/rendoarsandi/chrome-control/internal/errs"
)

type recordedCDPCall struct {
	ID        int64  `json:"id"`
	SessionID string `json:"sessionId"`
	Method    string `json:"method"`
}

func startMockCDPClient(t *testing.T, handler func(req recordedCDPCall) (result any, cdpErr map[string]any)) *cdp.Client {
	t.Helper()
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var req recordedCDPCall
			if err := json.Unmarshal(data, &req); err != nil {
				return
			}
			resp := map[string]any{"id": req.ID}
			result, cdpErr := handler(req)
			if cdpErr != nil {
				resp["error"] = cdpErr
			} else {
				if result == nil {
					result = map[string]any{}
				}
				resp["result"] = result
			}
			payload, err := json.Marshal(resp)
			if err != nil {
				return
			}
			if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	cl, err := cdp.Dial(context.Background(), wsURL)
	if err != nil {
		t.Fatalf("cdp.Dial failed: %v", err)
	}
	t.Cleanup(func() { _ = cl.Close() })
	return cl
}

func TestEnsureDomainEnabled_NotConnected(t *testing.T) {
	tests := []struct {
		name  string
		call  func(c *BrowserController, ctx context.Context, ps *PageState) error
		check func(ps *PageState) bool
	}{
		{
			name: "runtime",
			call: func(c *BrowserController, ctx context.Context, ps *PageState) error {
				return c.ensureRuntimeEnabled(ctx, ps)
			},
			check: func(ps *PageState) bool { return ps.runtimeEnabled },
		},
		{
			name: "dom",
			call: func(c *BrowserController, ctx context.Context, ps *PageState) error {
				return c.ensureDOMEnabled(ctx, ps)
			},
			check: func(ps *PageState) bool { return ps.domEnabled },
		},
		{
			name: "accessibility",
			call: func(c *BrowserController, ctx context.Context, ps *PageState) error {
				return c.ensureAccessibilityEnabled(ctx, ps)
			},
			check: func(ps *PageState) bool { return ps.accessibilityEnabled },
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := NewController(config.Config{}, Options{})
			ps := &PageState{SessionID: "sess-1"}

			err := tc.call(ctrl, context.Background(), ps)
			if err == nil {
				t.Fatalf("expected NOT_CONNECTED error, got nil")
			}
			var ce *errs.ControlError
			if !errors.As(err, &ce) {
				t.Fatalf("expected *errs.ControlError, got %T (%v)", err, err)
			}
			if ce.Code != "NOT_CONNECTED" {
				t.Fatalf("expected error code NOT_CONNECTED, got %q", ce.Code)
			}
			if tc.check(ps) {
				t.Fatalf("expected domain flag to remain false when client is nil")
			}
		})
	}
}

func TestEnsureDomainEnabled_EnableAndIdempotent(t *testing.T) {
	tests := []struct {
		name       string
		wantMethod string
		call       func(c *BrowserController, ctx context.Context, ps *PageState) error
		check      func(ps *PageState) bool
	}{
		{
			name:       "runtime",
			wantMethod: "Runtime.enable",
			call: func(c *BrowserController, ctx context.Context, ps *PageState) error {
				return c.ensureRuntimeEnabled(ctx, ps)
			},
			check: func(ps *PageState) bool { return ps.runtimeEnabled },
		},
		{
			name:       "dom",
			wantMethod: "DOM.enable",
			call: func(c *BrowserController, ctx context.Context, ps *PageState) error {
				return c.ensureDOMEnabled(ctx, ps)
			},
			check: func(ps *PageState) bool { return ps.domEnabled },
		},
		{
			name:       "accessibility",
			wantMethod: "Accessibility.enable",
			call: func(c *BrowserController, ctx context.Context, ps *PageState) error {
				return c.ensureAccessibilityEnabled(ctx, ps)
			},
			check: func(ps *PageState) bool { return ps.accessibilityEnabled },
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu    sync.Mutex
				calls []recordedCDPCall
			)
			ps := &PageState{SessionID: "sess-" + tc.name}
			cl := startMockCDPClient(t, func(req recordedCDPCall) (any, map[string]any) {
				// Verify ps.mu is not held across the network call.
				ps.mu.Lock()
				ps.mu.Unlock()

				mu.Lock()
				calls = append(calls, req)
				mu.Unlock()
				return map[string]any{}, nil
			})

			ctrl := NewController(config.Config{}, Options{})
			ctrl.client = cl

			if err := tc.call(ctrl, context.Background(), ps); err != nil {
				t.Fatalf("first call failed: %v", err)
			}
			if !tc.check(ps) {
				t.Fatalf("expected domain flag to be true after first call")
			}

			// Repeat call should be idempotent and not issue another CDP call.
			if err := tc.call(ctrl, context.Background(), ps); err != nil {
				t.Fatalf("second call failed: %v", err)
			}

			mu.Lock()
			gotCalls := append([]recordedCDPCall(nil), calls...)
			mu.Unlock()

			if len(gotCalls) != 1 {
				t.Fatalf("expected 1 CDP call, got %d: %+v", len(gotCalls), gotCalls)
			}
			if gotCalls[0].Method != tc.wantMethod {
				t.Fatalf("expected method %q, got %q", tc.wantMethod, gotCalls[0].Method)
			}
			if gotCalls[0].SessionID != ps.SessionID {
				t.Fatalf("expected sessionID %q, got %q", ps.SessionID, gotCalls[0].SessionID)
			}
		})
	}
}

func TestEnsureDomainEnabled_RetryAfterFailure(t *testing.T) {
	tests := []struct {
		name       string
		wantMethod string
		call       func(c *BrowserController, ctx context.Context, ps *PageState) error
		check      func(ps *PageState) bool
	}{
		{
			name:       "runtime",
			wantMethod: "Runtime.enable",
			call: func(c *BrowserController, ctx context.Context, ps *PageState) error {
				return c.ensureRuntimeEnabled(ctx, ps)
			},
			check: func(ps *PageState) bool { return ps.runtimeEnabled },
		},
		{
			name:       "dom",
			wantMethod: "DOM.enable",
			call: func(c *BrowserController, ctx context.Context, ps *PageState) error {
				return c.ensureDOMEnabled(ctx, ps)
			},
			check: func(ps *PageState) bool { return ps.domEnabled },
		},
		{
			name:       "accessibility",
			wantMethod: "Accessibility.enable",
			call: func(c *BrowserController, ctx context.Context, ps *PageState) error {
				return c.ensureAccessibilityEnabled(ctx, ps)
			},
			check: func(ps *PageState) bool { return ps.accessibilityEnabled },
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu       sync.Mutex
				attempts int
			)
			cl := startMockCDPClient(t, func(req recordedCDPCall) (any, map[string]any) {
				mu.Lock()
				attempts++
				attempt := attempts
				mu.Unlock()
				if attempt == 1 {
					return nil, map[string]any{
						"code":    -32000,
						"message": "temporary domain failure",
					}
				}
				return map[string]any{}, nil
			})

			ctrl := NewController(config.Config{}, Options{})
			ctrl.client = cl
			ps := &PageState{SessionID: "sess-retry-" + tc.name}

			if err := tc.call(ctrl, context.Background(), ps); err == nil {
				t.Fatalf("expected first call to fail")
			}
			if tc.check(ps) {
				t.Fatalf("expected domain flag to remain false after failed CDP call")
			}

			// Second call should retry and succeed.
			if err := tc.call(ctrl, context.Background(), ps); err != nil {
				t.Fatalf("retry call failed: %v", err)
			}
			if !tc.check(ps) {
				t.Fatalf("expected domain flag to be true after successful retry")
			}

			// Third call should be a no-op.
			if err := tc.call(ctrl, context.Background(), ps); err != nil {
				t.Fatalf("third call failed: %v", err)
			}

			mu.Lock()
			gotAttempts := attempts
			mu.Unlock()
			if gotAttempts != 2 {
				t.Fatalf("expected 2 total CDP attempts (fail + retry), got %d", gotAttempts)
			}
		})
	}
}
