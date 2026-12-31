package audit_test

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/schmenniooo/proxie/internal/audit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func startEmitter(t *testing.T, backend *fakeBackend, buf, batch int) *audit.BatchEmitter {
	t.Helper()
	em, err := audit.NewEmitter(audit.Options{
		BackendURL:        backend.URL,
		BackendAPIToken:   "ingest-secret",
		Signer:            testSigner(t),
		BufferSize:        buf,
		BatchSize:         batch,
		HeartbeatInterval: time.Hour,
		FlushInterval:     20 * time.Millisecond,
		BinaryHash:        "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	})
	require.NoError(t, err)
	return em
}

func sampleEvent() audit.Event {
	return audit.Event{TenantID: "acme", AgentID: "app", Type: audit.TypeHTTPRequest, Source: audit.SourceProxy}
}

func TestEmitAssignsSequentialProducerSeq(t *testing.T) {
	backend := newFakeBackend(t)
	em := startEmitter(t, backend, 16, 2)
	t.Cleanup(func() { _ = em.Close(t.Context()) })

	em.Emit(sampleEvent())
	em.Emit(sampleEvent())

	require.Eventually(t, func() bool {
		batches, _ := backend.snapshot()
		return len(batches) >= 1 && len(batches[0].Events) == 2
	}, 2*time.Second, 10*time.Millisecond)

	batches, beats := backend.snapshot()
	require.NotEmpty(t, batches)
	assert.Equal(t, uint64(1), batches[0].Events[0].ProducerSeq)
	assert.Equal(t, uint64(2), batches[0].Events[1].ProducerSeq)
	assert.Equal(t, batches[0].ProducerHash, mustHash(t, batches[0].Events))
	assert.True(t, audit.Verify(testSigner(t).PublicKey(), audit.DomainBatch,
		[]byte(batches[0].ProducerHash+"\n1\n2\n"+batches[0].KeyID), batches[0].HostSig))
	require.NotEmpty(t, beats)
	assert.Equal(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", beats[0].BinaryHash)
}

func TestEmitDoesNotBlockWhenBackendIsDown(t *testing.T) {
	backend := newFakeBackend(t)
	backend.setFail(true)
	em := startEmitter(t, backend, 32, 8)
	t.Cleanup(func() { _ = em.Close(t.Context()) })

	start := time.Now()
	for i := 0; i < 20; i++ {
		em.Emit(sampleEvent())
	}
	assert.Less(t, time.Since(start), 200*time.Millisecond)
	assert.Equal(t, 20, em.Status().QueueLength)

	backend.setFail(false)
	require.Eventually(t, func() bool {
		return em.Status().QueueLength == 0 && em.Status().Sent == 20
	}, 3*time.Second, 20*time.Millisecond)
}

func TestCloseFlushesPendingEvents(t *testing.T) {
	backend := newFakeBackend(t)
	em := startEmitter(t, backend, 16, 100)

	em.Emit(sampleEvent())
	require.NoError(t, em.Close(t.Context()))

	batches, _ := backend.snapshot()
	require.NotEmpty(t, batches)
	assert.Equal(t, uint64(1), batches[len(batches)-1].Events[0].ProducerSeq)
	assert.Equal(t, uint64(1), em.Status().Sent)
}

// waitForStart waits for the first heartbeat, which follows registration.
func waitForStart(t *testing.T, backend *fakeBackend) {
	t.Helper()
	require.Eventually(t, func() bool {
		_, beats := backend.snapshot()
		return len(beats) > 0
	}, 2*time.Second, 5*time.Millisecond)
}

func delivered(backend *fakeBackend, seq uint64) bool {
	batches, _ := backend.snapshot()
	return slices.ContainsFunc(batches, func(b audit.Batch) bool {
		return slices.ContainsFunc(b.Events, func(ev audit.ProducerEvent) bool { return ev.ProducerSeq == seq })
	})
}

func reportedGap(backend *fakeBackend, gap audit.Gap) bool {
	batches, _ := backend.snapshot()
	return slices.ContainsFunc(batches, func(b audit.Batch) bool { return slices.Contains(b.Gaps, gap) })
}

func TestDropsDuringASendAreReportedInALaterBatch(t *testing.T) {
	backend := newFakeBackend(t)
	em := startEmitter(t, backend, 2, 8)
	t.Cleanup(func() { _ = em.Close(t.Context()) })
	waitForStart(t, backend)

	backend.block()
	em.Emit(sampleEvent())
	require.Eventually(t, func() bool { return backend.batchRequestCount() == 1 }, 2*time.Second, time.Millisecond)
	for range 4 { // one fits, three are dropped while the batch is in flight
		em.Emit(sampleEvent())
	}
	backend.release()

	require.Eventually(t, func() bool {
		return reportedGap(backend, audit.Gap{TenantID: "acme", AgentID: "app", FromSeq: 3, ToSeq: 5, Dropped: 3})
	}, 2*time.Second, 10*time.Millisecond)
	assert.Empty(t, em.Detail().Gaps)
}

func TestRejectedBatchBecomesAGapAndDoesNotBlockLaterEvents(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusConflict, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			backend := newFakeBackend(t)
			backend.rejectBatches(status)
			em := startEmitter(t, backend, 16, 8)
			t.Cleanup(func() { _ = em.Close(t.Context()) })
			waitForStart(t, backend)

			em.Emit(sampleEvent())
			require.Eventually(t, func() bool { return em.Status().Dropped == 1 }, 2*time.Second, 5*time.Millisecond)
			em.Emit(sampleEvent())

			require.Eventually(t, func() bool {
				return delivered(backend, 2) &&
					reportedGap(backend, audit.Gap{TenantID: "acme", AgentID: "app", FromSeq: 1, ToSeq: 1, Dropped: 1})
			}, 2*time.Second, 10*time.Millisecond)
			assert.False(t, delivered(backend, 1))
			assert.Equal(t, uint64(1), em.Detail().Tenants["acme"].Dropped)
			assert.Zero(t, em.Detail().Tenants["acme"].QueueLen)
		})
	}
}

