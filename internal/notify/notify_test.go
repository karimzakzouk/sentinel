package notify_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/notify"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

func TestNotifiersSlackWebhookMultiAndError(t *testing.T) {
	var hits atomic.Int32
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer okSrv.Close()

	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer errSrv.Close()

	ev := notify.Event{Title: "Crash", Severity: core.SeverityCritical, IncidentID: "inc-1", State: core.IncidentOpen, PRURL: "https://gh/pr/1"}
	multi := notify.MultiNotifier{notify.NoopNotifier{}, notify.NewSlack(okSrv.URL), notify.NewWebhook(okSrv.URL)}
	if err := multi.Notify(context.Background(), ev); err != nil {
		t.Fatalf("multi notify: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 2 webhook hits, got %d", hits.Load())
	}
	if err := notify.NewSlack(errSrv.URL).Notify(context.Background(), ev); err == nil {
		t.Fatal("expected error on 500 slack webhook")
	}
	if err := notify.FromConfig(config.NotifyConfig{WebhookURL: okSrv.URL}).Notify(context.Background(), ev); err != nil {
		t.Fatalf("FromConfig notify: %v", err)
	}
}
