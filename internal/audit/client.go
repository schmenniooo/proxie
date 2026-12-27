package audit

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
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
	ingestHeader  = "X-Audit-Ingest-Key"
)

// Client posts signed batches, heartbeats and key registration to the
// audit backend. The ingest key is sent as a header and never logged.
type Client struct {
	base    *url.URL
	ingest  string
	http    *http.Client
	timeout time.Duration
}

// NewClient builds an ingest client. backend is the audit backend base URL.
func NewClient(backend *url.URL, ingestKey string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &Client{
		base:    backend,
		ingest:  ingestKey,
		timeout: timeout,
		http:    &http.Client{Timeout: timeout},
	}
}

// Register publishes the host public key. token is an optional one-time
// registration token; the ingest key is always sent.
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
	req.Header.Set(ingestHeader, c.ingest)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("audit: backend returned %d", resp.StatusCode)
	}
	return nil
}
