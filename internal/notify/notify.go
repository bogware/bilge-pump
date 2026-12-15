// Package notify delivers run events to Slack, Microsoft Teams, email,
// generic webhooks and PagerDuty.
package notify

import (
	"context"
	"time"
)

// Event types (mirrors config.Events).
const (
	EventSuccess        = "success"
	EventFailure        = "failure"
	EventPartial        = "partial"
	EventWarning        = "warning"
	EventDrillSuccess   = "drill-success"
	EventDrillFailure   = "drill-failure"
	EventVerifyFailure  = "verify-failure"
	EventRestoreSuccess = "restore-success"
	EventRestoreFailure = "restore-failure"
	// EventSourceAlert reports changes in a source that can mean damage or
	// tampering: rewritten history, deleted tags, missing repositories.
	EventSourceAlert = "source-alert"
)

// Event is a notification payload. It must never contain secrets.
type Event struct {
	Type    string    `json:"type"`
	Time    time.Time `json:"time"`
	Policy  string    `json:"policy,omitempty"`
	RunID   string    `json:"runId,omitempty"`
	Title   string    `json:"title"`
	Summary string    `json:"summary"`
	// Facts are key/value pairs rendered as a table (units, bytes, duration...).
	Facts []Fact `json:"facts,omitempty"`
	// Failures lists failed units / checks, or the changes of a source
	// alert (truncated by notifiers as needed).
	Failures []string `json:"failures,omitempty"`
	// URL links to the run in the web console, when available.
	URL string `json:"url,omitempty"`
	// Severity: critical | error | warning | info
	Severity string `json:"severity"`
}

// FailuresTitle is the heading for Failures.
func (e Event) FailuresTitle() string {
	if e.Type == EventSourceAlert {
		return "Changes"
	}
	return "Failures"
}

// Fact is a labelled value.
type Fact struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Notifier sends events to one configured target.
type Notifier interface {
	Name() string
	Type() string
	// Wants reports whether the notifier is subscribed to the event type.
	Wants(eventType string) bool
	Send(ctx context.Context, ev Event) error
}
