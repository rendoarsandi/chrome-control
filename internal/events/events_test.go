package events

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
)

func assertInactiveSlotsZeroed(t *testing.T, p *PageEvents) {
	t.Helper()
	if len(p.ring) == 0 {
		return
	}
	live := make(map[int]bool, p.count)
	for i := 0; i < p.count; i++ {
		live[(p.head+i)%len(p.ring)] = true
	}
	for idx, slot := range p.ring {
		if live[idx] {
			if slot.value == nil {
				t.Fatalf("live slot %d has nil value (head=%d count=%d)", idx, p.head, p.count)
			}
			continue
		}
		if slot.value != nil || slot.bytes != 0 {
			t.Fatalf("inactive slot %d retains reference or bytes: value!=nil=%v bytes=%d (head=%d count=%d)", idx, slot.value != nil, slot.bytes, p.head, p.count)
		}
	}
}

func TestPageEventsFIFOWrapAroundAndMaxQueueEvents(t *testing.T) {
	p := New()
	total := MaxQueueEvents + 50
	for i := 0; i < total; i++ {
		p.Push(map[string]any{
			"type": "request",
			"seq":  i,
		})
	}

	assertInactiveSlotsZeroed(t, p)

	res := p.Drain(nil, MaxQueueEvents)
	if res.Dropped != 50 {
		t.Fatalf("expected Dropped=50, got %d", res.Dropped)
	}
	if res.Remaining != 0 {
		t.Fatalf("expected Remaining=0, got %d", res.Remaining)
	}
	if len(res.Events) != MaxQueueEvents {
		t.Fatalf("expected %d events, got %d", MaxQueueEvents, len(res.Events))
	}
	for i, ev := range res.Events {
		got, _ := ev["seq"].(int)
		want := 50 + i
		if got != want {
			t.Fatalf("event %d: expected seq=%d, got %d", i, want, got)
		}
		if _, ok := ev["timestamp"].(int64); !ok {
			t.Fatalf("event %d: expected int64 timestamp", i)
		}
	}
	if p.head != 0 || p.count != 0 || p.bytes != 0 {
		t.Fatalf("expected empty ring after full drain, got head=%d count=%d bytes=%d", p.head, p.count, p.bytes)
	}
	assertInactiveSlotsZeroed(t, p)

	// Subsequent drain should report Dropped=0.
	res2 := p.Drain(nil, 10)
	if res2.Dropped != 0 || res2.Remaining != 0 || len(res2.Events) != 0 {
		t.Fatalf("expected empty second drain, got %+v", res2)
	}
}

func TestPageEventsMaxQueueBytesEviction(t *testing.T) {
	p := New()
	payload := strings.Repeat("a", MaxFieldLen)
	// Each event is ~4KB; pushing 100 (~400KB) exceeds MaxQueueBytes (262,144) before MaxQueueEvents (256).
	for i := 0; i < 100; i++ {
		p.Push(map[string]any{
			"type": "console",
			"seq":  i,
			"text": payload,
		})
	}

	if p.bytes > MaxQueueBytes {
		t.Fatalf("p.bytes=%d exceeds MaxQueueBytes=%d", p.bytes, MaxQueueBytes)
	}
	if p.dropped == 0 {
		t.Fatalf("expected byte-limit drops, got 0")
	}
	assertInactiveSlotsZeroed(t, p)

	expectedCount := p.count
	expectedDropped := p.dropped
	res := p.Drain(nil, MaxQueueEvents)
	if len(res.Events) != expectedCount {
		t.Fatalf("expected %d events, got %d", expectedCount, len(res.Events))
	}
	if res.Dropped != expectedDropped {
		t.Fatalf("expected Dropped=%d, got %d", expectedDropped, res.Dropped)
	}
	if res.Remaining != 0 || p.bytes != 0 {
		t.Fatalf("expected empty state after drain, remaining=%d bytes=%d", res.Remaining, p.bytes)
	}
	// Verify FIFO order of surviving events.
	startSeq := 100 - len(res.Events)
	for i, ev := range res.Events {
		if got, _ := ev["seq"].(int); got != startSeq+i {
			t.Fatalf("event %d: expected seq=%d, got %d", i, startSeq+i, got)
		}
	}
	assertInactiveSlotsZeroed(t, p)
}

