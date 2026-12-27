package audit_test

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/schmenniooo/proxie/internal/audit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// RFC 8032 test vector 1 seed. The matching public key is
// d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a.
const testSeedHex = "9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60"

func testSigner(t *testing.T) *audit.Signer {
	t.Helper()
	seed, err := hex.DecodeString(testSeedHex)
	require.NoError(t, err)
	s, err := audit.NewSigner(ed25519.NewKeyFromSeed(seed))
	require.NoError(t, err)
	return s
}

func TestCanonicalJSONSortsKeysAndKeepsNumbers(t *testing.T) {
	raw, err := audit.CanonicalJSON(map[string]any{
		"b": json.Number("2"),
		"a": json.Number("1"),
		"nested": map[string]any{
			"z": true,
			"m": "x",
		},
	})
	require.NoError(t, err)
	assert.JSONEq(t, `{"a":1,"b":2,"nested":{"m":"x","z":true}}`, string(raw))
	assert.NotContains(t, string(raw), " ")
	assert.True(t, len(raw) > 0 && raw[0] == '{')
	assert.Less(t, string(raw), `{"b":`)
}

func TestFormatTimeUsesUTCMicroseconds(t *testing.T) {
	ts := time.Date(2026, 12, 13, 14, 30, 1, 120000000, time.FixedZone("CET", 3600))
	assert.Equal(t, "2026-12-13T13:30:01.120000Z", audit.FormatTime(ts))
}

func TestSignAndVerifyBatchDomain(t *testing.T) {
	s := testSigner(t)
	payload := []byte("producer-hash\n1\n2\n" + s.KeyID())
	sig := s.Sign(audit.DomainBatch, payload)
	assert.True(t, audit.Verify(s.PublicKey(), audit.DomainBatch, payload, sig))
	assert.False(t, audit.Verify(s.PublicKey(), audit.DomainHeartbeat, payload, sig))
}

func TestVectorsMatchSignatureAndSequence(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "vectors-v0", "01_signed_batch.json"))
	require.NoError(t, err)
	var vec struct {
		SeedHex      string                `json:"seed_hex"`
		KeyID        string                `json:"key_id"`
		ProducerHash string                `json:"producer_hash"`
		FirstSeq     uint64                `json:"first_seq"`
		LastSeq      uint64                `json:"last_seq"`
		HostSig      string                `json:"host_sig"`
		Events       []audit.ProducerEvent `json:"events"`
	}
	require.NoError(t, json.Unmarshal(raw, &vec))

	seed, err := hex.DecodeString(vec.SeedHex)
	require.NoError(t, err)
	signer, err := audit.NewSigner(ed25519.NewKeyFromSeed(seed))
	require.NoError(t, err)

	assert.Equal(t, vec.KeyID, signer.KeyID())
	hash, err := audit.ProducerHash(vec.Events)
	require.NoError(t, err)
	assert.Equal(t, vec.ProducerHash, hash)
	require.Len(t, vec.Events, 2)
	assert.Equal(t, uint64(1), vec.Events[0].ProducerSeq)
	assert.Equal(t, uint64(2), vec.Events[1].ProducerSeq)
	assert.Equal(t, vec.FirstSeq, vec.Events[0].ProducerSeq)
	assert.Equal(t, vec.LastSeq, vec.Events[1].ProducerSeq)

	payload := []byte(vec.ProducerHash + "\n1\n2\n" + vec.KeyID)
	assert.Equal(t, vec.HostSig, signer.Sign(audit.DomainBatch, payload))
	assert.True(t, audit.Verify(signer.PublicKey(), audit.DomainBatch, payload, vec.HostSig))
}

func TestHeartbeatVectorMatches(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "vectors-v0", "02_signed_heartbeat.json"))
	require.NoError(t, err)
	var vec struct {
		SeedHex    string `json:"seed_hex"`
		KeyID      string `json:"key_id"`
		BinaryHash string `json:"binary_hash"`
		LastSeq    uint64 `json:"last_seq"`
		TSHost     string `json:"ts_host"`
		HostSig    string `json:"host_sig"`
	}
	require.NoError(t, json.Unmarshal(raw, &vec))

	seed, err := hex.DecodeString(vec.SeedHex)
	require.NoError(t, err)
	signer, err := audit.NewSigner(ed25519.NewKeyFromSeed(seed))
	require.NoError(t, err)
	assert.Equal(t, vec.KeyID, signer.KeyID())

	payload := []byte(vec.BinaryHash + "\n2\n" + vec.TSHost + "\n" + vec.KeyID)
	assert.Equal(t, vec.HostSig, signer.Sign(audit.DomainHeartbeat, payload))
	assert.True(t, audit.Verify(signer.PublicKey(), audit.DomainHeartbeat, payload, vec.HostSig))
}
