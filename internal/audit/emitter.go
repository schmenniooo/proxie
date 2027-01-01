package audit

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultBufferSize        = 1024
	defaultBatchSize         = 32
	defaultHeartbeatInterval = 15 * time.Second
	defaultFlushInterval     = time.Second
	defaultBackoffMin        = 100 * time.Millisecond
	defaultBackoffMax        = 5 * time.Second
	// closeGrace is how long Close lets a running request finish before the
	// final flush takes over.
	closeGrace = 500 * time.Millisecond
	// pingTimeout bounds the heartbeat that Ping asks for.
	pingTimeout = 500 * time.Millisecond
)

// Batch is a signed group of producer events or of gaps. Sequence numbers
// start at 1 in every Epoch, the random id of one emitter run, so a restart or
// a second instance with the same key never reuses a number.
type Batch struct {
	KeyID        string          `json:"key_id"`
	Epoch        string          `json:"epoch"`
	TSHost       string          `json:"ts_host"`
	Events       []ProducerEvent `json:"events"`
	Gaps         []Gap           `json:"gaps"`
	Ranges       []SeqRange      `json:"ranges"`
	ProducerHash string          `json:"producer_hash"`
	HostSig      string          `json:"host_sig"`
}

// SeqRange is the first and last sequence number of one tenant and agent in a
// batch.
type SeqRange struct {
	TenantID string `json:"tenant_id"`
	AgentID  string `json:"agent_id"`
	FirstSeq uint64 `json:"first_seq"`
	LastSeq  uint64 `json:"last_seq"`
}

// TenantStatus is the per-tenant slice of a detailed status snapshot.
type TenantStatus struct {
	QueueLen int
	Sent     uint64
	Dropped  uint64
	LastSeq  uint64
}

// Detail is the richer status used by operators. Status() returns the
// subset required by the Emitter interface.
type Detail struct {
	StatusSnapshot
	Gaps    []Gap
	Tenants map[string]TenantStatus
}

// Options configures the batch emitter.
type Options struct {
	BackendURL        *url.URL
	BackendAPIToken   string
	RegisterToken     string
	Signer            *Signer
	BufferSize        int
	BatchSize         int
	HeartbeatInterval time.Duration
	FlushInterval     time.Duration
	BinaryHash        string
	Logger            *slog.Logger
	Client            *Client
	Now               func() time.Time
}

// BatchEmitter signs and ships audit events without blocking the request path.
type BatchEmitter struct {
	opts   Options
	client *Client
	signer *Signer
	buf    *ringBuffer
	log    *slog.Logger
	now    func() time.Time
	binary string
	epoch  string

	mu       sync.Mutex
	seq      map[chain]uint64
	tenants  map[string]*tenantCounters
	closed   bool
	flushing bool

	sent     atomic.Uint64
	errors   atomic.Uint64
	lastHB   atomic.Int64
	degraded atomic.Bool

	wake  chan struct{}
	pings chan chan bool // Ping waits for the loop here, with a buffered answer
	stop  chan struct{}
	done  chan struct{}

	// registered is set once the backend is known to have the host key.
	// Only the loop goroutine uses it.
	registered bool

	closeMu  sync.Mutex
	closeCtx context.Context
}

type tenantCounters struct {
	queued  int
	sent    uint64
	dropped uint64
	lastSeq uint64
}

// errUnsent is returned by Close when events or gaps could not be delivered.
var errUnsent = errors.New("audit: events or gaps left unsent")

// errPing is returned by Ping when the backend did not accept a heartbeat.
var errPing = errors.New("audit: backend check failed")

// Compile-time check that *BatchEmitter implements Emitter.
var _ Emitter = (*BatchEmitter)(nil)

