package audit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"time"
)

// Heartbeat is the signed liveness message sent about every 15 seconds.
// Epoch names the emitter run that numbered the events in LastSeqs.
type Heartbeat struct {
	BinaryHash string    `json:"binary_hash"`
	KeyID      string    `json:"key_id"`
	Epoch      string    `json:"epoch"`
	LastSeqs   []LastSeq `json:"last_seqs"`
	TSHost     string    `json:"ts_host"`
	HostSig    string    `json:"host_sig"`
}

// LastSeq is the last sequence number assigned to one tenant and agent.
type LastSeq struct {
	TenantID string `json:"tenant_id"`
	AgentID  string `json:"agent_id"`
	Seq      uint64 `json:"last_seq"`
}

// BinaryHash returns the hex SHA-256 of the running executable.
func BinaryHash() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("audit: executable path: %w", err)
	}
	return HashFile(path)
}

// HashFile returns the hex SHA-256 of the file at path.
func HashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("audit: hash file: %w", err)
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("audit: hash file: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// signHeartbeat signs the binary hash, the hash of lastSeqs, the epoch, the
// time and the key id.
func (s *Signer) signHeartbeat(binaryHash, epoch string, lastSeqs []LastSeq, ts string) (Heartbeat, error) {
	hash, err := HashJSON(lastSeqs)
	if err != nil {
		return Heartbeat{}, err
	}
	return Heartbeat{
		BinaryHash: binaryHash,
		KeyID:      s.keyID,
		Epoch:      epoch,
		LastSeqs:   lastSeqs,
		TSHost:     ts,
		HostSig:    s.Sign(DomainHeartbeat, signPayload(binaryHash, hash, epoch, ts, s.keyID)),
	}, nil
}

// CheckBackend sends the backend one signed heartbeat without an emitter. Nil
// means that the backend is reachable and accepts the API token and the host
// key. The heartbeat has an epoch of its own and no sequence numbers. The key is
// not registered, because that could use up the one-time registration token. An
// error wraps ErrUnauthorized when the backend refuses the token or the key.
func CheckBackend(ctx context.Context, client *Client, signer *Signer) error {
	binary, err := BinaryHash()
	if err != nil {
		return err
	}
	hb, err := signer.signHeartbeat(binary, newEventID(), []LastSeq{}, FormatTime(time.Now()))
	if err != nil {
		return err
	}
	return client.SendHeartbeat(ctx, hb)
}
