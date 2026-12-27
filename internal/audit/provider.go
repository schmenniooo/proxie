package audit

import (
	"net"
	"strings"
)

const (
	// ProviderOpenAI is the OpenAI provider name.
	ProviderOpenAI = "openai"
	// ProviderAnthropic is the Anthropic provider name.
	ProviderAnthropic = "anthropic"
)

// Provider names the LLM provider of a request. Detection starts with
// Anthropic and OpenAI: the path prefix wins, then the destination host.
// Any other path or host, including later providers, yields an empty
// string.
func Provider(path, destHost string) string {
	path = PathWithoutQuery(path)
	switch {
	case hasPathPrefix(path, "/v1/openai"):
		return ProviderOpenAI
	case hasPathPrefix(path, "/v1/anthropic"):
		return ProviderAnthropic
	}
	switch hostOnly(destHost) {
	case "api.openai.com":
		return ProviderOpenAI
	case "api.anthropic.com":
		return ProviderAnthropic
	}
	return ""
}

func hasPathPrefix(path, prefix string) bool {
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

func hostOnly(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return ""
	}
	name, _, err := net.SplitHostPort(host)
	if err != nil {
		return host
	}
	return name
}
