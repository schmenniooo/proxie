package audit_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"github.com/schmenniooo/proxie/internal/audit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClientSendsIngestKeyAndSignedBatch(t *testing.T) {
	var gotKey string
	var gotBatch audit.Batch
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("X-Audit-Ingest-Key")
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/v1/batches" {
			assert.NoError(t, json.Unmarshal(body, &gotBatch))
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	client := audit.NewClient(u, "ingest-secret", 0)
	signer := testSigner(t)
	batch := audit.Batch{KeyID: signer.KeyID(), ProducerHash: "abc", HostSig: "sig"}
	require.NoError(t, client.SendBatch(t.Context(), batch))

	assert.Equal(t, "ingest-secret", gotKey)
	assert.Equal(t, "abc", gotBatch.ProducerHash)
}

func TestClientRegisterPostsPublicKey(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/keys", r.URL.Path)
		raw, _ := io.ReadAll(r.Body)
		assert.NoError(t, json.Unmarshal(raw, &body))
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	require.NoError(t, audit.NewClient(u, "ingest-secret", 0).Register(t.Context(), testSigner(t), "one-time"))
	assert.Equal(t, "ed25519", body["alg"])
	assert.NotEmpty(t, body["public_key"])
	assert.Equal(t, "one-time", body["register_token"])
}

// fakeBackend is a controllable audit ingest used by emitter tests.
type fakeBackend struct {
	mu      sync.Mutex
	batches []audit.Batch
	beats   []audit.Heartbeat
	blockCh chan struct{}
	fail    bool
	server  *httptest.Server
	URL     *url.URL
}

func newFakeBackend(t *testing.T) *fakeBackend {
	t.Helper()
	fb := &fakeBackend{}
	fb.server = httptest.NewServer(http.HandlerFunc(fb.serve))
	t.Cleanup(fb.server.Close)
	u, err := url.Parse(fb.server.URL)
	require.NoError(t, err)
	fb.URL = u
	return fb
}

func (f *fakeBackend) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	block := f.blockCh
	fail := f.fail
	f.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-r.Context().Done():
			return
		}
	}
	if fail {
		http.Error(w, "down", http.StatusBadGateway)
		return
	}
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/v1/batches":
		var b audit.Batch
		_ = json.Unmarshal(body, &b)
		f.batches = append(f.batches, b)
	case "/v1/heartbeats":
		var h audit.Heartbeat
		_ = json.Unmarshal(body, &h)
		f.beats = append(f.beats, h)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeBackend) block() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blockCh = make(chan struct{})
}

func (f *fakeBackend) setFail(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = v
}

func (f *fakeBackend) snapshot() ([]audit.Batch, []audit.Heartbeat) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b := append([]audit.Batch(nil), f.batches...)
	h := append([]audit.Heartbeat(nil), f.beats...)
	return b, h
}
