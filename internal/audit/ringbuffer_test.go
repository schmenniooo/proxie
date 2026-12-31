package audit_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/schmenniooo/proxie/internal/audit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRingBufferDropsOldestAndRecordsGap(t *testing.T) {
	// Exercised through the emitter so the public API stays the only entry.
	backend := newFakeBackend(t)
	em := startEmitter(t, backend, 2, 8)
	t.Cleanup(func() { _ = em.Close(t.Context()) })

	backend.block()
	for i := 0; i < 5; i++ {
		em.Emit(sampleEvent())
	}

	st := em.Status()
	assert.Equal(t, 2, st.QueueLength)
	assert.GreaterOrEqual(t, st.Dropped, uint64(3))
	detail := em.Detail()
	require.NotEmpty(t, detail.Gaps)
	assert.Equal(t, uint64(1), detail.Gaps[0].FromSeq)
	assert.GreaterOrEqual(t, detail.Gaps[0].ToSeq, uint64(3))
}

func TestGapListStaysBoundedWhenAgentsAlternate(t *testing.T) {
	const agents, capacity, events = 2, 4, 1000
	backend := newFakeBackend(t)
	backend.setFail(true)
	em := startEmitter(t, backend, capacity, 8)
	t.Cleanup(func() {
		backend.setFail(false)
		_ = em.Close(t.Context())
	})

	for i := range events {
		em.Emit(audit.Event{TenantID: "acme", AgentID: string(rune('a' + i%agents))})
	}

	detail := em.Detail()
	assert.LessOrEqual(t, len(detail.Gaps), agents+capacity)
	var dropped uint64
	for _, g := range detail.Gaps {
		assert.Equal(t, g.ToSeq-g.FromSeq+1, g.Dropped)
		dropped += g.Dropped
	}
	assert.Equal(t, uint64(events-capacity), dropped)
	assert.Equal(t, detail.Dropped, dropped)
}

func TestAnEvictedEventCountsForItsOwnTenant(t *testing.T) {
	backend := newFakeBackend(t)
	backend.setFail(true)
	em := newTestEmitter(t, backend, 2, 2, time.Hour)
	t.Cleanup(func() {
		backend.setFail(false)
		_ = em.Close(t.Context())
	})
	em.Emit(audit.Event{TenantID: "acme", AgentID: "app"})
	em.Emit(audit.Event{TenantID: "acme", AgentID: "app"})
	// Wait until the failed send is over, so the next event evicts one.
	require.Eventually(t, func() bool { return backend.batchRequestCount() > 0 && em.Status().Errors >= 3 }, 2*time.Second, time.Millisecond)
	time.Sleep(20 * time.Millisecond)

	em.Emit(audit.Event{TenantID: "zeta", AgentID: "app"})

	tenants := em.Detail().Tenants
	assert.Equal(t, uint64(1), tenants["acme"].Dropped)
	assert.Equal(t, 1, tenants["acme"].QueueLen)
	assert.Zero(t, tenants["zeta"].Dropped)
	assert.Equal(t, 1, tenants["zeta"].QueueLen)
}

// emitAlternating emits n rejected events, each followed by an accepted one,
// so no two gaps touch. It returns once all of them were handled.
func emitAlternating(t *testing.T, em *audit.BatchEmitter, n int) {
	t.Helper()
	for range n {
		em.Emit(audit.Event{TenantID: "acme", AgentID: "app", Meta: audit.Meta{Model: "bad"}})
		em.Emit(sampleEvent())
	}
	require.Eventually(t, func() bool { return em.Status().QueueLength == 0 }, 10*time.Second, 5*time.Millisecond)
}

func droppedIn(gaps []audit.Gap) (sum uint64) {
	for _, g := range gaps {
		sum += g.Dropped
	}
	return sum
}

func TestRefusedGapsAreMerged(t *testing.T) {
	backend := newFakeBackend(t)
	backend.rejectModel, backend.rejectGapsOf = "bad", "acme"
	em := startEmitter(t, backend, 256, 8)
	t.Cleanup(func() { _ = em.Close(t.Context()) })

	emitAlternating(t, em, 20)

	want := []audit.Gap{{TenantID: "acme", AgentID: "app", FromSeq: 1, ToSeq: 39, Dropped: 20}}
	require.Eventually(t, func() bool { return assert.ObjectsAreEqual(want, em.Detail().Gaps) }, 5*time.Second, 10*time.Millisecond)
}

func TestGapsStayBoundedWhileOnlyGapReportsFail(t *testing.T) {
	const rejected, perAgent = 100, 64
	backend := newFakeBackend(t)
	backend.rejectModel, backend.failGaps = "bad", true
	em := startEmitter(t, backend, 256, 8)
	t.Cleanup(func() { _ = em.Close(t.Context()) })

	emitAlternating(t, em, rejected)

	require.Eventually(t, func() bool {
		gaps := em.Detail().Gaps
		return len(gaps) <= perAgent && droppedIn(gaps) == rejected
	}, 2*time.Second, 5*time.Millisecond)
}

func TestTooLargeGapReportsAreSplit(t *testing.T) {
	backend := newFakeBackend(t)
	backend.rejectModel, backend.failGaps, backend.maxGaps = "bad", true, 10
	em := startEmitter(t, backend, 256, 8)
	t.Cleanup(func() { _ = em.Close(t.Context()) })
	emitAlternating(t, em, 30)
	require.Len(t, em.Detail().Gaps, 30)

	backend.set(func(f *fakeBackend) { f.failGaps = false })

	require.Eventually(t, func() bool { return len(em.Detail().Gaps) == 0 }, 10*time.Second, 10*time.Millisecond)
	batches, _ := backend.snapshot()
	var reported []audit.Gap
	for _, b := range batches {
		reported = append(reported, b.Gaps...)
	}
	assert.Len(t, reported, 30, "%d is refused, never lost", http.StatusRequestEntityTooLarge)
}
