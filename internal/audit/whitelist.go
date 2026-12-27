package audit

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
)

const (
	// ErrorTimeout is the error class of an upstream timeout.
	ErrorTimeout = "timeout"
	// ErrorUnreachable is the error class of an upstream that could not
	// be reached.
	ErrorUnreachable = "upstream_unreachable"
)

// ModelFromBody returns the top-level JSON "model" string of a buffered
// request body. A missing, unreadable or non-string model, or an oversize
// body that was not buffered, yields an empty string and no error.
func ModelFromBody(body []byte, oversize bool) string {
	if oversize || len(body) == 0 {
		return ""
	}
	var payload struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return ""
	}
	return payload.Model
}

// PathWithoutQuery returns path with any query string removed.
func PathWithoutQuery(path string) string {
	if i := strings.IndexByte(path, '?'); i >= 0 {
		return path[:i]
	}
	return path
}

// DestHost returns the host of u, including a port when the URL has one.
// User info and the query are left out. A nil URL yields an empty host.
func DestHost(u *url.URL) string {
	if u == nil {
		return ""
	}
	return u.Host
}

// ErrorClass maps an upstream error to a whitelist class. A nil error
// yields an empty class. A deadline is timeout; every other error is
// upstream_unreachable.
func ErrorClass(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ErrorTimeout
	}
	return ErrorUnreachable
}
