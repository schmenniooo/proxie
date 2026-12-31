package audit_test

import (
	"crypto/ed25519"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/schmenniooo/proxie/internal/audit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadHostKeyFromEnvHexSeed(t *testing.T) {
	key, err := audit.LoadHostKey("", testSeedHex)
	require.NoError(t, err)
	assert.Len(t, key, ed25519.PrivateKeySize)
}

func TestLoadHostKeyFromFile0600(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "host.key")
	require.NoError(t, os.WriteFile(path, []byte(testSeedHex+"\n"), 0o600))

	key, err := audit.LoadHostKey(path, "")
	require.NoError(t, err)
	assert.Len(t, key, ed25519.PrivateKeySize)
}

func TestLoadHostKeyRejectsWorldReadableFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "host.key")
	require.NoError(t, os.WriteFile(path, []byte(testSeedHex), 0o644))

	_, err := audit.LoadHostKey(path, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "0600")
	assert.NotContains(t, err.Error(), testSeedHex)
}

func TestLoadHostKeyErrorHidesMaterial(t *testing.T) {
	_, err := audit.LoadHostKey("", "not-a-valid-host-key-secret")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "not-a-valid-host-key-secret")
}

func TestLoadHostKeyPrefersFileOverEnv(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "host.key")
	require.NoError(t, os.WriteFile(path, []byte(testSeedHex), 0o600))

	fromFile, err := audit.LoadHostKey(path, "00")
	require.NoError(t, err)
	seed, err := hex.DecodeString(testSeedHex)
	require.NoError(t, err)
	assert.Equal(t, ed25519.NewKeyFromSeed(seed), fromFile)
}

func TestLoadHostKeyFromSystemdCredential(t *testing.T) {
	// systemd grants a service user access through an ACL, which shows up
	// as group read permission.
	for mode, ok := range map[os.FileMode]bool{0o400: true, 0o440: true, 0o460: false, 0o444: false} {
		t.Run(mode.String(), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "audit-host-key")
			require.NoError(t, os.WriteFile(path, []byte(testSeedHex), 0o600))
			require.NoError(t, os.Chmod(path, mode))
			t.Setenv("CREDENTIALS_DIRECTORY", dir)

			key, err := audit.LoadHostKey("", "")
			if !ok {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Len(t, key, ed25519.PrivateKeySize)
		})
	}
}
