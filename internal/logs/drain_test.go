package logs_test

import (
	"strings"
	"sync"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/logs"
)

func TestDrainTableDrivenAndConcurrency(t *testing.T) {
	d := logs.NewDrain(4, 0.5)
	cases := []struct {
		line    string
		wantErr bool
	}{
		{"2026-12-31T10:00:00Z INFO request 123 from 10.0.0.1 ok", false},
		{"2026-12-31T10:00:01Z INFO request 456 from 10.0.0.2 ok", false},
		{"panic: runtime error: invalid memory address or nil pointer dereference", true},
		{"FATAL exit code 137 OOM", true},
		{"", false},
	}
	var ids []string
	for _, tc := range cases {
		res := d.Add(tc.line)
		if res.IsError != tc.wantErr {
			t.Fatalf("line %q: got IsError=%v want %v", tc.line, res.IsError, tc.wantErr)
		}
		ids = append(ids, res.ID)
	}
	if ids[0] != ids[1] {
		t.Fatalf("expected similar INFO lines to share template ID: %s vs %s", ids[0], ids[1])
	}

	// Concurrent safety
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = d.Add("ERROR failed to connect to 10.0.1.9:5432 addr 0xdeadbeef")
			}
		}()
	}
	wg.Wait()
}

func TestExtractErrorSignature(t *testing.T) {
	if sig := logs.ExtractErrorSignature("info started\ninfo listening on :8080"); sig != "" {
		t.Fatalf("expected empty sig, got %q", sig)
	}
	sig := logs.ExtractErrorSignature("ok\nNullPointerException at Checkout.java:42\nmore")
	if !strings.Contains(sig, "NullPointerException") {
		t.Fatalf("unexpected sig: %q", sig)
	}
}

func FuzzDrainAdd(f *testing.F) {
	f.Add("2026-12-31T01:02:03Z ERROR nil pointer at 0x1234 ip 10.0.0.1")
	f.Add("")
	f.Add("a b c d e f g h i j k")
	d := logs.NewDrain(4, 0.5)
	f.Fuzz(func(_ *testing.T, line string) {
		_ = d.Add(line)
		_ = logs.ExtractErrorSignature(line)
	})
}
