package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type recordedRequest struct {
	ID        int64          `json:"id"`
	SessionID string         `json:"sessionId"`
	Method    string         `json:"method"`
	Params    map[string]any `json:"params"`
}

func startMockCDPServer(t *testing.T, handler func(conn *websocket.Conn, writeMu *sync.Mutex, req recordedRequest)) *httptest.Server {
	t.Helper()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		var writeMu sync.Mutex
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var req recordedRequest
			if err := json.Unmarshal(data, &req); err != nil {
				continue
			}
			handler(conn, &writeMu, req)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func dialMockCDP(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	cl, err := Dial(context.Background(), wsURL)
	if err != nil {
		t.Fatalf("Dial(%s): %v", wsURL, err)
	}
	t.Cleanup(func() { _ = cl.Close() })
	return cl
}

func TestCallBatchFIFOWireOrder(t *testing.T) {
	var mu sync.Mutex
	var received []recordedRequest

	srv := startMockCDPServer(t, func(conn *websocket.Conn, writeMu *sync.Mutex, req recordedRequest) {
		mu.Lock()
		received = append(received, req)
		mu.Unlock()

		// Reply concurrently so we also verify pipelined response handling.
		go func() {
			writeMu.Lock()
			_ = conn.WriteJSON(map[string]any{
				"id":        req.ID,
				"sessionId": req.SessionID,
				"result":    map[string]any{},
			})
			writeMu.Unlock()
		}()
	})

	cl := dialMockCDP(t, srv)

	cmds := []BatchCommand{
		{Method: "Input.dispatchMouseEvent", Params: map[string]any{"type": "mouseMoved", "seq": 0}},
		{Method: "Input.dispatchMouseEvent", Params: map[string]any{"type": "mousePressed", "seq": 1}},
		{Method: "Input.dispatchMouseEvent", Params: map[string]any{"type": "mouseReleased", "seq": 2}},
		{Method: "Input.dispatchMouseEvent", Params: map[string]any{"type": "mousePressed", "seq": 3}},
		{Method: "Input.dispatchMouseEvent", Params: map[string]any{"type": "mouseReleased", "seq": 4}},
	}

	// Run a concurrent Call alongside CallBatch to verify writeMu prevents mid-batch interleaving.
	var wg sync.WaitGroup
	wg.Add(2)
	var batchErr, singleErr error
	go func() {
		defer wg.Done()
		batchErr = cl.CallBatch(context.Background(), "S1", cmds)
	}()
	go func() {
		defer wg.Done()
		singleErr = cl.Call(context.Background(), "S1", "Runtime.evaluate", map[string]any{"expression": "1"}, nil)
	}()
	wg.Wait()

	if batchErr != nil {
		t.Fatalf("CallBatch error: %v", batchErr)
	}
	if singleErr != nil {
		t.Fatalf("Call error: %v", singleErr)
	}

	mu.Lock()
	got := append([]recordedRequest(nil), received...)
	mu.Unlock()

	if len(got) != len(cmds)+1 {
		t.Fatalf("received %d requests, want %d", len(got), len(cmds)+1)
	}

	// Find where the batch starts (either index 0 or index 1, never split by Runtime.evaluate).
	start := -1
	for i, req := range got {
		if req.Method == "Input.dispatchMouseEvent" {
			start = i
			break
		}
	}
	if start != 0 && start != 1 {
		t.Fatalf("unexpected batch start index %d in %+v", start, got)
	}
	for i := 0; i < len(cmds); i++ {
		req := got[start+i]
		if req.Method != "Input.dispatchMouseEvent" {
			t.Fatalf("batch interleaved at offset %d: got method %q", i, req.Method)
		}
		if req.SessionID != "S1" {
			t.Fatalf("batch[%d] sessionId = %q, want S1", i, req.SessionID)
		}
		if int(req.Params["seq"].(float64)) != i {
			t.Fatalf("batch[%d] seq = %v, want %d (FIFO order violated)", i, req.Params["seq"], i)
		}
		if i > 0 && req.ID <= got[start+i-1].ID {
			t.Fatalf("batch[%d] ID %d not strictly greater than %d", i, req.ID, got[start+i-1].ID)
		}
	}

	cl.mu.Lock()
	pendingCount := len(cl.pending)
	cl.mu.Unlock()
	if pendingCount != 0 {
		t.Fatalf("pending map has %d leaked entries, want 0", pendingCount)
	}
}

func TestCallBatchContextCancelCleanup(t *testing.T) {
	firstReplied := make(chan struct{})
	releaseLate := make(chan struct{})
	lateReplied := make(chan struct{})

	var mu sync.Mutex
	var held []recordedRequest

	srv := startMockCDPServer(t, func(conn *websocket.Conn, writeMu *sync.Mutex, req recordedRequest) {
		mu.Lock()
		held = append(held, req)
		count := len(held)
		mu.Unlock()

		if count == 1 {
			writeMu.Lock()
			_ = conn.WriteJSON(map[string]any{"id": req.ID, "result": map[string]any{}})
			writeMu.Unlock()
			close(firstReplied)
			return
		}
		if count == 4 {
			go func() {
				<-releaseLate
				mu.Lock()
				toSend := append([]recordedRequest(nil), held[1:]...)
				mu.Unlock()
				for _, r := range toSend {
					writeMu.Lock()
					_ = conn.WriteJSON(map[string]any{"id": r.ID, "result": map[string]any{}})
					writeMu.Unlock()
				}
				close(lateReplied)
			}()
		}
	})

	cl := dialMockCDP(t, srv)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-firstReplied
		cancel()
	}()

	cmds := []BatchCommand{
		{Method: "Input.dispatchKeyEvent", Params: map[string]any{"seq": 0}},
		{Method: "Input.dispatchKeyEvent", Params: map[string]any{"seq": 1}},
		{Method: "Input.dispatchKeyEvent", Params: map[string]any{"seq": 2}},
		{Method: "Input.dispatchKeyEvent", Params: map[string]any{"seq": 3}},
	}
	err := cl.CallBatch(ctx, "S1", cmds)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("CallBatch error = %v, want context.Canceled", err)
	}

	cl.mu.Lock()
	pendingCount := len(cl.pending)
	cl.mu.Unlock()
	if pendingCount != 0 {
		t.Fatalf("pending map has %d leaked entries after cancel, want 0", pendingCount)
	}

	// Send late responses and confirm readLoop handles them without blocking.
	close(releaseLate)
	select {
	case <-lateReplied:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for late responses to flush")
	}
}