func TestPageEventsFilteredAndPartialDrainWithWrapAround(t *testing.T) {
	p := New()
	// Advance head into the middle of the ring so subsequent pushes wrap around.
	for i := 0; i < 200; i++ {
		p.Push(map[string]any{"type": "warmup", "seq": i})
	}
	_ = p.Drain(nil, 200)
	// Push 150 items, then evict 50 via wrap-around by pushing more so head != 0.
	for i := 0; i < MaxQueueEvents+30; i++ {
		typ := "request"
		if i%3 == 1 {
			typ = "console"
		} else if i%3 == 2 {
			typ = "response"
		}
		p.Push(map[string]any{"type": typ, "seq": i})
	}
	if p.head == 0 {
		t.Fatalf("expected non-zero head after wrap-around")
	}

	// Drain up to 10 console events.
	res1 := p.Drain([]string{"console"}, 10)
	if len(res1.Events) != 10 {
		t.Fatalf("expected 10 console events, got %d", len(res1.Events))
	}
	if res1.Dropped != 30 {
		t.Fatalf("expected Dropped=30, got %d", res1.Dropped)
	}
	if res1.Remaining != MaxQueueEvents-10 {
		t.Fatalf("expected Remaining=%d, got %d", MaxQueueEvents-10, res1.Remaining)
	}
	for i, ev := range res1.Events {
		if ev["type"] != "console" {
			t.Fatalf("expected console event at %d, got %v", i, ev["type"])
		}
		if i > 0 && ev["seq"].(int) <= res1.Events[i-1]["seq"].(int) {
			t.Fatalf("expected strictly increasing seq, got %d after %d", ev["seq"].(int), res1.Events[i-1]["seq"].(int))
		}
	}
	assertInactiveSlotsZeroed(t, p)

	// Drain remaining console events and verify total bytes accounting.
	res2 := p.Drain([]string{"console"}, 1000)
	if res2.Dropped != 0 {
		t.Fatalf("expected Dropped=0 on second drain, got %d", res2.Dropped)
	}
	assertInactiveSlotsZeroed(t, p)

	// Drain all remaining events and verify none are console and FIFO order holds.
	res3 := p.Drain(nil, 1000)
	if res3.Remaining != 0 || p.bytes != 0 || p.head != 0 || p.count != 0 {
		t.Fatalf("expected empty buffer after draining all, got remaining=%d bytes=%d head=%d count=%d", res3.Remaining, p.bytes, p.head, p.count)
	}
	for i, ev := range res3.Events {
		if ev["type"] == "console" {
			t.Fatalf("unexpected console event remaining at %d", i)
		}
		if i > 0 && ev["seq"].(int) <= res3.Events[i-1]["seq"].(int) {
			t.Fatalf("expected strictly increasing seq, got %d after %d", ev["seq"].(int), res3.Events[i-1]["seq"].(int))
		}
	}
	assertInactiveSlotsZeroed(t, p)
}

func TestPageEventsOversizedSingleEventDrop(t *testing.T) {
	p := New()
	for i := 0; i < 5; i++ {
		p.Push(map[string]any{"type": "request", "seq": i})
	}

	// Build a single event whose estimated size exceeds MaxQueueBytes (262,144).
	oversized := map[string]any{"type": "console"}
	chunk := strings.Repeat("x", MaxFieldLen)
	for i := 0; i < 70; i++ {
		oversized[fmt.Sprintf("field_%02d", i)] = chunk
	}
	p.Push(oversized)

	if p.count != 0 || p.head != 0 || p.bytes != 0 {
		t.Fatalf("expected empty ring after oversized push, got head=%d count=%d bytes=%d", p.head, p.count, p.bytes)
	}
	if p.dropped != 6 {
		t.Fatalf("expected dropped=6 (5 existing + 1 oversized), got %d", p.dropped)
	}
	assertInactiveSlotsZeroed(t, p)

	// Verify buffer remains usable after oversized drop.
	p.Push(map[string]any{"type": "load"})
	res := p.Drain(nil, 10)
	if len(res.Events) != 1 || res.Dropped != 6 || res.Remaining != 0 {
		t.Fatalf("unexpected drain result after recovery: %+v", res)
	}
}

func TestPageEventsZeroValueLazyAlloc(t *testing.T) {
	var p PageEvents
	p.Push(map[string]any{"type": "load"})
	if len(p.ring) != MaxQueueEvents {
		t.Fatalf("expected lazily allocated ring of length %d, got %d", MaxQueueEvents, len(p.ring))
	}
	res := p.Drain(nil, 10)
	if len(res.Events) != 1 || res.Events[0]["type"] != "load" {
		t.Fatalf("unexpected drain result: %+v", res)
	}
	assertInactiveSlotsZeroed(t, &p)
}

