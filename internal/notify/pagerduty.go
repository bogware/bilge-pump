package notify

import (
	"context"
	"strings"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
)

const pagerDutyEndpoint = "https://events.pagerduty.com/v2/enqueue"

// pagerDuty sends PagerDuty Events API v2 events. Failure events trigger an
// incident; the matching success event resolves it. Dedup keys:
//
//	bilge-pump-<policy>          backup runs (failure / partial / warning / success)
//	bilge-pump-<policy>-drill    restore drills
//	bilge-pump-<policy>-verify   verification
//	bilge-pump-<policy>-restore  restores
//
// so a successful drill never resolves an open backup incident.
type pagerDuty struct {
	base
	cfg      config.PagerDuty
	endpoint string
	key      lazyValue
}

func pagerDutyDedupKey(ev Event) string {
	p := ev.Policy
	if p == "" {
		p = "global"
	}
	k := "bilge-pump-" + p
	switch ev.Type {
	case EventDrillFailure, EventDrillSuccess:
		k += "-drill"
	case EventVerifyFailure:
		k += "-verify"
	case EventRestoreFailure, EventRestoreSuccess:
		k += "-restore"
	}
	return k
}

func (p *pagerDuty) severity(ev Event) string {
	s := ev.Severity
	if p.cfg.Severity != "" && isFailure(ev.Type) && ev.Type != EventWarning && ev.Type != EventPartial && ev.Type != EventSourceAlert {
		s = p.cfg.Severity
	}
	switch s {
	case "critical", "error", "warning", "info":
		return s
	}
	return severityFor(ev.Type)
}

func (p *pagerDuty) Send(ctx context.Context, ev Event) error {
	key, err := p.key.get(ctx, &p.base, p.cfg.RoutingKey)
	if err != nil {
		return &SendError{Notifier: p.name, Err: err}
	}
	action := "trigger"
	if !isFailure(ev.Type) {
		action = "resolve"
	}
	body := map[string]any{
		"routing_key":  key,
		"event_action": action,
		"dedup_key":    pagerDutyDedupKey(ev),
	}
	if action == "trigger" {
		details := map[string]any{"type": ev.Type, "summary": ev.Summary}
		for _, f := range ev.Facts {
			details[f.Name] = f.Value
		}
		if len(ev.Failures) > 0 {
			details["failures"] = strings.Join(truncate(ev.Failures, 25), "\n")
		}
		if ev.RunID != "" {
			details["run_id"] = ev.RunID
		}
		ts := ev.Time
		if ts.IsZero() {
			ts = time.Now()
		}
		body["payload"] = map[string]any{
			"summary":        clip(ev.Title+": "+ev.Summary, 1024),
			"source":         "bilge-pump",
			"severity":       p.severity(ev),
			"timestamp":      ts.UTC().Format(time.RFC3339),
			"component":      ev.Policy,
			"group":          "backup",
			"class":          ev.Type,
			"custom_details": details,
		}
		if ev.URL != "" {
			body["links"] = []any{map[string]any{"href": ev.URL, "text": "Open in bilge-pump"}}
		}
	}
	return p.postJSON(ctx, p.endpoint, body, nil)
}
