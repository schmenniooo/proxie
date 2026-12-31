package audit

import "time"

const (
	// StatusUp means the audit path is sending events.
	StatusUp = "up"
	// StatusDegraded means the audit path is running but the backend or
	// the queue is unhealthy. Traffic still proceeds.
	StatusDegraded = "degraded"
	// StatusDisabled means audit emission is off.
	StatusDisabled = "disabled"
)

// StatusSnapshot is a point-in-time view of the emitter for readiness
// and metrics.
type StatusSnapshot struct {
	State         string
	QueueLength   int
	Sent          uint64
	Dropped       uint64
	Errors        uint64
	LastHeartbeat time.Time
}

// IsHealthy reports whether State is up.
func (s StatusSnapshot) IsHealthy() bool {
	return s.State == StatusUp
}

// IsDegraded reports whether State is degraded.
func (s StatusSnapshot) IsDegraded() bool {
	return s.State == StatusDegraded
}

// Emitter accepts events without blocking the request path. A full queue
// or a backend error is counted, not returned: audit fails open.
type Emitter interface {
	Emit(Event)
	Status() StatusSnapshot
}

// NopEmitter drops every event and reports audit as disabled.
type NopEmitter struct{}

// Emit discards e.
func (NopEmitter) Emit(Event) {}

// Status reports a disabled emitter with empty counters.
func (NopEmitter) Status() StatusSnapshot {
	return StatusSnapshot{State: StatusDisabled}
}
