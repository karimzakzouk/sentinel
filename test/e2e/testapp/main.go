package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"sync/atomic"
	"time"
)

var oomSink [][]byte
var reqTotal atomic.Int64

// sentinel-testapp is a minimal real workload used in kind E2E tests.
// Behavior is controlled via MODE (or APP_MODE) env var:
//   - "healthy" / "ok" (default): /healthz -> 200, / and /checkout -> 200
//   - "crash": exits immediately with code 1 (triggers CrashLoopBackOff)
//   - "http500": /healthz -> 200 (passes readiness!), / and /checkout -> 500 + logs panic
//   - "silent502": /healthz -> 200 (passes readiness!), / and /checkout and /pay -> 502 with ZERO logs
//   - "oom": allocates memory until OOMKilled by kernel cgroup limit
func main() {
	mode := os.Getenv("MODE")
	if mode == "" {
		mode = os.Getenv("APP_MODE")
	}
	if mode == "" {
		mode = "healthy"
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8081"
	}
	log.Printf("sentinel-testapp starting in MODE=%s port=%s", mode, port)

	switch mode {
	case "crash":
		log.Println("FATAL: simulated startup crash in bad release")
		os.Exit(1)
	case "oom":
		log.Println("allocating memory to trigger OOMKilled")
		for {
			b := make([]byte, 8*1024*1024)
			for i := 0; i < len(b); i += 4096 {
				b[i] = 1
			}
			oomSink = append(oomSink, b)
			time.Sleep(10 * time.Millisecond)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("/stats", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"requests_total":%d}`+"\n", reqTotal.Load())
	})
	handleWork := func(w http.ResponseWriter, _ *http.Request) {
		reqTotal.Add(1)
		if mode == "http500" {
			log.Println("ERROR: panic: runtime error: invalid memory address or nil pointer dereference in checkout")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = fmt.Fprintln(w, "internal error")
			return
		}
		if mode == "silent502" {
			// Intentionally write NO error logs — tests kernel-level eBPF silent-5xx detection.
			w.WriteHeader(http.StatusBadGateway)
			_, _ = fmt.Fprintln(w, "bad gateway")
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintln(w, "checkout ok")
	}
	mux.HandleFunc("/checkout", handleWork)
	mux.HandleFunc("/pay", handleWork)
	mux.HandleFunc("/", handleWork)

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Fatal(srv.ListenAndServe())
}
