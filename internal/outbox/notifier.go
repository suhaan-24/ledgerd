package outbox

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
)

// LogNotifier "delivers" by writing a structured log line. It is the default
// when WEBHOOK_URL is not set.
type LogNotifier struct{ Log *slog.Logger }

func (n LogNotifier) Notify(ctx context.Context, e Event) error {
	n.Log.InfoContext(ctx, "notification delivered", "event_id", e.ID, "event_type", e.Type,
		"attempt", e.Attempts, "payload", json.RawMessage(e.Payload))
	return nil
}

// WebhookNotifier POSTs the event payload to a URL. Any 2xx is success;
// anything else (or a network error) is retried with backoff.
type WebhookNotifier struct {
	URL    string
	Client *http.Client
}

func (n WebhookNotifier) Notify(ctx context.Context, e Event) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.URL, bytes.NewReader(e.Payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	// Lets the receiver deduplicate without parsing the body.
	req.Header.Set("X-Event-ID", e.ID.String())
	req.Header.Set("X-Event-Type", e.Type)

	resp, err := n.Client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	// Drain (bounded) so the keep-alive connection can be reused.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return statusError(resp.StatusCode)
	}
	return nil
}
