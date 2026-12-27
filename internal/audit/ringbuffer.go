package audit

import "sync"

// Gap is a contiguous range of producer sequence numbers that were dropped
// because the ring buffer was full.
type Gap struct {
	TenantID string `json:"tenant_id"`
	AgentID  string `json:"agent_id"`
	FromSeq  uint64 `json:"from_seq"`
	ToSeq    uint64 `json:"to_seq"`
	Dropped  uint64 `json:"dropped"`
}

// ProducerEvent is an Event plus the sequence number the emitter assigns.
type ProducerEvent struct {
	Event
	ProducerSeq uint64 `json:"producer_seq"`
}

// ringBuffer is a fixed-capacity queue. Push never blocks: when the buffer
// is full the oldest unsent event is dropped and a gap is recorded.
type ringBuffer struct {
	mu      sync.Mutex
	items   []ProducerEvent
	head    int
	count   int
	dropped uint64
	gaps    []Gap
}

func newRingBuffer(capacity int) *ringBuffer {
	if capacity < 1 {
		capacity = 1
	}
	return &ringBuffer{items: make([]ProducerEvent, capacity)}
}

func (r *ringBuffer) cap() int { return len(r.items) }

func (r *ringBuffer) len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.count
}

func (r *ringBuffer) droppedCount() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dropped
}

func (r *ringBuffer) snapshotGaps() []Gap {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Gap, len(r.gaps))
	copy(out, r.gaps)
	return out
}

// dropIncoming records ev as dropped without storing it. Used while a
// peeked batch is in flight so the oldest queued events stay put.
func (r *ringBuffer) dropIncoming(ev ProducerEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recordGapLocked(ev)
	r.dropped++
}

// push stores ev. When the buffer is full the oldest event is dropped.
func (r *ringBuffer) push(ev ProducerEvent) (dropped bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.count == len(r.items) {
		old := r.items[r.head]
		r.recordGapLocked(old)
		r.head = (r.head + 1) % len(r.items)
		r.count--
		r.dropped++
		dropped = true
	}
	idx := (r.head + r.count) % len(r.items)
	r.items[idx] = ev
	r.count++
	return dropped
}

func (r *ringBuffer) recordGapLocked(ev ProducerEvent) {
	n := len(r.gaps)
	if n > 0 {
		g := &r.gaps[n-1]
		if g.TenantID == ev.TenantID && g.AgentID == ev.AgentID && g.ToSeq+1 == ev.ProducerSeq {
			g.ToSeq = ev.ProducerSeq
			g.Dropped++
			return
		}
	}
	r.gaps = append(r.gaps, Gap{
		TenantID: ev.TenantID,
		AgentID:  ev.AgentID,
		FromSeq:  ev.ProducerSeq,
		ToSeq:    ev.ProducerSeq,
		Dropped:  1,
	})
}

func (r *ringBuffer) peek(n int) []ProducerEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n > r.count {
		n = r.count
	}
	out := make([]ProducerEvent, n)
	for i := 0; i < n; i++ {
		out[i] = r.items[(r.head+i)%len(r.items)]
	}
	return out
}

func (r *ringBuffer) dropFront(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n > r.count {
		n = r.count
	}
	for i := 0; i < n; i++ {
		r.items[r.head] = ProducerEvent{}
		r.head = (r.head + 1) % len(r.items)
		r.count--
	}
}

func (r *ringBuffer) takeGaps() []Gap {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.gaps
	r.gaps = nil
	return out
}
