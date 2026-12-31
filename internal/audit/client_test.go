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

func TestClientDoesNotFollowRedirects(t *testing.T) {
	followed := false
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed = true }))
	t.Cleanup(target.Close)
	srv := httptest.NewServer(http.RedirectHandler(target.URL, http.StatusMovedPermanently))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)

	require.Error(t, audit.NewClient(u, "token", 0).SendBatch(t.Context(), audit.Batch{}))
	assert.False(t, followed, "the target would receive the API token")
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
	// unregisteredStatus answers requests signed with an unknown key.
	unregisteredStatus int
	// failGaps answers gap reports with a server error.
	failGaps bool
	// maxGaps rejects a report with more gaps as too large, when set.
	maxGaps int
	// loseAnswers stores that many batches but answers with a server error.
	// Events that are already stored are then a conflict.
	loseAnswers int
	// hang leaves the next request unanswered.
	hang          bool
	batchRequests int
	server        *httptest.Server
	URL           *url.URL
}

func newFakeBackend(t *testing.T) *fakeBackend {
	t.Helper()
	fb := &fakeBackend{unregisteredStatus: http.StatusBadRequest}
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
	fail, hang := f.fail, f.hang
	f.hang = false
	f.mu.Unlock()
	if hang {
		_, _ = io.Copy(io.Discard, r.Body) // lets the server notice the client leaving
		<-r.Context().Done()
		return
	}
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
		http.Error(w, "unknown key", f.unregisteredStatus)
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
		if b.Events == nil || b.Gaps == nil || b.Ranges == nil {
			http.Error(w, "lists must be arrays", http.StatusUnprocessableEntity)
			return
		}
		if len(b.Gaps) > 0 && f.failGaps {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		if f.maxGaps > 0 && len(b.Gaps) > f.maxGaps {
			http.Error(w, "too large", http.StatusRequestEntityTooLarge)
			return
		}
		if slices.ContainsFunc(b.Events, f.storedLocked) {
			http.Error(w, "duplicate", http.StatusConflict)
			return
		}
		if f.rejectModel != "" && slices.ContainsFunc(b.Events, func(ev audit.ProducerEvent) bool { return ev.Meta.Model == f.rejectModel }) {
			http.Error(w, "bad event", http.StatusBadRequest)
			return
		}
		if f.rejectGapsOf != "" && slices.ContainsFunc(b.Gaps, func(g audit.Gap) bool { return g.TenantID == f.rejectGapsOf }) {
			http.Error(w, "bad gap", http.StatusBadRequest)
			return
		}
		f.batches = append(f.batches, b)
		if f.loseAnswers > 0 {
			f.loseAnswers--
			http.Error(w, "answer lost", http.StatusGatewayTimeout)
			return
		}
	case "/v1/heartbeats":
		var h audit.Heartbeat
		_ = json.Unmarshal(body, &h)
		f.beats = append(f.beats, h)
	}
	w.WriteHeader(http.StatusNoContent)
}

// storedLocked reports whether the backend has ev already. The caller holds f.mu.
func (f *fakeBackend) storedLocked(ev audit.ProducerEvent) bool {
	return slices.ContainsFunc(f.batches, func(b audit.Batch) bool {
		return slices.ContainsFunc(b.Events, func(have audit.ProducerEvent) bool { return have.EventID == ev.EventID })
	})
}

// set changes the behavior of the running backend.
func (f *fakeBackend) set(change func(*fakeBackend)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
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
