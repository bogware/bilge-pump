package notify

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
)

// slack posts Block Kit messages to an incoming webhook.
type slack struct {
	base
	url config.SecretRef
	u   lazyValue
}

func emoji(t string) string {
	switch t {
	case EventSuccess, EventDrillSuccess, EventRestoreSuccess:
		return ":white_check_mark:"
	case EventPartial, EventWarning, EventSourceAlert:
		return ":warning:"
	default:
		return ":rotating_light:"
	}
}

func (s *slack) Send(ctx context.Context, ev Event) error {
	u, err := s.u.get(ctx, &s.base, s.url)
	if err != nil {
		return &SendError{Notifier: s.name, Err: err}
	}
	return s.postJSON(ctx, u, slackPayload(ev), nil)
}

func slackPayload(ev Event) map[string]any {
	blocks := []any{
		map[string]any{"type": "header", "text": map[string]any{"type": "plain_text", "text": clip(ev.Title, 150), "emoji": true}},
		map[string]any{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": clip(emoji(ev.Type)+" "+ev.Summary, 2900)}},
	}
	if len(ev.Facts) > 0 {
		var fields []any
		for i, f := range ev.Facts {
			if i == 10 { // Slack limit per section
				break
			}
			fields = append(fields, map[string]any{"type": "mrkdwn", "text": clip("*"+f.Name+"*\n"+f.Value, 1900)})
		}
		blocks = append(blocks, map[string]any{"type": "section", "fields": fields})
	}
	if len(ev.Failures) > 0 {
		lines := truncate(ev.Failures, 10)
		txt := "*" + ev.FailuresTitle() + "*\n• " + strings.Join(lines, "\n• ")
		blocks = append(blocks, map[string]any{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": clip(txt, 2900)}})
	}
	ctxElems := []any{map[string]any{"type": "mrkdwn", "text": fmt.Sprintf("bilge-pump • %s • %s", ev.Type, ev.Time.UTC().Format(time.RFC3339))}}
	blocks = append(blocks, map[string]any{"type": "context", "elements": ctxElems})
	if ev.URL != "" {
		blocks = append(blocks, map[string]any{"type": "actions", "elements": []any{
			map[string]any{"type": "button", "text": map[string]any{"type": "plain_text", "text": "Open in bilge-pump"}, "url": ev.URL},
		}})
	}
	return map[string]any{"text": ev.Title + ": " + ev.Summary, "blocks": blocks}
}

// teams posts an Adaptive Card compatible with Teams Workflows (Power
// Automate) webhooks and legacy incoming webhooks.
type teams struct {
	base
	url config.SecretRef
	u   lazyValue
}

func (t *teams) Send(ctx context.Context, ev Event) error {
	u, err := t.u.get(ctx, &t.base, t.url)
	if err != nil {
		return &SendError{Notifier: t.name, Err: err}
	}
	return t.postJSON(ctx, u, teamsPayload(ev), nil)
}

func teamsPayload(ev Event) map[string]any {
	color := "Good"
	switch {
	case ev.Type == EventPartial || ev.Type == EventWarning || ev.Type == EventSourceAlert:
		color = "Warning"
	case isFailure(ev.Type):
		color = "Attention"
	}
	body := []any{
		map[string]any{"type": "TextBlock", "text": ev.Title, "weight": "Bolder", "size": "Medium", "color": color, "wrap": true},
		map[string]any{"type": "TextBlock", "text": ev.Summary, "wrap": true},
	}
	if len(ev.Facts) > 0 {
		facts := make([]any, 0, len(ev.Facts))
		for _, f := range ev.Facts {
			facts = append(facts, map[string]any{"title": f.Name, "value": f.Value})
		}
		body = append(body, map[string]any{"type": "FactSet", "facts": facts})
	}
	if len(ev.Failures) > 0 {
		body = append(body, map[string]any{"type": "TextBlock", "text": ev.FailuresTitle(), "weight": "Bolder", "wrap": true})
		body = append(body, map[string]any{"type": "TextBlock", "text": "- " + strings.Join(truncate(ev.Failures, 15), "\n- "), "wrap": true})
	}
	body = append(body, map[string]any{"type": "TextBlock", "text": fmt.Sprintf("bilge-pump · %s · %s", ev.Type, ev.Time.UTC().Format(time.RFC3339)), "isSubtle": true, "size": "Small", "wrap": true})
	card := map[string]any{
		"$schema": "http://adaptivecards.io/schemas/adaptive-card.json",
		"type":    "AdaptiveCard",
		"version": "1.4",
		"body":    body,
	}
	if ev.URL != "" {
		card["actions"] = []any{map[string]any{"type": "Action.OpenUrl", "title": "Open in bilge-pump", "url": ev.URL}}
	}
	return map[string]any{
		"type": "message",
		"attachments": []any{map[string]any{
			"contentType": "application/vnd.microsoft.card.adaptive",
			"contentUrl":  nil,
			"content":     card,
		}},
	}
}
