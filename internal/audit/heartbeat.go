package audit

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
)

// Heartbeat is the signed liveness message sent about every 15 seconds.
type Heartbeat struct {
	BinaryHash string `json:"binary_hash"`
	KeyID      string `json:"key_id"`
	LastSeq    uint64 `json:"last_seq"`
	TSHost     string `json:"ts_host"`
	HostSig    string `json:"host_sig"`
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

func (s *Signer) signHeartbeat(binaryHash string, lastSeq uint64, ts string) Heartbeat {
	hb := Heartbeat{
		BinaryHash: binaryHash,
		KeyID:      s.keyID,
		LastSeq:    lastSeq,
		TSHost:     ts,
	}
	hb.HostSig = s.Sign(DomainHeartbeat, heartbeatSignPayload(binaryHash, lastSeq, ts, s.keyID))
	return hb
}
