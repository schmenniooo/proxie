package audit_test

import (
	"testing"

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
