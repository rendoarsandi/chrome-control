package events

import (
	"context"
	"sync"
	"time"

	"github.com/rendoarsandi/chrome-control/internal/errs"
)

const (
	MaxQueueEvents = 256
	MaxQueueBytes  = 262144
	MaxFieldLen    = 4000

	maxEstimateDepth      = 8
	fallbackEstimateBytes = 24
)

type queuedItem struct {
	value map[string]any
	bytes int
}

// PageEvents captures bounded selected-page CDP network, console, exception, and navigation events.
type PageEvents struct {
	mu           sync.Mutex
	ring         []queuedItem
	head         int
	count        int
	bytes        int
	dropped      int
	inflight     map[string]struct{}
	lastActivity time.Time
	closed       bool
	unsub        []func()
}

// New creates a new PageEvents buffer.
func New() *PageEvents {
	return &PageEvents{
		ring:         make([]queuedItem, MaxQueueEvents),
		inflight:     make(map[string]struct{}),
		lastActivity: time.Now(),
	}
}

// AddUnsub registers a cleanup callback executed on Close.
func (p *PageEvents) AddUnsub(fn func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		fn()
		return
	}
	p.unsub = append(p.unsub, fn)
}

// Push appends a bounded event to the ring buffer.
func (p *PageEvents) Push(ev map[string]any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	if len(p.ring) == 0 {
		p.ring = make([]queuedItem, MaxQueueEvents)
	}
	bounded := make(map[string]any, len(ev)+1)
	bounded["timestamp"] = time.Now().UnixMilli()
	for k, v := range ev {
		if s, ok := v.(string); ok && len(s) > MaxFieldLen {
			bounded[k] = s[:MaxFieldLen]
		} else {
			bounded[k] = v
		}
	}
	sz := estimateEventBytes(bounded)
	if sz > MaxQueueBytes {
		for i := 0; i < p.count; i++ {
			p.ring[(p.head+i)%len(p.ring)] = queuedItem{}
		}
		p.dropped += p.count + 1
		p.head = 0
		p.count = 0
		p.bytes = 0
		return
	}
	for p.count == len(p.ring) || (p.count > 0 && p.bytes+sz > MaxQueueBytes) {
		p.bytes -= p.ring[p.head].bytes
		p.ring[p.head] = queuedItem{}
		p.head = (p.head + 1) % len(p.ring)
		p.count--
		p.dropped++
	}
	tail := (p.head + p.count) % len(p.ring)
	p.ring[tail] = queuedItem{value: bounded, bytes: sz}
	p.count++
	p.bytes += sz
}

func estimateEventBytes(ev map[string]any) int {
	if len(ev) == 0 {
		return 2
	}
	total := 2 // {}
	first := true
	for k, v := range ev {
		if !first {
			total++ // ,
		}
		first = false
		total += len(k) + 3 + estimateValueBytes(v, 1) // "key":val
	}
	return total
}

func estimateValueBytes(v any, depth int) int {
	if depth >= maxEstimateDepth {
		return fallbackEstimateBytes
	}
	switch x := v.(type) {
	case nil:
		return 4
	case string:
		return len(x) + 2
	case bool:
		if x {
			return 4
		}
		return 5
	case int:
		return estimateIntBytes(int64(x))
	case int8:
		return estimateIntBytes(int64(x))
	case int16:
		return estimateIntBytes(int64(x))
	case int32:
		return estimateIntBytes(int64(x))
	case int64:
		return estimateIntBytes(x)
	case uint:
		return estimateUintBytes(uint64(x))
	case uint8:
		return estimateUintBytes(uint64(x))
	case uint16:
		return estimateUintBytes(uint64(x))
	case uint32:
		return estimateUintBytes(uint64(x))
	case uint64:
		return estimateUintBytes(x)
	case float32, float64:
		return 16
	case map[string]any:
		if len(x) == 0 {
			return 2
		}
		total := 2
		first := true
		for k, val := range x {
			if !first {
				total++
			}
			first = false
			total += len(k) + 3 + estimateValueBytes(val, depth+1)
		}
		return total
	case []any:
		if len(x) == 0 {
			return 2
		}
		total := 2 + len(x) - 1
		for _, elem := range x {
			total += estimateValueBytes(elem, depth+1)
		}
		return total
	case []string:
		if len(x) == 0 {
			return 2
		}
		total := 2 + len(x) - 1
		for _, elem := range x {
			total += len(elem) + 2
		}
		return total
	default:
		return fallbackEstimateBytes
	}
}

func estimateIntBytes(n int64) int {
	if n == 0 {
		return 1
	}
	if n < 0 {
		return 1 + estimateUintBytes(uint64(-n))
	}
	return estimateUintBytes(uint64(n))
}