// NewEmitter fills unset options with defaults and starts the background
// loop that registers the host key, sends batches and sends heartbeats. It
// does not wait for the backend, so an outage does not delay startup. Call
// Close to flush pending events and stop the loop.
func NewEmitter(opts Options) (*BatchEmitter, error) {
	if opts.Signer == nil {
		return nil, fmt.Errorf("audit: signer is required")
	}
	if opts.BufferSize <= 0 {
		opts.BufferSize = defaultBufferSize
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = defaultBatchSize
	}
	// A full buffer must always be enough to start a send.
	opts.BatchSize = min(opts.BatchSize, opts.BufferSize)
	if opts.HeartbeatInterval <= 0 {
		opts.HeartbeatInterval = defaultHeartbeatInterval
	}
	if opts.FlushInterval <= 0 {
		opts.FlushInterval = defaultFlushInterval
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	client := opts.Client
	if client == nil {
		client = NewClient(opts.BackendURL, opts.BackendAPIToken, 5*time.Second)
	}
	binary := opts.BinaryHash
	if binary == "" {
		h, err := BinaryHash()
		if err != nil {
			return nil, err
		}
		binary = h
	}
	e := &BatchEmitter{
		opts:    opts,
		client:  client,
		signer:  opts.Signer,
		buf:     newRingBuffer(opts.BufferSize),
		log:     opts.Logger,
		now:     opts.Now,
		binary:  binary,
		epoch:   newEventID(),
		seq:     map[chain]uint64{},
		tenants: map[string]*tenantCounters{},
		wake:    make(chan struct{}, 1),
		pings:   make(chan chan bool),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
	}
	go e.loop()
	return e, nil
}

// Emit numbers ev and queues it for the background loop. It does no network
// I/O, so the request path never waits for the backend. A full buffer drops
// the oldest event and records a gap. While a batch is in flight the oldest
// events belong to that batch, so the new event is dropped instead. After
// Close, events are dropped and counted.
func (e *BatchEmitter) Emit(ev Event) {
	if e == nil {
		return
	}
	e.mu.Lock()
	queued := e.prepareLocked(ev)
	tc := e.tenantLocked(queued.TenantID)
	if e.closed || e.flushing && e.buf.len() == e.buf.cap() {
		e.buf.dropIncoming(queued)
		tc.dropped++
		tc.lastSeq = queued.ProducerSeq
		e.mu.Unlock()
		return
	}
	if evicted, ok := e.buf.push(queued); ok {
		owner := e.tenantLocked(evicted.TenantID)
		owner.dropped++
		if owner.queued > 0 {
			owner.queued--
		}
	}
	tc.queued++
	tc.lastSeq = queued.ProducerSeq
	e.mu.Unlock()
	e.signalWake()
}

// signalWake makes the loop check for a full batch. It never blocks.
func (e *BatchEmitter) signalWake() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// prepareLocked fills missing event fields (source, id, time) and assigns the
// next sequence number of the event's tenant and agent. The caller holds e.mu.
func (e *BatchEmitter) prepareLocked(ev Event) ProducerEvent {
	if ev.Source == "" {
		ev.Source = SourceProxy
	}
	if ev.EventID == "" {
		ev.EventID = newEventID()
	} else {
		ev.EventID = strings.ToLower(ev.EventID)
	}
	if ev.TSHost == "" {
		ev.TSHost = FormatTime(e.now())
	}
	key := chain{ev.TenantID, ev.AgentID}
	e.seq[key]++
	return ProducerEvent{Event: ev, ProducerSeq: e.seq[key]}
}

// tenantLocked returns the counters of a tenant and creates them on first use.
// The caller holds e.mu.
func (e *BatchEmitter) tenantLocked(id string) *tenantCounters {
	tc, ok := e.tenants[id]
	if !ok {
		tc = &tenantCounters{}
		e.tenants[id] = tc
	}
	return tc
}

// Status returns the Emitter snapshot of queue, drop and heartbeat state.
func (e *BatchEmitter) Status() StatusSnapshot {
	return e.Detail().StatusSnapshot
}

// Detail returns Status plus gaps and per-tenant counters.
func (e *BatchEmitter) Detail() Detail {
	if e == nil {
		return Detail{StatusSnapshot: StatusSnapshot{State: StatusDisabled}}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	state := StatusUp
	if e.degraded.Load() {
		state = StatusDegraded
	}
	var lastHB time.Time
	if n := e.lastHB.Load(); n > 0 {
		lastHB = time.Unix(0, n).UTC()
	}
	tenants := make(map[string]TenantStatus, len(e.tenants))
	for name, tc := range e.tenants {
		tenants[name] = TenantStatus{
			QueueLen: tc.queued,
			Sent:     tc.sent,
			Dropped:  tc.dropped,
			LastSeq:  tc.lastSeq,
		}
	}
	return Detail{
		StatusSnapshot: StatusSnapshot{
			State:         state,
			QueueLength:   e.buf.len(),
			Sent:          e.sent.Load(),
			Dropped:       e.buf.droppedCount(),
			Errors:        e.errors.Load(),
			LastHeartbeat: lastHB,
		},
		Gaps:    e.buf.snapshotGaps(),
		Tenants: tenants,
	}
}

// Ping asks the backend for an answer now: the loop sends it a heartbeat, so
// nil means that the backend is reachable and accepts the API token and the
// host key. Like any heartbeat it updates the status. It returns an error when
// the heartbeat fails or the emitter is closed.
//
// The loop sends one request at a time. ctx bounds only the wait for the loop,
// and the heartbeat then gets its own pingTimeout. A loop that stays busy says
// nothing about the backend, so Ping returns nil and Status has the last known
// state. Before the first accepted heartbeat there is none, which is an error.
func (e *BatchEmitter) Ping(ctx context.Context) error {
	if e == nil {
		return nil
	}
	ok := make(chan bool, 1)
	select {
	case e.pings <- ok:
	case <-e.done:
		return errPing
	case <-ctx.Done():
		if e.lastHB.Load() == 0 {
			return errPing
		}
		return nil
	}
	if !<-ok {
		return errPing
	}
	return nil
}

// Close stops accepting events and lets the loop send what is pending. It
// returns nil once everything was sent, the error of ctx when time ran out
// first, or errUnsent when the backend refused the rest. What is unsent then is
// lost. Later calls do nothing.
func (e *BatchEmitter) Close(ctx context.Context) error {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	e.mu.Unlock()
	e.closeMu.Lock()
	e.closeCtx = ctx
	e.closeMu.Unlock()
	close(e.stop)
	select {
	case <-e.done:
		if e.buf.pending() {
			return errUnsent
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// shutdownContext returns the context given to Close, which bounds the final
// flush in the loop goroutine.
func (e *BatchEmitter) shutdownContext() context.Context {
	e.closeMu.Lock()
	defer e.closeMu.Unlock()
	if e.closeCtx != nil {
		return e.closeCtx
	}
	return context.Background()
}

// loop is the only goroutine that talks to the backend. It registers the host
// key, then reacts to six signals until Close: a full batch is waiting
// (wake), the flush interval passed, registration is due for a retry, a
// heartbeat is due, Ping asks for one, or the emitter stops. On stop it flushes what is pending
// and sends a last heartbeat.
func (e *BatchEmitter) loop() {
	defer close(e.done)
	// ctx bounds the requests before the final flush, so a stalled one cannot
	// use up the shutdown time.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-e.stop:
			time.AfterFunc(closeGrace, cancel)
		case <-ctx.Done():
		}
	}()
	flush := time.NewTicker(e.opts.FlushInterval)
	defer flush.Stop()
	beat := time.NewTicker(e.opts.HeartbeatInterval)
	defer beat.Stop()

	e.register(ctx)
	e.sendHeartbeat(ctx)

	registerBackoff := defaultBackoffMin
	registerRetry := time.NewTimer(registerBackoff)
	registerPending := true
	defer registerRetry.Stop()

	// After a failed send the loop skips sends until resume instead of
	// sleeping, so heartbeats and registration stay on schedule.
	backoff := defaultBackoffMin
	gapBackoff := defaultBackoffMin
	var resume, gapResume time.Time
	send := func() {
		if time.Now().Before(resume) {
			return
		}
		if err := e.flushOnce(ctx); err != nil {
			resume = time.Now().Add(backoff)
			backoff = nextBackoff(backoff)
			return
		}
		backoff = defaultBackoffMin
		if e.buf.len() >= e.opts.BatchSize {
			e.signalWake() // go on with the backlog, after any other signal
		}
		// Gaps wait for their own backoff, so gaps the backend does not
		// take never hold up events.
		if time.Now().Before(gapResume) {
			return
		}
		if err := e.sendGaps(ctx); err != nil {
			gapResume = time.Now().Add(gapBackoff)
			gapBackoff = nextBackoff(gapBackoff)
			return
		}
		gapBackoff = defaultBackoffMin
	}
	for {
		select {
		case <-e.stop:
			final := e.shutdownContext()
			e.flushAll(final)
			e.sendHeartbeat(final)
			return
		case <-e.wake:
			if e.buf.len() >= e.opts.BatchSize {
				send()
			}
		case <-flush.C:
			send()
		case <-registerRetry.C:
			registerPending = false
			if e.registered {
				registerBackoff = defaultBackoffMin
				break
			}
			e.register(ctx)
			if e.registered {
				backoff, resume = defaultBackoffMin, time.Time{}
				registerBackoff = defaultBackoffMin
				break
			}
			registerBackoff = nextBackoff(registerBackoff)
		case <-beat.C:
			e.sendHeartbeat(ctx)
		case ok := <-e.pings:
			pingCtx, cancelPing := context.WithTimeout(ctx, pingTimeout)
			ok <- e.sendHeartbeat(pingCtx)
			cancelPing()
		}
		// The first registration failed, or the backend lost the key since.
		if !e.registered && !registerPending {
			registerRetry.Reset(registerBackoff)
			registerPending = true
		}
	}
}

// nextBackoff doubles d up to defaultBackoffMax.
func nextBackoff(d time.Duration) time.Duration { return min(d*2, defaultBackoffMax) }

// register publishes the host key. The loop repeats it until the backend
// accepts the key, or accepts a batch or heartbeat signed with it. A backend
// that already has the key is fine too.
func (e *BatchEmitter) register(ctx context.Context) {
	err := e.client.Register(ctx, e.signer, e.opts.RegisterToken)
	if err != nil && !errors.Is(err, errDuplicate) {
		e.failed(err)
		e.log.Warn("audit key registration failed")
		return
	}
	e.registered = true
}

// failed counts a failed request. A backend that does not authorize it may have
// lost the host key, so the key is registered again.
func (e *BatchEmitter) failed(err error) {
	e.errors.Add(1)
	e.degraded.Store(true)
	if errors.Is(err, ErrUnauthorized) {
		e.registered = false
	}
}

// keyKnown reports whether the backend still has the host key, by sending a
// heartbeat signed with it. Some backends answer an unknown key like bad
// content. When the heartbeat fails too, the key is registered again.
func (e *BatchEmitter) keyKnown(ctx context.Context) bool {
	if e.sendHeartbeat(ctx) {
		return true
	}
	e.registered = false
	e.register(ctx)
	return false
}

// flushAll is the final flush at shutdown. It registers the host key if that is
// still open, then sends all events, then the gaps, until nothing is pending or
// ctx is done. It waits between failed attempts so a backend that is down is
// not flooded.
func (e *BatchEmitter) flushAll(ctx context.Context) {
	backoff := defaultBackoffMin
	for e.buf.pending() && ctx.Err() == nil {
		if !e.registered {
			e.register(ctx)
		}
		err := e.flushOnce(ctx)
		if err == nil && e.buf.len() == 0 {
			err = e.sendGaps(ctx)
		}
		if err == nil {
			backoff = defaultBackoffMin
			continue
		}
		if e.registered && errors.Is(err, errRejected) && e.buf.len() == 0 {
			return // only gaps are left and the backend does not take them
		}
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff = nextBackoff(backoff)
	}
}

// flushOnce sends up to BatchSize of the oldest events, normally as one
// batch. An error means the caller should retry later.
//
// When the backend rejects the content of a batch, or already has some of it,
// flushOnce halves it until the event at fault is alone, and only that one is
// given up or skipped. A batch mixes
// tenants, so dropping it as a whole would let one caller's bad event erase
// the events of others.
func (e *BatchEmitter) flushOnce(ctx context.Context) error {
	size := e.opts.BatchSize
	isolating := false
	for left := size; left > 0; {
		n, err := e.sendFront(ctx, min(size, left))
		switch {
		case err == nil:
			if !isolating || n == 0 {
				return nil
			}
			left -= n
			size = left
		case refusesContent(err) && e.registered && n > 1:
			if !isolating {
				isolating = true
				left = n
			}
			size = n / 2
		default:
			return err
		}
	}
	return nil
}

// refusesContent reports whether err is about the content of a request, so a
// smaller part of it can still succeed.
func refusesContent(err error) bool {
	return errors.Is(err, errRejected) || errors.Is(err, errDuplicate)
}

// sendFront sends up to limit of the oldest events as one signed batch and
// returns how many that were. With nothing to send it returns 0 and nil.
//
// Events stay in the buffer until the outcome is known:
//   - Accepted: the events are removed and counted as sent.
//   - A single event the backend already has: the same as accepted.
//   - A single event rejected for its content, with a key it knows: the
//     event becomes a gap and the error is nil, because it is dealt with.
//   - Any other failure: the events are kept and the error is returned.
//
// e.flushing tells Emit not to evict the events in flight. e.mu is not held
// during the request, so Emit does not wait for the network.
func (e *BatchEmitter) sendFront(ctx context.Context, limit int) (int, error) {
	e.mu.Lock()
	e.flushing = true
	events := e.buf.peek(limit)
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		e.flushing = false
		e.mu.Unlock()
	}()
	if len(events) == 0 {
		return 0, nil
	}
	batch, err := e.signBatch(events, nil)
	if err != nil {
		e.errors.Add(1)
		return len(events), err
	}
	err = e.client.SendBatch(ctx, batch)
	single := e.registered && len(events) == 1
	if err != nil && (!single || !errors.Is(err, errDuplicate)) {
		e.failed(err)
		// Without the key the backend may reject any batch, so only a known
		// key makes a rejection final.
		if single && errors.Is(err, errRejected) && e.keyKnown(ctx) {
			e.discard(events)
			e.log.Warn("audit event rejected, recorded as gap", slog.Any("error", err))
			return 1, nil
		}
		e.log.Warn("audit batch send failed", slog.Int("events", len(events)))
		return len(events), err
	}
	e.mu.Lock()
	e.buf.dropFront(len(events))
	e.mu.Unlock()
	e.registered = true
	e.sent.Add(uint64(len(events)))
	if len(e.buf.snapshotGaps()) == 0 {
		e.degraded.Store(false)
	}
	e.mu.Lock()
	for _, ev := range events {
		tc := e.tenantLocked(ev.TenantID)
		if tc.queued > 0 {
			tc.queued--
		}
		tc.sent++
	}
	e.mu.Unlock()
	return len(events), nil
}

// sendGaps reports the pending gaps, up to maxGapsPerRequest of one tenant in a
// request. They are not attached to events: a rejection would not tell which of
// the two is at fault. A rejected request is halved until the gap at fault is
// alone. Rejected gaps are merged per agent and stay pending, and the others
// are still tried. Any other failure ends the attempt. The error wraps
// errRejected only when every unsent gap was rejected, so a retry cannot help.
//
// The emitter stays degraded until the backend took every gap, also when it
// rejects one for good: the loss is then not on record there.
func (e *BatchEmitter) sendGaps(ctx context.Context) error {
	gaps := e.buf.takeGaps()
	if len(gaps) == 0 {
		return nil
	}
	var unsent, rejected []Gap
	var failure error
	size := maxGapsPerRequest
	for len(gaps) > 0 {
		n := 1
		for n < min(size, len(gaps)) && gaps[n].TenantID == gaps[0].TenantID {
			n++
		}
		batch, err := e.signBatch(nil, gaps[:n])
		if err == nil {
			err = e.client.SendBatch(ctx, batch)
		}
		if err == nil || n == 1 && errors.Is(err, errDuplicate) {
			gaps = gaps[n:]
			size = min(size*2, maxGapsPerRequest)
			continue
		}
		e.failed(err)
		e.log.Warn("audit gap report failed", slog.Int("gaps", n))
		if e.registered && refusesContent(err) && n > 1 {
			size = n / 2
			continue
		}
		failure = err // a recoverable failure is last and wins
		if !e.registered || !errors.Is(err, errRejected) {
			unsent = gaps
			break
		}
		rejected = append(rejected, gaps[0])
		gaps = gaps[1:]
	}
	e.buf.settleGaps(append(mergeByAgent(rejected), unsent...))
	if failure == nil {
		e.degraded.Store(false)
	}
	return failure
}

// discard gives up on events the backend rejected for good. They count as
// dropped and are reported as gaps, so later events are not held up.
func (e *BatchEmitter) discard(events []ProducerEvent) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.buf.rejectFront(len(events))
	for _, ev := range events {
		tc := e.tenantLocked(ev.TenantID)
		if tc.queued > 0 {
			tc.queued--
		}
		tc.dropped++
	}
}

// signBatch builds the message for a batch of events or of gaps. The signature
// covers the hashes of the events, gaps and ranges, the epoch, the time and the
// key id. Empty lists are sent and hashed as [].
func (e *BatchEmitter) signBatch(events []ProducerEvent, gaps []Gap) (Batch, error) {
	batch := Batch{
		KeyID:  e.signer.KeyID(),
		Epoch:  e.epoch,
		TSHost: FormatTime(e.now()),
		Events: append([]ProducerEvent{}, events...),
		Gaps:   append([]Gap{}, gaps...),
		Ranges: seqRanges(events),
	}
	var hashes [3]string
	for i, list := range []any{batch.Events, batch.Gaps, batch.Ranges} {
		hash, err := HashJSON(list)
		if err != nil {
			return Batch{}, err
		}
		hashes[i] = hash
	}
	batch.ProducerHash = hashes[0]
	batch.HostSig = e.signer.Sign(DomainBatch,
		signPayload(hashes[0], hashes[1], hashes[2], batch.Epoch, batch.TSHost, batch.KeyID))
	return batch, nil
}

// seqRanges returns the sequence range of each tenant and agent in events, in
// order of first appearance.
func seqRanges(events []ProducerEvent) []SeqRange {
	ranges := []SeqRange{}
	index := map[chain]int{}
	for _, ev := range events {
		key := chain{ev.TenantID, ev.AgentID}
		i, ok := index[key]
		if !ok {
			i = len(ranges)
			index[key] = i
			ranges = append(ranges, SeqRange{TenantID: ev.TenantID, AgentID: ev.AgentID, FirstSeq: ev.ProducerSeq})
		}
		ranges[i].LastSeq = ev.ProducerSeq
	}
	return ranges
}

// lastSeqs returns the last sequence number of every tenant and agent, ordered
// by tenant and agent.
func (e *BatchEmitter) lastSeqs() []LastSeq {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]LastSeq, 0, len(e.seq))
	for key, seq := range e.seq {
		out = append(out, LastSeq{TenantID: key.tenant, AgentID: key.agent, Seq: seq})
	}
	slices.SortFunc(out, func(a, b LastSeq) int {
		return cmp.Or(cmp.Compare(a.TenantID, b.TenantID), cmp.Compare(a.AgentID, b.AgentID))
	})
	return out
}

// sendHeartbeat sends one signed liveness message with the binary hash and the
// last assigned sequence numbers. It reports whether the backend took it. A
// failure marks the emitter degraded; the next tick tries again.
func (e *BatchEmitter) sendHeartbeat(ctx context.Context) bool {
	hb, err := e.signer.signHeartbeat(e.binary, e.epoch, e.lastSeqs(), FormatTime(e.now()))
	if err == nil {
		err = e.client.SendHeartbeat(ctx, hb)
	}
	if err != nil {
		e.failed(err)
		e.log.Warn("audit heartbeat failed")
		return false
	}
	e.registered = true
	e.lastHB.Store(e.now().UnixNano())
	if !e.buf.pending() {
		e.degraded.Store(false)
	}
	return true
}
