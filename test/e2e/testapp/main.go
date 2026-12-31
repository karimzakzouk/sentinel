package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
)

// sentinel-testapp is a minimal real workload used in kind E2E tests.
// Behavior is controlled via MODE env var:
//   - "healthy" (default): /healthz -> 200, /checkout -> 200
//   - "crash": exits immediately with code 1 (triggers CrashLoopBackOff)
//   - "http500": /healthz -> 200 (passes readiness!), /checkout -> 500 + logs panic
//   - "oom": allocates memory until OOMKilled by kernel cgroup limit
func main() {
	mode := os.Getenv("MODE")
	if mode == "" {
		mode = "healthy"
	}
	log.Printf("sentinel-testapp starting in MODE=%s", mode)

	switch mode {
	case "crash":
		log.Println("FATAL: simulated startup crash in bad release")
		os.Exit(1)
	case "oom":
		log.Println("allocating memory to trigger OOMKilled")
		var blocks [][]byte
		for {
			b := make([]byte, 8*1024*1024)
			for i := 0; i < len(b); i += 4096 {
				b[i] = 1
			}
			blocks = append(blocks, b)
		}
	}

	http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintln(w, "ok")
	})
	http.HandleFunc("/checkout", func(w http.ResponseWriter, _ *http.Request) {
		if mode == "http500" {
			log.Println("ERROR: panic: runtime error: invalid memory address or nil pointer dereference in checkout")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = fmt.Fprintln(w, "internal error")
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintln(w, "checkout ok")
	})

	log.Fatal(http.ListenAndServe(":8081", nil))
}