func TestPageEventsCloseCleanup(t *testing.T) {
	p := New()
	unsubCalled := 0
	p.AddUnsub(func() { unsubCalled++ })
	p.Push(map[string]any{"type": "request", "url": "https://example.com"})

	p.Close()
	if unsubCalled != 1 {
		t.Fatalf("expected unsub called once, got %d", unsubCalled)
	}
	if p.ring != nil || p.head != 0 || p.count != 0 || p.bytes != 0 {
		t.Fatalf("expected cleared ring state on Close, got ring!=nil=%v head=%d count=%d bytes=%d", p.ring != nil, p.head, p.count, p.bytes)
	}

	// Subsequent Push and Close are no-ops; Drain returns empty safely.
	p.Push(map[string]any{"type": "request"})
	p.Close()
	if unsubCalled != 1 {
		t.Fatalf("expected unsub still called once, got %d", unsubCalled)
	}
	res := p.Drain(nil, 10)
	if len(res.Events) != 0 || res.Remaining != 0 {
		t.Fatalf("expected empty drain after Close, got %+v", res)
	}
}

func TestPageEventsFieldTruncation(t *testing.T) {
	p := New()
	longStr := strings.Repeat("z", MaxFieldLen+500)
	p.Push(map[string]any{"type": "console", "text": longStr})
	res := p.Drain(nil, 10)
	if len(res.Events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(res.Events))
	}
	got, _ := res.Events[0]["text"].(string)
	if len(got) != MaxFieldLen {
		t.Fatalf("expected truncated length %d, got %d", MaxFieldLen, len(got))
	}
}

