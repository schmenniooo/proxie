package audit_test

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/schmenniooo/proxie/internal/audit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHashFileIsStableSHA256(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bin")
	require.NoError(t, os.WriteFile(path, []byte("proxie-binary"), 0o600))

	got, err := audit.HashFile(path)
	require.NoError(t, err)
	assert.Len(t, got, 64)

	again, err := audit.HashFile(path)
	require.NoError(t, err)
	assert.Equal(t, got, again)
}

func TestBinaryHashReadsExecutable(t *testing.T) {
	got, err := audit.BinaryHash()
	require.NoError(t, err)
	assert.Len(t, got, 64)
}

func TestCheckBackendSendsASignedHeartbeatWithoutSequences(t *testing.T) {
	backend := newFakeBackend(t)
	signer := testSigner(t)
	client := audit.NewClient(backend.URL, "ingest-secret", time.Second)

	require.NoError(t, audit.CheckBackend(t.Context(), client, signer))

	_, beats := backend.snapshot()
	require.Len(t, beats, 1)
	assert.Equal(t, signer.KeyID(), beats[0].KeyID)
	assert.NotEmpty(t, beats[0].Epoch)
	assert.NotEmpty(t, beats[0].HostSig)
	assert.NotNil(t, beats[0].LastSeqs, "an empty list is sent as []")
	assert.Empty(t, beats[0].LastSeqs)
}

func TestCheckBackendTellsARefusedKeyFromOtherFailures(t *testing.T) {
	backend := newFakeBackend(t)
	client := audit.NewClient(backend.URL, "ingest-secret", time.Second)
	backend.set(func(f *fakeBackend) { f.unregistered, f.unregisteredStatus = true, http.StatusUnauthorized })
	require.ErrorIs(t, audit.CheckBackend(t.Context(), client, testSigner(t)), audit.ErrUnauthorized)

	backend.setFail(true)
	err := audit.CheckBackend(t.Context(), client, testSigner(t))
	require.Error(t, err)
	assert.NotErrorIs(t, err, audit.ErrUnauthorized)
}
