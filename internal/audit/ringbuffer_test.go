package audit_test

import (
	"testing"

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
