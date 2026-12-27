package audit

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// DomainBatch is the spec v0 signing prefix for event batches.
	DomainBatch = DomainPrefix + "batch"
	// DomainHeartbeat is the spec v0 signing prefix for heartbeats.
	DomainHeartbeat = DomainPrefix + "heartbeat"
	// DomainRegister is the spec v0 signing prefix for key registration.
	DomainRegister = DomainPrefix + "register"
)

// Signer holds the Ed25519 host key. The private key is never logged.
type Signer struct {
	priv  ed25519.PrivateKey
	pub   ed25519.PublicKey
	keyID string
}

// NewSigner wraps an Ed25519 private key. keyID is the hex SHA-256 of the
// public key.
func NewSigner(priv ed25519.PrivateKey) (*Signer, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("audit: host key has invalid length")
	}
	pub := priv.Public().(ed25519.PublicKey)
	sum := sha256.Sum256(pub)
	return &Signer{priv: priv, pub: pub, keyID: hex.EncodeToString(sum[:])}, nil
}

// KeyID is the public identifier of this host key.
func (s *Signer) KeyID() string { return s.keyID }

// PublicKey is the raw Ed25519 public key.
func (s *Signer) PublicKey() ed25519.PublicKey {
	out := make(ed25519.PublicKey, len(s.pub))
	copy(out, s.pub)
	return out
}

// Sign returns the base64 Ed25519 signature of domain || 0x00 || payload.
func (s *Signer) Sign(domain string, payload []byte) string {
	msg := make([]byte, 0, len(domain)+1+len(payload))
	msg = append(msg, domain...)
	msg = append(msg, 0)
	msg = append(msg, payload...)
	return base64.StdEncoding.EncodeToString(ed25519.Sign(s.priv, msg))
}

// Verify checks a base64 signature produced by Sign.
func Verify(pub ed25519.PublicKey, domain string, payload []byte, sig string) bool {
	raw, err := base64.StdEncoding.DecodeString(sig)
	if err != nil {
		return false
	}
	msg := make([]byte, 0, len(domain)+1+len(payload))
	msg = append(msg, domain...)
	msg = append(msg, 0)
	msg = append(msg, payload...)
	return ed25519.Verify(pub, msg, raw)
}

// FormatTime renders t as RFC 3339 UTC with microseconds.
func FormatTime(t time.Time) string {
	return formatTS(t)
}

// CanonicalJSON encodes v with sorted object keys, no insignificant
// whitespace, and numbers kept as decoded. Timestamps should already be
// strings in FormatTime form.
func CanonicalJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var decoded any
	if err := dec.Decode(&decoded); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := writeCanonical(&buf, decoded); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeCanonical(buf *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if x {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case string:
		enc, err := json.Marshal(x)
		if err != nil {
			return err
		}
		buf.Write(enc)
	case json.Number:
		buf.WriteString(x.String())
	case float64:
		buf.WriteString(strconv.FormatFloat(x, 'f', -1, 64))
	case []any:
		buf.WriteByte('[')
		for i, item := range x {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonical(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			enc, err := json.Marshal(k)
			if err != nil {
				return err
			}
			buf.Write(enc)
			buf.WriteByte(':')
			if err := writeCanonical(buf, x[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	default:
		return fmt.Errorf("audit: cannot canonicalize %T", v)
	}
	return nil
}

// ProducerHash is the spec v0 batch hash: SHA-256 of the canonical JSON
// array of producer events, hex encoded.
func ProducerHash(events []ProducerEvent) (string, error) {
	raw, err := CanonicalJSON(events)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func batchSignPayload(producerHash string, first, last uint64, keyID string) []byte {
	return []byte(strings.Join([]string{
		producerHash,
		strconv.FormatUint(first, 10),
		strconv.FormatUint(last, 10),
		keyID,
	}, "\n"))
}

func heartbeatSignPayload(binaryHash string, lastSeq uint64, ts, keyID string) []byte {
	return []byte(strings.Join([]string{
		binaryHash,
		strconv.FormatUint(lastSeq, 10),
		ts,
		keyID,
	}, "\n"))
}