func TestCallBatchWriteFailureCleanup(t *testing.T) {
	reqReceived := make(chan struct{}, 1)
	srv := startMockCDPServer(t, func(conn *websocket.Conn, writeMu *sync.Mutex, req recordedRequest) {
		// Withhold reply so the concurrent Call stays pending until failAll unblocks it.
		select {
		case reqReceived <- struct{}{}:
		default:
		}
	})

	cl := dialMockCDP(t, srv)

	otherErrCh := make(chan error, 1)
	go func() {
		otherErrCh <- cl.Call(context.Background(), "S1", "Page.noop", nil, nil)
	}()

	select {
	case <-reqReceived:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for background Call to reach server")
	}

	// Force deterministic write failure in CallBatch while client is still open.
	cl.writeMu.Lock()
	_ = cl.conn.SetWriteDeadline(time.Now().Add(-time.Second))
	cl.writeMu.Unlock()

	cmds := []BatchCommand{
		{Method: "Input.dispatchMouseEvent", Params: map[string]any{"type": "mouseMoved"}},
		{Method: "Input.dispatchMouseEvent", Params: map[string]any{"type": "mousePressed"}},
		{Method: "Input.dispatchMouseEvent", Params: map[string]any{"type": "mouseReleased"}},
	}
	err := cl.CallBatch(context.Background(), "S1", cmds)
	if err == nil {
		t.Fatalf("expected write failure error from CallBatch, got nil")
	}

	cl.mu.Lock()
	pendingCount := len(cl.pending)
	closed := cl.closed
	cl.mu.Unlock()
	if pendingCount != 0 {
		t.Fatalf("pending map has %d entries after write failure, want 0", pendingCount)
	}
	if !closed {
		t.Fatalf("expected client to be marked closed after write failure")
	}

	select {
	case otherErr := <-otherErrCh:
		if otherErr == nil {
			t.Fatalf("expected concurrent Call to fail after failAll, got nil")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("concurrent Call was not unblocked by failAll on CallBatch write failure")
	}
}

func TestCallBatchIgnoreError(t *testing.T) {
	srv := startMockCDPServer(t, func(conn *websocket.Conn, writeMu *sync.Mutex, req recordedRequest) {
		resp := map[string]any{"id": req.ID}
		if failMsg, ok := req.Params["fail"].(string); ok && failMsg != "" {
			resp["error"] = map[string]any{"code": -32000, "message": failMsg}
		} else {
			resp["result"] = map[string]any{}
		}
		writeMu.Lock()
		_ = conn.WriteJSON(resp)
		writeMu.Unlock()
	})

	cl := dialMockCDP(t, srv)

	t.Run("ignored_errors_do_not_fail_batch", func(t *testing.T) {
		cmds := []BatchCommand{
			{Method: "Input.dispatchKeyEvent", Params: map[string]any{"fail": "mod down ignored"}, IgnoreError: true},
			{Method: "Input.dispatchKeyEvent", Params: map[string]any{}},
			{Method: "Input.dispatchKeyEvent", Params: map[string]any{}},
			{Method: "Input.dispatchKeyEvent", Params: map[string]any{"fail": "mod up ignored"}, IgnoreError: true},
		}
		if err := cl.CallBatch(context.Background(), "S1", cmds); err != nil {
			t.Fatalf("CallBatch unexpected error: %v", err)
		}
	})

	t.Run("returns_first_required_error", func(t *testing.T) {
		cmds := []BatchCommand{
			{Method: "Input.dispatchKeyEvent", Params: map[string]any{"fail": "mod down ignored"}, IgnoreError: true},
			{Method: "Input.dispatchKeyEvent", Params: map[string]any{"fail": "first required error"}},
			{Method: "Input.dispatchKeyEvent", Params: map[string]any{"fail": "second required error"}},
			{Method: "Input.dispatchKeyEvent", Params: map[string]any{"fail": "mod up ignored"}, IgnoreError: true},
		}
		err := cl.CallBatch(context.Background(), "S1", cmds)
		if err == nil {
			t.Fatalf("expected error from required command, got nil")
		}
		if !strings.Contains(err.Error(), "first required error") {
			t.Fatalf("error = %q, want substring %q", err.Error(), "first required error")
		}
	})
}

func TestCallBatchEmptyAndClosed(t *testing.T) {
	srv := startMockCDPServer(t, func(conn *websocket.Conn, writeMu *sync.Mutex, req recordedRequest) {
		writeMu.Lock()
		_ = conn.WriteJSON(map[string]any{"id": req.ID, "result": map[string]any{}})
		writeMu.Unlock()
	})

	cl := dialMockCDP(t, srv)
	if err := cl.CallBatch(context.Background(), "S1", nil); err != nil {
		t.Fatalf("empty CallBatch error: %v", err)
	}

	_ = cl.Close()
	err := cl.CallBatch(context.Background(), "S1", []BatchCommand{
		{Method: "Input.dispatchMouseEvent", Params: map[string]any{"type": "mouseMoved"}},
	})
	if err == nil {
		t.Fatalf("expected error on closed client, got nil")
	}
	cl.mu.Lock()
	pendingCount := len(cl.pending)
	cl.mu.Unlock()
	if pendingCount != 0 {
		t.Fatalf("pending map has %d entries on closed client, want 0", pendingCount)
	}
}
