package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

type Event struct {
	Title      string              `json:"title"`
	Severity   core.SignalSeverity `json:"severity"`
	IncidentID string              `json:"incident_id"`
	EntityID   core.EntityID       `json:"entity_id"`
	State      core.IncidentState  `json:"state"`
	Summary    string              `json:"summary"`
	PRURL      string              `json:"pr_url,omitempty"`
}

type Notifier interface {
	Notify(ctx context.Context, ev Event) error
}

type NoopNotifier struct{}

func (NoopNotifier) Notify(context.Context, Event) error { return nil }

type SlackNotifier struct {
	webhookURL string
	client     *http.Client
}

func NewSlack(webhookURL string) *SlackNotifier {
	return &SlackNotifier{webhookURL: webhookURL, client: &http.Client{Timeout: 10 * time.Second}}
}

func (s *SlackNotifier) Notify(ctx context.Context, ev Event) error {
	if s.webhookURL == "" {
		return nil
	}
	text := fmt.Sprintf("*[%s]* %s (%s) — %s\n%s", ev.Severity, ev.IncidentID, ev.State, ev.Title, ev.Summary)
	if ev.PRURL != "" {
		text += "\nPR: " + ev.PRURL
	}
	b, _ := json.Marshal(map[string]string{"text": text})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.webhookURL, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("slack webhook HTTP %d", resp.StatusCode)
	}
	return nil
}

type WebhookNotifier struct {
	url    string
	client *http.Client
}

func NewWebhook(url string) *WebhookNotifier {
	return &WebhookNotifier{url: url, client: &http.Client{Timeout: 10 * time.Second}}
}

func (w *WebhookNotifier) Notify(ctx context.Context, ev Event) error {
	if w.url == "" {
		return nil
	}
	b, _ := json.Marshal(ev)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.url, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("webhook HTTP %d", resp.StatusCode)
	}
	return nil
}

type MultiNotifier []Notifier

func (m MultiNotifier) Notify(ctx context.Context, ev Event) error {
	var firstErr error
	for _, n := range m {
		if err := n.Notify(ctx, ev); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func FromConfig(cfg config.NotifyConfig) Notifier {
	var list MultiNotifier
	if cfg.SlackWebhookEnv != "" {
		if u := os.Getenv(cfg.SlackWebhookEnv); u != "" {
			list = append(list, NewSlack(u))
		}
	}
	if cfg.WebhookURL != "" {
		list = append(list, NewWebhook(cfg.WebhookURL))
	}
	if len(list) == 0 {
		return NoopNotifier{}
	}
	return list
}
