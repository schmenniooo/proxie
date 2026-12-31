package audit_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync"
	"testing"

	"github.com/schmenniooo/proxie/internal/audit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClientSendsAPITokenAndSignedBatch(t *testing.T) {
	var gotKey string
	var gotBatch audit.Batch
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("X-Audit-Backend-Api-Token")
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
	// batchStatus holds the statuses of the next batch requests, in order.
	batchStatus []int
	// rejectModel rejects every batch with an event of that model.
	rejectModel string
	// rejectGapsOf rejects every batch with a gap of that tenant.
	rejectGapsOf string
	// registerFailures rejects that many registrations. Until one is
	// accepted, batches and heartbeats are rejected as from an unknown key.
	registerFailures int
	unregistered     bool
	batchRequests    int
	server           *httptest.Server
	URL              *url.URL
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
	if r.URL.Path == "/v1/batches" {
		f.batchRequests++
	}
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
	if r.URL.Path == "/v1/keys" && f.registerFailures > 0 {
		f.registerFailures--
		http.Error(w, "try later", http.StatusServiceUnavailable)
		return
	}
	if r.URL.Path == "/v1/keys" {
		f.unregistered = false
	}
	if f.unregistered {
		http.Error(w, "unknown key", http.StatusBadRequest)
		return
	}
	if r.URL.Path == "/v1/batches" && len(f.batchStatus) > 0 {
		status := f.batchStatus[0]
		f.batchStatus = f.batchStatus[1:]
		http.Error(w, "rejected", status)
		return
	}
	switch r.URL.Path {
	case "/v1/batches":
		var b audit.Batch
		_ = json.Unmarshal(body, &b)
		if f.rejectModel != "" && slices.ContainsFunc(b.Events, func(ev audit.ProducerEvent) bool { return ev.Meta.Model == f.rejectModel }) {
			http.Error(w, "bad event", http.StatusBadRequest)
			return
		}
		if f.rejectGapsOf != "" && slices.ContainsFunc(b.Gaps, func(g audit.Gap) bool { return g.TenantID == f.rejectGapsOf }) {
			http.Error(w, "bad gap", http.StatusBadRequest)
			return
		}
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

func (f *fakeBackend) release() {
	f.mu.Lock()
	defer f.mu.Unlock()
	close(f.blockCh)
	f.blockCh = nil
}

func (f *fakeBackend) rejectBatches(statuses ...int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.batchStatus = statuses
}

func (f *fakeBackend) batchRequestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.batchRequests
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