func estimateUintBytes(n uint64) int {
	if n == 0 {
		return 1
	}
	digits := 0
	for n > 0 {
		n /= 10
		digits++
	}
	return digits
}

// NoteRequestStart tracks an in-flight request for network idle detection.
func (p *PageEvents) NoteRequestStart(requestID, resourceType string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.lastActivity = time.Now()
	if resourceType != "WebSocket" && resourceType != "EventSource" {
		p.inflight[requestID] = struct{}{}
	}
}

// NoteRequestEnd removes a finished or failed request from the in-flight set.
func (p *PageEvents) NoteRequestEnd(requestID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.lastActivity = time.Now()
	delete(p.inflight, requestID)
}

// DrainResult is returned by Drain.
type DrainResult struct {
	Events    []map[string]any `json:"events"`
	Dropped   int              `json:"dropped"`
	Remaining int              `json:"remaining"`
}

// Drain consumes up to maxEvents matching the optional types filter.
func (p *PageEvents) Drain(types []string, maxEvents int) DrainResult {
	p.mu.Lock()
	defer p.mu.Unlock()
	if maxEvents <= 0 {
		maxEvents = 100
	}
	var typeSet map[string]bool
	if len(types) > 0 {
		typeSet = make(map[string]bool, len(types))
		for _, t := range types {
			typeSet[t] = true
		}
	}
	out := make([]map[string]any, 0)
	if p.count > 0 && len(p.ring) > 0 {
		capRing := len(p.ring)
		write := 0
		for i := 0; i < p.count; i++ {
			readIdx := (p.head + i) % capRing
			item := p.ring[readIdx]
			t, _ := item.value["type"].(string)
			if len(out) >= maxEvents || (typeSet != nil && !typeSet[t]) {
				writeIdx := (p.head + write) % capRing
				if writeIdx != readIdx {
					p.ring[writeIdx] = item
				}
				write++
				continue
			}
			out = append(out, item.value)
			p.bytes -= item.bytes
		}
		for i := write; i < p.count; i++ {
			p.ring[(p.head+i)%capRing] = queuedItem{}
		}
		p.count = write
		if p.count == 0 {
			p.head = 0
		}
	}
	dropped := p.dropped
	p.dropped = 0
	return DrainResult{
		Events:    out,
		Dropped:   dropped,
		Remaining: p.count,
	}
}

// IdleResult is returned by Idle.
type IdleResult struct {
	Matched         bool   `json:"matched"`
	IdleMS          int    `json:"idle_ms,omitempty"`
	TimeoutMS       int    `json:"timeout_ms,omitempty"`
	PendingRequests int    `json:"pending_requests,omitempty"`
	Recovery        string `json:"recovery,omitempty"`
}

// Idle waits until no non-streaming requests are in flight for at least idleMS.
func (p *PageEvents) Idle(ctx context.Context, idleMS, timeoutMS int) (IdleResult, error) {
	if idleMS <= 0 {
		idleMS = 500
	}
	if timeoutMS <= 0 {
		timeoutMS = 5000
	}
	started := time.Now()
	idleDur := time.Duration(idleMS) * time.Millisecond
	timeoutDur := time.Duration(timeoutMS) * time.Millisecond
	deadline := started.Add(timeoutDur)

	for {
		p.mu.Lock()
		closed := p.closed
		inflightCount := len(p.inflight)
		lastAct := p.lastActivity
		p.mu.Unlock()

		if closed {
			return IdleResult{}, errs.New(
				"EVENT_STREAM_CLOSED",
				"The watched page disconnected.",
				"Select the intended tab and call watch_events() again.",
				nil,
			)
		}
		ref := lastAct
		if started.After(ref) {
			ref = started
		}
		if inflightCount == 0 && time.Since(ref) >= idleDur {
			return IdleResult{Matched: true, IdleMS: idleMS}, nil
		}
		now := time.Now()
		if !now.Before(deadline) {
			return IdleResult{
				Matched:         false,
				TimeoutMS:       timeoutMS,
				PendingRequests: inflightCount,
				Recovery:        "Inspect the page and drain_events(); input is not repeated.",
			}, nil
		}
		sleep := 50 * time.Millisecond
		if rem := deadline.Sub(now); rem < sleep {
			sleep = rem
		}
		select {
		case <-ctx.Done():
			return IdleResult{}, ctx.Err()
		case <-time.After(sleep):
		}
	}
}

// Close stops recording events and runs unsubscribe callbacks.
func (p *PageEvents) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	unsubs := p.unsub
	p.unsub = nil
	p.ring = nil
	p.head = 0
	p.count = 0
	p.bytes = 0
	p.mu.Unlock()

	for _, fn := range unsubs {
		fn()
	}
}
