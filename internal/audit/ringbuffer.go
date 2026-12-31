package audit

import (
	"cmp"
	"slices"
	"sync"
)

const (
	// maxGapsPerRequest limits the size of one gap report.
	maxGapsPerRequest = 64
	// maxGapsPerChain limits the pending gaps of one tenant and agent.
	maxGapsPerChain = 64
)

// Gap is a range of producer sequence numbers with events that were dropped,
// because the ring buffer was full or the backend rejected them. Dropped is
// smaller than the range when gaps were merged across delivered events.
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
// are merged, and so are the two oldest gaps of a chain that has more than
// maxGapsPerChain. That bounds the set however long an outage lasts.
type gapSet map[chain][]Gap

// add inserts g at its place in the chain and merges it with every gap it
// touches or overlaps.
func (s gapSet) add(g Gap) {
	key := chain{g.TenantID, g.AgentID}
	list := s[key]
	i, _ := slices.BinarySearchFunc(list, g.FromSeq, func(have Gap, from uint64) int {
		return cmp.Compare(have.FromSeq, from)
	})
	if i > 0 && list[i-1].ToSeq+1 >= g.FromSeq {
		i--
		g = list[i].merge(g)
		list = slices.Delete(list, i, i+1)
	}
	for i < len(list) && g.ToSeq+1 >= list[i].FromSeq {
		g = g.merge(list[i])
		list = slices.Delete(list, i, i+1)
	}
	list = slices.Insert(list, i, g)
	if len(list) > maxGapsPerChain {
		list[1] = list[0].merge(list[1])
		list = slices.Delete(list, 0, 1)
	}
	s[key] = list
}

// merge returns one gap that spans g and the later gap next.
func (g Gap) merge(next Gap) Gap {
	g.ToSeq = max(g.ToSeq, next.ToSeq)
	g.Dropped += next.Dropped
	return g
}

// mergeByAgent merges the gaps of each tenant and agent into one. gaps are
// ordered as by list.
func mergeByAgent(gaps []Gap) []Gap {
	var out []Gap
	for _, g := range gaps {
		if n := len(out); n > 0 && out[n-1].TenantID == g.TenantID && out[n-1].AgentID == g.AgentID {
			out[n-1] = out[n-1].merge(g)
			continue
		}
		out = append(out, g)
	}
	return out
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

// push stores ev. When the buffer is full the oldest event is dropped and
// returned with true.
func (r *ringBuffer) push(ev ProducerEvent) (evicted ProducerEvent, dropped bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.count == len(r.items) {
		evicted = r.items[r.head]
		r.recordGapLocked(evicted)
		r.head = (r.head + 1) % len(r.items)
		r.count--
		r.dropped++
		dropped = true
	}
	idx := (r.head + r.count) % len(r.items)
	r.items[idx] = ev
	r.count++
	return evicted, dropped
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
