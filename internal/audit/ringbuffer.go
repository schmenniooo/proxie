package audit

import (
	"cmp"
	"slices"
	"sync"
)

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
	// gaps are unreported. sending are in flight to the backend; they are
	// kept apart so that drops during the send are not lost with them.
	gaps    gapSet
	sending gapSet
}

// chain is one producer sequence.
type chain struct{ tenant, agent string }

// gapSet holds the gaps of each chain in sequence order. Touching ranges
// are merged, so two gaps of a chain always have an event between them that
// is still queued or in flight. That bounds the set by the buffer capacity
// plus the number of chains, however long an outage lasts.
type gapSet map[chain][]Gap

// add inserts g at its place in the chain and merges it with a gap that ends
// right before it or starts right after it.
func (s gapSet) add(g Gap) {
	key := chain{g.TenantID, g.AgentID}
	list := s[key]
	i, _ := slices.BinarySearchFunc(list, g.FromSeq, func(have Gap, from uint64) int {
		return cmp.Compare(have.FromSeq, from)
	})
	if i < len(list) && g.ToSeq+1 == list[i].FromSeq {
		g.ToSeq = list[i].ToSeq
		g.Dropped += list[i].Dropped
		list = slices.Delete(list, i, i+1)
	}
	if i > 0 && list[i-1].ToSeq+1 == g.FromSeq {
		list[i-1].ToSeq = g.ToSeq
		list[i-1].Dropped += g.Dropped
	} else {
		list = slices.Insert(list, i, g)
	}
	s[key] = list
}

// addAll adds every gap of other.
func (s gapSet) addAll(other gapSet) {
	for _, list := range other {
		for _, g := range list {
			s.add(g)
		}
	}
}

// list returns the gaps ordered by tenant, agent and sequence.
func (s gapSet) list() []Gap {
	var out []Gap
	for _, gaps := range s {
		out = append(out, gaps...)
	}
	slices.SortFunc(out, func(a, b Gap) int {
		return cmp.Or(
			cmp.Compare(a.TenantID, b.TenantID),
			cmp.Compare(a.AgentID, b.AgentID),
			cmp.Compare(a.FromSeq, b.FromSeq),
		)
	})
	return out
}

// newRingBuffer allocates the whole buffer up front. capacity is at least 1.
func newRingBuffer(capacity int) *ringBuffer {
	if capacity < 1 {
		capacity = 1
	}
	return &ringBuffer{items: make([]ProducerEvent, capacity), gaps: gapSet{}, sending: gapSet{}}
}

// cap is the fixed number of events the buffer can hold.
func (r *ringBuffer) cap() int { return len(r.items) }

// len is the number of queued events, including those in flight.
func (r *ringBuffer) len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.count
}

// droppedCount is the number of events dropped since the start.
func (r *ringBuffer) droppedCount() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dropped
}

// snapshotGaps returns every gap the backend has not accepted yet.
func (r *ringBuffer) snapshotGaps() []Gap {
	r.mu.Lock()
	defer r.mu.Unlock()
	all := gapSet{}
	all.addAll(r.gaps)
	all.addAll(r.sending)
	return all.list()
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

// recordGapLocked records ev as lost. The caller holds r.mu.
func (r *ringBuffer) recordGapLocked(ev ProducerEvent) {
	r.gaps.add(Gap{
		TenantID: ev.TenantID,
		AgentID:  ev.AgentID,
		FromSeq:  ev.ProducerSeq,
		ToSeq:    ev.ProducerSeq,
		Dropped:  1,
	})
}

// peek copies up to n of the oldest events and leaves them queued.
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

// dropFront removes the n oldest events after the backend accepted them.
func (r *ringBuffer) dropFront(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removeFrontLocked(n, nil)
}

// rejectFront removes the n oldest events and records them as gaps.
func (r *ringBuffer) rejectFront(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removeFrontLocked(n, func(ev ProducerEvent) {
		r.recordGapLocked(ev)
		r.dropped++
	})
}

// removeFrontLocked removes up to n of the oldest events and calls each, when
// set, for every one of them. The caller holds r.mu.
func (r *ringBuffer) removeFrontLocked(n int, each func(ProducerEvent)) {
	for range min(n, r.count) {
		if each != nil {
			each(r.items[r.head])
		}
		r.items[r.head] = ProducerEvent{}
		r.head = (r.head + 1) % len(r.items)
		r.count--
	}
}

// takeGaps returns the unreported gaps to send. settleGaps must follow once
// the outcome is known.
func (r *ringBuffer) takeGaps() []Gap {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sending, r.gaps = r.gaps, gapSet{}
	return r.sending.list()
}

// settleGaps ends what takeGaps started: unsent gaps become pending again,
// the others are forgotten because the backend has them.
func (r *ringBuffer) settleGaps(unsent []Gap) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, g := range unsent {
		r.gaps.add(g)
	}
	r.sending = gapSet{}
}

// pending reports whether events or gaps still have to be sent.
func (r *ringBuffer) pending() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.count > 0 || len(r.gaps) > 0
}
