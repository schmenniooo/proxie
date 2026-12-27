package audit_test

import (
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
		IngestKey:         "ingest-secret",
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
