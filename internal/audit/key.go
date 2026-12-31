package audit

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	credHostKey = "audit-host-key"
	// keyFileForbidden are the permissions a key file must not have.
	keyFileForbidden = 0o077
	// credForbidden allows group read: systemd grants a service user access
	// to a credential through an ACL, which shows up as mode 0440.
	credForbidden = 0o037
)

// LoadHostKey reads the Ed25519 private key from a file or the environment.
// The file must not be readable by group or others (mode 0600). When both
// are empty, a systemd credential named audit-host-key is tried. The key
// material is never included in the returned error.
func LoadHostKey(file, envValue string) (ed25519.PrivateKey, error) {
	file = strings.TrimSpace(file)
	envValue = strings.TrimSpace(envValue)
	switch {
	case file != "":
		return loadHostKeyFile(file, keyFileForbidden)
	case envValue != "":
		return parseHostKey([]byte(envValue))
	default:
		if dir := strings.TrimSpace(os.Getenv("CREDENTIALS_DIRECTORY")); dir != "" {
			return LoadHostKeyCredential(dir)
		}
		return nil, fmt.Errorf("audit: host key is required")
	}
}

// LoadHostKeyCredential reads the host key from dir, the CREDENTIALS_DIRECTORY
// of a systemd service.
func LoadHostKeyCredential(dir string) (ed25519.PrivateKey, error) {
	return loadHostKeyFile(filepath.Join(strings.TrimSpace(dir), credHostKey), credForbidden)
}

func loadHostKeyFile(path string, forbidden os.FileMode) (ed25519.PrivateKey, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("audit: host key file is unreadable")
	}
	if info.Mode().Perm()&forbidden != 0 {
		return nil, fmt.Errorf("audit: host key file permissions must be 0600")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("audit: host key file is unreadable")
	}
	key, err := parseHostKey(raw)
	if err != nil {
		return nil, err
	}
	return key, nil
}

func parseHostKey(raw []byte) (ed25519.PrivateKey, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, fmt.Errorf("audit: host key is empty")
	}
	if block, _ := pem.Decode(raw); block != nil {
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("audit: host key is invalid")
		}
		priv, ok := parsed.(ed25519.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("audit: host key is invalid")
		}
		return priv, nil
	}
	text := string(raw)
	if b, err := hex.DecodeString(text); err == nil {
		return keyFromBytes(b)
	}
	if b, err := base64.StdEncoding.DecodeString(text); err == nil {
		return keyFromBytes(b)
	}
	if b, err := base64.RawStdEncoding.DecodeString(text); err == nil {
		return keyFromBytes(b)
	}
	return nil, fmt.Errorf("audit: host key is invalid")
}

func keyFromBytes(b []byte) (ed25519.PrivateKey, error) {
	switch len(b) {
	case ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(b), nil
	case ed25519.PrivateKeySize:
		return ed25519.PrivateKey(b), nil
	default:
		return nil, fmt.Errorf("audit: host key is invalid")
	}
}

// HasHostKeyCredential reports whether dir, the CREDENTIALS_DIRECTORY of a
// systemd service, holds a host key.
func HasHostKeyCredential(dir string) bool {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(dir, credHostKey))
	return err == nil
}
