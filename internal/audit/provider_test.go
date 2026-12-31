package audit_test

import (
	"testing"

	"github.com/schmenniooo/proxie/internal/audit"
	"github.com/stretchr/testify/assert"
)

func TestProviderFromPathPrefix(t *testing.T) {
	assert.Equal(t, audit.ProviderOpenAI, audit.Provider("/v1/openai/v1/chat/completions", "ollama:11434"))
	assert.Equal(t, audit.ProviderOpenAI, audit.Provider("/v1/openai", ""))
	assert.Equal(t, audit.ProviderAnthropic, audit.Provider("/v1/anthropic/v1/messages", "localhost"))
	assert.Equal(t, audit.ProviderAnthropic, audit.Provider("/v1/anthropic", ""))
}

func TestProviderFromDestinationHost(t *testing.T) {
	assert.Equal(t, audit.ProviderOpenAI, audit.Provider("/v1/upstream/v1/chat/completions", "api.openai.com"))
	assert.Equal(t, audit.ProviderOpenAI, audit.Provider("/v1/chat/completions", "api.openai.com:443"))
	assert.Equal(t, audit.ProviderAnthropic, audit.Provider("/v1/upstream/v1/messages", "api.anthropic.com"))
}

func TestProviderUnknownOrLaterProvidersAreEmpty(t *testing.T) {
	assert.Empty(t, audit.Provider("/v1/gemini/v1beta/models/gemini:generateContent", "generativelanguage.googleapis.com"))
	assert.Empty(t, audit.Provider("/v1/upstream/v1/chat/completions", "ollama:11434"))
	assert.Empty(t, audit.Provider("/v1/openai-proxy/v1", "example.com"))
	assert.Empty(t, audit.Provider("", ""))
}
