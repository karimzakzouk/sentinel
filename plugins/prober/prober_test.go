package prober_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/plugins/prober"
)

func TestProberHTTPAndTCP(t *testing.T) {
	ctx := context.Background()
	p := prober.New(2 * time.Second)
	ent := core.Entity{ID: "k8s://prod/service/app"}

	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer okSrv.Close()
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }))
	defer failSrv.Close()

	if res, err := p.RunCheck(ctx, ent, map[string]any{"url": okSrv.URL}); err != nil || !res.Passed {
		t.Fatalf("expected HTTP 200 pass: %+v err=%v", res, err)
	}
	if res, err := p.RunCheck(ctx, ent, map[string]any{"url": failSrv.URL}); err != nil || res.Passed {
		t.Fatalf("expected HTTP 500 fail: %+v err=%v", res, err)
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lis.Close() }()
	go func() {
		if c, aErr := lis.Accept(); aErr == nil {
			_ = c.Close()
		}
	}()
	if res, err := p.RunCheck(ctx, ent, map[string]any{"tcp_addr": lis.Addr().String()}); err != nil || !res.Passed {
		t.Fatalf("expected TCP pass: %+v err=%v", res, err)
	}
	if res, err := p.RunCheck(ctx, ent, map[string]any{}); err != nil || res.Passed {
		t.Fatalf("expected missing param fail: %+v err=%v", res, err)
	}
}
