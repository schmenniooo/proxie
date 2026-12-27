package audit_test

import (
	"os"
	"path/filepath"
	"testing"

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