func TestOnlyTheRejectedEventIsDroppedFromABatch(t *testing.T) {
	backend := newFakeBackend(t)
	backend.rejectModel = "bad"
	em := startEmitter(t, backend, 16, 8)
	t.Cleanup(func() { _ = em.Close(t.Context()) })
	waitForStart(t, backend)

	// Hold the first batch back, so the next events share one batch.
	backend.block()
	em.Emit(audit.Event{TenantID: "acme", AgentID: "app"})
	require.Eventually(t, func() bool { return backend.batchRequestCount() == 1 }, 2*time.Second, time.Millisecond)
	for _, tenant := range []string{"acme", "acme", "evil", "acme", "acme", "evil", "acme"} {
		ev := audit.Event{TenantID: tenant, AgentID: "app"}
		if tenant == "evil" {
			ev.Meta.Model = "bad"
		}
		em.Emit(ev)
	}
	backend.release()

	require.Eventually(t, func() bool {
		return reportedGap(backend, audit.Gap{TenantID: "evil", AgentID: "app", FromSeq: 1, ToSeq: 2, Dropped: 2}) ||
			(reportedGap(backend, audit.Gap{TenantID: "evil", AgentID: "app", FromSeq: 1, ToSeq: 1, Dropped: 1}) &&
				reportedGap(backend, audit.Gap{TenantID: "evil", AgentID: "app", FromSeq: 2, ToSeq: 2, Dropped: 1}))
	}, 3*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool { return em.Detail().Tenants["acme"].Sent == 6 }, 2*time.Second, 10*time.Millisecond)
	tenants := em.Detail().Tenants
	assert.Zero(t, tenants["acme"].Dropped)
	assert.Equal(t, uint64(2), tenants["evil"].Dropped)
}

