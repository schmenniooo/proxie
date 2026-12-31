package audit

import (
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
)

// Batch is a signed group of producer events.
type Batch struct {
	KeyID        string          `json:"key_id"`
	Events       []ProducerEvent `json:"events"`
	Gaps         []Gap           `json:"gaps,omitempty"`
	ProducerHash string          `json:"producer_hash"`
	FirstSeq     uint64          `json:"first_seq"`
	LastSeq      uint64          `json:"last_seq"`
	HostSig      string          `json:"host_sig"`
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
	LastSeq uint64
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

	mu       sync.Mutex
	seq      map[string]uint64
	tenants  map[string]*tenantCounters
	lastSeq  uint64
	closed   bool
	flushing bool

	sent     atomic.Uint64
	errors   atomic.Uint64
	lastHB   atomic.Int64
	degraded atomic.Bool

	wake chan struct{}
	stop chan struct{}
	done chan struct{}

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
		seq:     map[string]uint64{},
		tenants: map[string]*tenantCounters{},
		wake:    make(chan struct{}, 1),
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
// Close, events are ignored.
func (e *BatchEmitter) Emit(ev Event) {
	if e == nil {
		return
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	queued := e.prepareLocked(ev)
	tc := e.tenantLocked(queued.TenantID)
	if e.flushing && e.buf.len() == e.buf.cap() {
		e.buf.dropIncoming(queued)
		tc.dropped++
		tc.lastSeq = queued.ProducerSeq
		e.lastSeq = queued.ProducerSeq
		e.mu.Unlock()
		return
	}
	dropped := e.buf.push(queued)
	if dropped {
		tc.dropped++
		if tc.queued > 0 {
			tc.queued--
		}
	}
	tc.queued++
	tc.lastSeq = queued.ProducerSeq
	e.lastSeq = queued.ProducerSeq
	e.mu.Unlock()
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
	key := ev.TenantID + "\x00" + ev.AgentID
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

// Detail returns Status plus gaps, last sequence and per-tenant counters.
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
		LastSeq: e.lastSeq,
		Gaps:    e.buf.snapshotGaps(),
		Tenants: tenants,
	}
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
// key, then reacts to five signals until Close: a full batch is waiting
// (wake), the flush interval passed, registration is due for a retry, a
// heartbeat is due, or the emitter stops. On stop it flushes what is pending
// and sends a last heartbeat.
func (e *BatchEmitter) loop() {
	defer close(e.done)
	flush := time.NewTicker(e.opts.FlushInterval)
	defer flush.Stop()
	beat := time.NewTicker(e.opts.HeartbeatInterval)
	defer beat.Stop()

	e.register(context.Background())
	e.sendHeartbeat(context.Background())

	registerBackoff := defaultBackoffMin
	registerRetry := time.NewTimer(registerBackoff)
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
		if err := e.flushOnce(context.Background()); err != nil {
			resume = time.Now().Add(backoff)
			backoff = nextBackoff(backoff)
			return
		}
		backoff = defaultBackoffMin
		// Gaps wait for their own backoff, so gaps the backend does not
		// take never hold up events.
		if time.Now().Before(gapResume) {
			return
		}
		if err := e.sendGaps(context.Background()); err != nil {
			gapResume = time.Now().Add(gapBackoff)
			gapBackoff = nextBackoff(gapBackoff)
			return
		}
		gapBackoff = defaultBackoffMin
	}
	for {
		select {
		case <-e.stop:
			ctx := e.shutdownContext()
			e.flushAll(ctx)
			e.sendHeartbeat(ctx)
			return
		case <-e.wake:
			if e.buf.len() >= e.opts.BatchSize {
				send()
			}
		case <-flush.C:
			send()
		case <-registerRetry.C:
			if e.registered {
				continue
			}
			e.register(context.Background())
			if e.registered {
				backoff, resume = defaultBackoffMin, time.Time{}
				continue
			}
			registerBackoff = nextBackoff(registerBackoff)
			registerRetry.Reset(registerBackoff)
		case <-beat.C:
			e.sendHeartbeat(context.Background())
		}
	}
}

// nextBackoff doubles d up to defaultBackoffMax.
func nextBackoff(d time.Duration) time.Duration { return min(d*2, defaultBackoffMax) }

// register publishes the host key. The loop repeats it until the backend
// accepts the key, or accepts a batch or heartbeat signed with it.
func (e *BatchEmitter) register(ctx context.Context) {
	if err := e.client.Register(ctx, e.signer, e.opts.RegisterToken); err != nil {
		e.errors.Add(1)
		e.degraded.Store(true)
		e.log.Warn("audit key registration failed")
		return
	}
	e.registered = true
}

// flushAll is the final flush at shutdown. It sends all events, then the
// gaps, until nothing is pending or ctx is done, and waits between failed attempts so a
// backend that is down is not flooded.
func (e *BatchEmitter) flushAll(ctx context.Context) {
	backoff := defaultBackoffMin
	for e.buf.pending() && ctx.Err() == nil {
		err := e.flushOnce(ctx)
		if err == nil && e.buf.len() == 0 {
			err = e.sendGaps(ctx)
		}
		if err == nil {
			backoff = defaultBackoffMin
			continue
		}
		if errors.Is(err, errRejected) && e.buf.len() == 0 {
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
// When the backend rejects the content of a batch, flushOnce halves it until
// the event at fault is alone, and only that one is given up. A batch mixes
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
		case errors.Is(err, errRejected) && e.registered && n > 1:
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

// sendFront sends up to limit of the oldest events as one signed batch and
// returns how many that were. With nothing to send it returns 0 and nil.
//
// Events stay in the buffer until the outcome is known:
//   - Accepted: the events are removed and counted as sent.
//   - A single event rejected for its content, with a registered key: the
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
	if err := e.client.SendBatch(ctx, batch); err != nil {
		e.errors.Add(1)
		e.degraded.Store(true)
		// Before registration the backend may reject any batch, so only a
		// known key makes a rejection final.
		if errors.Is(err, errRejected) && e.registered && len(events) == 1 {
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
	e.degraded.Store(false)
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

// sendGaps reports the pending gaps, one request per tenant. They are not
// attached to events: a rejection would not tell which of the two is at
// fault. A rejected tenant's gaps stay pending and the other tenants are still
// tried. Any other failure ends the attempt. The error wraps errRejected only
// when every unsent gap was rejected, so a retry cannot help.
func (e *BatchEmitter) sendGaps(ctx context.Context) error {
	gaps := e.buf.takeGaps()
	var unsent []Gap
	var failure error
	for len(gaps) > 0 {
		end := slices.IndexFunc(gaps, func(g Gap) bool { return g.TenantID != gaps[0].TenantID })
		if end < 0 {
			end = len(gaps)
		}
		tenant := gaps[:end]
		batch, err := e.signBatch(nil, tenant)
		if err == nil {
			err = e.client.SendBatch(ctx, batch)
		}
		if err != nil {
			e.errors.Add(1)
			e.degraded.Store(true)
			e.log.Warn("audit gap report failed", slog.Int("gaps", end))
			failure = err // a recoverable failure is last and wins
			if !errors.Is(err, errRejected) {
				unsent = append(unsent, gaps...)
				break
			}
			unsent = append(unsent, tenant...)
		}
		gaps = gaps[end:]
	}
	e.buf.settleGaps(unsent)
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

// signBatch builds the message for a batch of events or of gaps. The signature covers the hash of the
// events, the first and last sequence number and the key id. It does not
// cover the gaps.
func (e *BatchEmitter) signBatch(events []ProducerEvent, gaps []Gap) (Batch, error) {
	hash, err := ProducerHash(events)
	if err != nil {
		return Batch{}, err
	}
	var first, last uint64
	if len(events) > 0 {
		first = events[0].ProducerSeq
		last = events[len(events)-1].ProducerSeq
	}
	batch := Batch{
		KeyID:        e.signer.KeyID(),
		Events:       events,
		Gaps:         gaps,
		ProducerHash: hash,
		FirstSeq:     first,
		LastSeq:      last,
	}
	batch.HostSig = e.signer.Sign(DomainBatch, batchSignPayload(hash, first, last, e.signer.KeyID()))
	return batch, nil
}

// sendHeartbeat sends one signed liveness message with the binary hash and the
// last assigned sequence number. A failure only marks the emitter degraded;
// the next tick tries again.
func (e *BatchEmitter) sendHeartbeat(ctx context.Context) {
	e.mu.Lock()
	last := e.lastSeq
	e.mu.Unlock()
	hb := e.signer.signHeartbeat(e.binary, last, FormatTime(e.now()))
	if err := e.client.SendHeartbeat(ctx, hb); err != nil {
		e.errors.Add(1)
		e.degraded.Store(true)
		e.log.Warn("audit heartbeat failed")
		return
	}
	e.registered = true
	e.lastHB.Store(e.now().UnixNano())
	if e.buf.len() == 0 {
		e.degraded.Store(false)
	}
}
