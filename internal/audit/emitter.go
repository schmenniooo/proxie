package audit

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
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
	IngestKey         string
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

var _ Emitter = (*BatchEmitter)(nil)

// NewEmitter starts the background sender and heartbeat. Call Close to
// flush pending events.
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
		client = NewClient(opts.BackendURL, opts.IngestKey, 5*time.Second)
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

// Emit queues ev. It never blocks: a full buffer drops the oldest event
// and records a gap. A closed emitter drops the event.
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

// Close stops the emitter and flushes pending events until ctx is done.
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
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *BatchEmitter) shutdownContext() context.Context {
	e.closeMu.Lock()
	defer e.closeMu.Unlock()
	if e.closeCtx != nil {
		return e.closeCtx
	}
	return context.Background()
}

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
	var resume time.Time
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

// flushAll sends what is left until nothing is pending or ctx is done.
func (e *BatchEmitter) flushAll(ctx context.Context) {
	backoff := defaultBackoffMin
	for e.buf.pending() && ctx.Err() == nil {
		err := e.flushOnce(ctx)
		if err == nil {
			backoff = defaultBackoffMin
			continue
		}
		if _, rejected := rejectedStatus(err); rejected && e.buf.len() == 0 {
			return // only gaps are left and the backend does not take them
		}
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff = nextBackoff(backoff)
	}
}

func (e *BatchEmitter) flushOnce(ctx context.Context) error {
	e.mu.Lock()
	e.flushing = true
	events := e.buf.peek(e.opts.BatchSize)
	gaps := e.buf.takeGaps()
	e.mu.Unlock()
	acked := false
	defer func() {
		e.mu.Lock()
		if !acked {
			e.buf.restoreGaps()
		}
		e.flushing = false
		e.mu.Unlock()
	}()
	if len(events) == 0 && len(gaps) == 0 {
		return nil
	}
	batch, err := e.signBatch(events, gaps)
	if err != nil {
		e.errors.Add(1)
		return err
	}
	if err := e.client.SendBatch(ctx, batch); err != nil {
		e.errors.Add(1)
		e.degraded.Store(true)
		// Before registration the backend may reject any batch, so only a
		// known key makes a rejection final.
		if status, rejected := rejectedStatus(err); rejected && e.registered && len(events) > 0 {
			e.discard(events)
			e.log.Warn("audit batch rejected, events recorded as gap",
				slog.Int("status", status), slog.Int("events", len(events)))
			return nil
		}
		e.log.Warn("audit batch send failed")
		return err
	}
	e.mu.Lock()
	e.buf.dropFront(len(events))
	e.buf.ackGaps()
	acked = true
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
	return nil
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
