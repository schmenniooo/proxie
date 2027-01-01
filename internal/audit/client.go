package audit

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	pathRegister  = "/v1/keys"
	pathBatches   = "/v1/batches"
	pathHeartbeat = "/v1/heartbeats"
	tokenHeader   = "X-Audit-Backend-Api-Token"
)

// errRejected marks an answer that refuses the content of a request, so
// sending the same bytes again cannot succeed.
var errRejected = errors.New("audit: backend rejected the request")

// errDuplicate marks an answer saying the backend already has the content, for
// example because the answer to an earlier attempt was lost.
var errDuplicate = errors.New("audit: backend already has the content")

// ErrUnauthorized marks an answer saying the backend does not accept the host
// key or the API token.
var ErrUnauthorized = errors.New("audit: backend did not authorize the request")

// Client posts signed batches, heartbeats and key registration to the
// audit backend. The backend API token is sent as a header and never logged.
type Client struct {
	base     *url.URL
	apiToken string
	http     *http.Client
	timeout  time.Duration
}

// NewClient builds an ingest client. backend is the audit backend base URL.
func NewClient(backend *url.URL, apiToken string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &Client{
		base:     backend,
		apiToken: apiToken,
		timeout:  timeout,
		http: &http.Client{
			Timeout: timeout,
			// A redirect is a failed send. Following it would drop the body
			// and pass the API token on to another host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Register publishes the host public key. token is an optional one-time
// registration token; the backend API token is always sent.
func (c *Client) Register(ctx context.Context, signer *Signer, token string) error {
	body := map[string]any{
		"key_id":     signer.KeyID(),
		"public_key": base64.StdEncoding.EncodeToString(signer.PublicKey()),
		"alg":        "ed25519",
	}
	if token != "" {
		body["register_token"] = token
	}
	raw, err := CanonicalJSON(body)
	if err != nil {
		return err
	}
	sig := signer.Sign(DomainRegister, raw)
	body["host_sig"] = sig
	return c.post(ctx, pathRegister, body)
}

// SendBatch posts one signed batch.
func (c *Client) SendBatch(ctx context.Context, batch Batch) error {
	return c.post(ctx, pathBatches, batch)
}

// SendHeartbeat posts one signed heartbeat.
func (c *Client) SendHeartbeat(ctx context.Context, hb Heartbeat) error {
	return c.post(ctx, pathHeartbeat, hb)
}

// post sends payload as JSON to path below the backend URL. A 2xx answer is
// success. The error wraps errRejected when a retry cannot help, errDuplicate or
// ErrUnauthorized.
func (c *Client) post(ctx context.Context, path string, payload any) error {
	if c == nil || c.base == nil {
		return fmt.Errorf("audit: backend URL is unset")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	u := *c.base
	u.Path = strings.TrimRight(c.base.Path, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(tokenHeader, c.apiToken)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	switch code := resp.StatusCode; code {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return fmt.Errorf("%w: status %d", errRejected, code)
	case http.StatusConflict:
		return errDuplicate
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("%w: status %d", ErrUnauthorized, code)
	default:
		// Everything else can recover without a change to the batch: 5xx and
		// 429 pass, and a redirect or 404 points at a URL an operator can
		// correct.
		if code < 200 || code >= 300 {
			return fmt.Errorf("audit: backend returned %d", code)
		}
		return nil
	}
}
