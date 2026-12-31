package audit_test

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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

func TestCanonicalJSONEscapesOnlyWhatJSONRequires(t *testing.T) {
	raw, err := audit.CanonicalJSON("a&b<c>\u2028\u2029ä\\u2028\"\n\x01")
	require.NoError(t, err)
	assert.Equal(t, "\"a&b<c>\u2028\u2029ä\\\\u2028\\\"\\n\\u0001\"", string(raw))
}

func TestSignAndVerifyBatchDomain(t *testing.T) {
	s := testSigner(t)
	payload := []byte("payload\n" + s.KeyID())
	sig := s.Sign(audit.DomainBatch, payload)
	assert.True(t, audit.Verify(s.PublicKey(), audit.DomainBatch, payload, sig))
	assert.False(t, audit.Verify(s.PublicKey(), audit.DomainHeartbeat, payload, sig))
}

func readVector(t *testing.T, name string, into any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "vectors-v0", name))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, into))
}

// The hashes and signatures in the vectors were not made with this package.
func TestBatchVectorsMatch(t *testing.T) {
	for _, name := range []string{"01_signed_batch.json", "03_signed_gaps.json"} {
		t.Run(name, func(t *testing.T) {
			var vec struct {
				audit.Batch
				GapsHash   string `json:"gaps_hash"`
				RangesHash string `json:"ranges_hash"`
			}
			readVector(t, name, &vec)
			signer := testSigner(t)

			assert.Equal(t, vec.KeyID, signer.KeyID())
			assert.Equal(t, vec.ProducerHash, mustHash(t, vec.Events))
			assert.Equal(t, vec.GapsHash, mustHash(t, vec.Gaps))
			assert.Equal(t, vec.RangesHash, mustHash(t, vec.Ranges))
			assertSigned(t, vec.Batch)
		})
	}
}

func TestHeartbeatVectorMatches(t *testing.T) {
	var vec struct {
		audit.Heartbeat
		LastSeqsHash string `json:"last_seqs_hash"`
	}
	readVector(t, "02_signed_heartbeat.json", &vec)
	signer := testSigner(t)

	assert.Equal(t, vec.KeyID, signer.KeyID())
	assert.Equal(t, vec.LastSeqsHash, mustHash(t, vec.LastSeqs))
	payload := []byte(strings.Join([]string{vec.BinaryHash, vec.LastSeqsHash, vec.Epoch, vec.TSHost, vec.KeyID}, "\n"))
	assert.Equal(t, vec.HostSig, signer.Sign(audit.DomainHeartbeat, payload))
}