func TestEstimateEventBytesAndValues(t *testing.T) {
	if got := estimateEventBytes(nil); got != 2 {
		t.Fatalf("empty map: expected 2, got %d", got)
	}
	if got := estimateValueBytes(nil, 0); got != 4 {
		t.Fatalf("nil: expected 4, got %d", got)
	}
	if got := estimateValueBytes("hello", 0); got != 7 {
		t.Fatalf("string: expected 7, got %d", got)
	}
	if got := estimateValueBytes(true, 0); got != 4 {
		t.Fatalf("true: expected 4, got %d", got)
	}
	if got := estimateValueBytes(false, 0); got != 5 {
		t.Fatalf("false: expected 5, got %d", got)
	}
	if got := estimateValueBytes(0, 0); got != 1 {
		t.Fatalf("0: expected 1, got %d", got)
	}
	if got := estimateValueBytes(-42, 0); got != 3 {
		t.Fatalf("-42: expected 3, got %d", got)
	}
	if got := estimateValueBytes(int64(math.MinInt64), 0); got != 20 {
		t.Fatalf("MinInt64: expected 20, got %d", got)
	}
	if got := estimateValueBytes(uint64(12345), 0); got != 5 {
		t.Fatalf("uint64(12345): expected 5, got %d", got)
	}
	if got := estimateValueBytes(int8(-1), 0); got != 2 {
		t.Fatalf("int8(-1): expected 2, got %d", got)
	}
	if got := estimateValueBytes(int16(123), 0); got != 3 {
		t.Fatalf("int16(123): expected 3, got %d", got)
	}
	if got := estimateValueBytes(int32(1234), 0); got != 4 {
		t.Fatalf("int32(1234): expected 4, got %d", got)
	}
	if got := estimateValueBytes(uint(0), 0); got != 1 {
		t.Fatalf("uint(0): expected 1, got %d", got)
	}
	if got := estimateValueBytes(uint8(9), 0); got != 1 {
		t.Fatalf("uint8(9): expected 1, got %d", got)
	}
	if got := estimateValueBytes(uint16(99), 0); got != 2 {
		t.Fatalf("uint16(99): expected 2, got %d", got)
	}
	if got := estimateValueBytes(uint32(999), 0); got != 3 {
		t.Fatalf("uint32(999): expected 3, got %d", got)
	}
	if got := estimateValueBytes(float32(1.5), 0); got != 16 {
		t.Fatalf("float32: expected 16, got %d", got)
	}
	if got := estimateValueBytes(float64(1.5), 0); got != 16 {
		t.Fatalf("float64: expected 16, got %d", got)
	}
	if got := estimateValueBytes([]string{"a", "bb"}, 0); got != 10 {
		t.Fatalf("[]string: expected 10 ([\"a\",\"bb\"]), got %d", got)
	}
	if got := estimateValueBytes([]any{1, "x", true}, 0); got != 12 {
		t.Fatalf("[]any: expected 12 ([1,\"x\",true]), got %d", got)
	}
	// Unknown type fallback = 24 bytes.
	type customStruct struct{ A int }
	if got := estimateValueBytes(customStruct{A: 1}, 0); got != fallbackEstimateBytes {
		t.Fatalf("unknown type: expected %d, got %d", fallbackEstimateBytes, got)
	}
	// Depth cap at 8 returns fallbackEstimateBytes.
	if got := estimateValueBytes(map[string]any{"a": "b"}, maxEstimateDepth); got != fallbackEstimateBytes {
		t.Fatalf("depth cap: expected %d, got %d", fallbackEstimateBytes, got)
	}

	// Verify nested map depth cap terminates and stays bounded.
	deep := map[string]any{"leaf": "v"}
	for i := 0; i < 12; i++ {
		deep = map[string]any{"n": deep}
	}
	if got := estimateEventBytes(deep); got <= 0 {
		t.Fatalf("deep nested map returned non-positive size %d", got)
	}

	// Compare accuracy against json.Marshal on a typical network event.
	sample := map[string]any{
		"timestamp":     int64(1700000000000),
		"type":          "response",
		"request_id":    "12345.67",
		"url":           "https://example.com/api/v1/items?page=1",
		"status":        200,
		"mime_type":     "application/json",
		"resource_type": "XHR",
	}
	raw, err := json.Marshal(sample)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	est := estimateEventBytes(sample)
	if est != len(raw) {
		t.Fatalf("expected exact match for unescaped network event: est=%d json=%d", est, len(raw))
	}

	// Verify zero heap allocations in estimateEventBytes.
	allocs := testing.AllocsPerRun(100, func() {
		_ = estimateEventBytes(sample)
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs/run in estimateEventBytes, got %v", allocs)
	}
}

func TestPageEventsNoReallocationsAndNoRetainedPointers(t *testing.T) {
	p := New()
	if len(p.ring) != MaxQueueEvents || cap(p.ring) != MaxQueueEvents {
		t.Fatalf("expected initial ring len/cap=%d, got len=%d cap=%d", MaxQueueEvents, len(p.ring), cap(p.ring))
	}
	initialPtr := &p.ring[0]

	for i := 0; i < 10000; i++ {
		p.Push(map[string]any{
			"type":          "request",
			"request_id":    "1000.1",
			"url":           "https://example.com/assets/app.js",
			"method":        "GET",
			"resource_type": "Script",
		})
		if &p.ring[0] != initialPtr {
			t.Fatalf("ring backing array reallocated at push %d", i)
		}
	}
	if cap(p.ring) != MaxQueueEvents {
		t.Fatalf("expected cap=%d, got %d", MaxQueueEvents, cap(p.ring))
	}
	assertInactiveSlotsZeroed(t, p)

	// Drain half and verify all vacated slots are zeroed and backing array is unchanged.
	res := p.Drain(nil, MaxQueueEvents/2)
	if len(res.Events) != MaxQueueEvents/2 || res.Remaining != MaxQueueEvents/2 {
		t.Fatalf("unexpected half-drain result: len=%d remaining=%d", len(res.Events), res.Remaining)
	}
	if &p.ring[0] != initialPtr {
		t.Fatalf("ring backing array reallocated on Drain")
	}
	assertInactiveSlotsZeroed(t, p)

	// Push more events that trigger byte-limit eviction leaving inactive slots, and verify they are zeroed.
	big := strings.Repeat("b", MaxFieldLen)
	for i := 0; i < 80; i++ {
		p.Push(map[string]any{"type": "console", "text": big})
	}
	if &p.ring[0] != initialPtr {
		t.Fatalf("ring backing array reallocated during byte eviction")
	}
	if p.count >= MaxQueueEvents {
		t.Fatalf("expected byte eviction to keep count < %d, got %d", MaxQueueEvents, p.count)
	}
	assertInactiveSlotsZeroed(t, p)
}

func BenchmarkPageEventsPushNetwork(b *testing.B) {
	p := New()
	ev := map[string]any{
		"type":          "request",
		"request_id":    "12345.67",
		"url":           "https://example.com/api/v1/items?page=1&limit=50",
		"method":        "GET",
		"resource_type": "XHR",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p.Push(ev)
	}
}

func BenchmarkPageEventsPushConsole1KB(b *testing.B) {
	p := New()
	ev := map[string]any{
		"type":  "console",
		"level": "log",
		"text":  strings.Repeat("x", 1024),
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p.Push(ev)
	}
}