func TestARejectedGapDoesNotAffectEventsOrOtherTenants(t *testing.T) {
	backend := newFakeBackend(t)
	backend.rejectModel = "bad"
	backend.rejectGapsOf = "evil"
	em := startEmitter(t, backend, 16, 8)
	t.Cleanup(func() { _ = em.Close(t.Context()) })
	waitForStart(t, backend)

	bad := audit.Meta{Model: "bad"}
	em.Emit(audit.Event{TenantID: "evil", AgentID: "app", Meta: bad})
	require.Eventually(t, func() bool { return em.Status().Dropped == 1 }, 2*time.Second, 5*time.Millisecond)
	for range 5 {
		em.Emit(sampleEvent())
	}
	em.Emit(audit.Event{TenantID: "acme", AgentID: "app", Meta: bad})

	require.Eventually(t, func() bool {
		return em.Detail().Tenants["acme"].Sent == 5 &&
			reportedGap(backend, audit.Gap{TenantID: "acme", AgentID: "app", FromSeq: 6, ToSeq: 6, Dropped: 1})
	}, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, uint64(2), em.Status().Dropped)
	// The backend never took this gap, so it stays pending.
	assert.Contains(t, em.Detail().Gaps, audit.Gap{TenantID: "evil", AgentID: "app", FromSeq: 1, ToSeq: 1, Dropped: 1})
}

func TestRecoverableRejectionsAreRetried(t *testing.T) {
	backend := newFakeBackend(t)
	backend.rejectBatches(http.StatusUnauthorized, http.StatusNotFound, http.StatusTooManyRequests)
	em := startEmitter(t, backend, 16, 8)
	t.Cleanup(func() { _ = em.Close(t.Context()) })

	em.Emit(sampleEvent())

	require.Eventually(t, func() bool { return delivered(backend, 1) }, 3*time.Second, 10*time.Millisecond)
	assert.Zero(t, em.Status().Dropped)
}

func TestRegistrationIsRetriedAndEventsSurviveUntilThen(t *testing.T) {
	backend := newFakeBackend(t)
	backend.unregistered = true
	backend.registerFailures = 3
	em := startEmitter(t, backend, 16, 8)
	t.Cleanup(func() { _ = em.Close(t.Context()) })

	em.Emit(sampleEvent())

	require.Eventually(t, func() bool { return delivered(backend, 1) }, 5*time.Second, 10*time.Millisecond)
	assert.Zero(t, em.Status().Dropped)
	assert.Equal(t, audit.StatusUp, em.Status().State)
}

func TestCloseBacksOffWhileTheBackendIsDown(t *testing.T) {
	backend := newFakeBackend(t)
	backend.setFail(true)
	em := startEmitter(t, backend, 16, 8)
	em.Emit(sampleEvent())

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, em.Close(ctx), context.DeadlineExceeded)

	assert.Less(t, backend.batchRequestCount(), 10)
	assert.Equal(t, 1, em.Status().QueueLength)
}

func TestCloseRetriesGapsThatCanStillBeDelivered(t *testing.T) {
	backend := newFakeBackend(t)
	backend.rejectGapsOf = "acme"
	em, err := audit.NewEmitter(audit.Options{
		BackendURL:        backend.URL,
		Signer:            testSigner(t),
		BufferSize:        16,
		BatchSize:         8,
		HeartbeatInterval: time.Hour,
		FlushInterval:     time.Hour, // only Close sends
		BinaryHash:        "aa",
	})
	require.NoError(t, err)
	waitForStart(t, backend)
	// Both events are rejected (as a pair, then one by one) and become gaps.
	// Then the gap of acme is rejected and the one of zeta fails once.
	backend.rejectBatches(400, 400, 400, 400, http.StatusServiceUnavailable)
	em.Emit(audit.Event{TenantID: "acme", AgentID: "app"})
	em.Emit(audit.Event{TenantID: "zeta", AgentID: "app"})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err = em.Close(ctx)

	assert.True(t, reportedGap(backend, audit.Gap{TenantID: "zeta", AgentID: "app", FromSeq: 1, ToSeq: 1, Dropped: 1}))
	require.Error(t, err, "the gap of acme was never delivered")
	assert.NoError(t, ctx.Err(), "a final rejection must not use up the shutdown time")
}

func TestStatusDisabledWhenEmitterNil(t *testing.T) {
	var em *audit.BatchEmitter
	assert.Equal(t, audit.StatusDisabled, em.Status().State)
	assert.Equal(t, audit.StatusDisabled, audit.NopEmitter{}.Status().State)
}

func mustHash(t *testing.T, events []audit.ProducerEvent) string {
	t.Helper()
	h, err := audit.ProducerHash(events)
	require.NoError(t, err)
	return h
}
