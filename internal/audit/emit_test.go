package audit_test

import (
	"testing"
	"time"

	"github.com/schmenniooo/proxie/internal/audit"
	"github.com/stretchr/testify/assert"
)

func TestNopEmitterAcceptsEventsAndReportsDisabled(t *testing.T) {
	var em audit.Emitter = audit.NopEmitter{}
	em.Emit(audit.NewEvent(audit.Fields{TenantID: "acme", AgentID: "acme"}))

	st := em.Status()
	assert.Equal(t, audit.StatusDisabled, st.State)
	assert.Zero(t, st.QueueLength)
	assert.Zero(t, st.Sent)
	assert.Zero(t, st.Dropped)
	assert.Zero(t, st.Errors)
	assert.True(t, st.LastHeartbeat.IsZero())
	assert.False(t, st.IsHealthy())
	assert.False(t, st.IsDegraded())
}

func TestStatusSnapshotHealthyAndDegraded(t *testing.T) {
	up := audit.StatusSnapshot{State: audit.StatusUp, QueueLength: 2, Sent: 9, LastHeartbeat: time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)}
	assert.True(t, up.IsHealthy())
	assert.False(t, up.IsDegraded())

	down := audit.StatusSnapshot{State: audit.StatusDegraded, Dropped: 1, Errors: 3}
	assert.False(t, down.IsHealthy())
	assert.True(t, down.IsDegraded())
}
