package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cgi"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

func main() {
	mode := os.Getenv("HELPER_MODE")
	switch mode {
	case "webhook":
		runWebhook()
	case "loadgen":
		runLoadgen()
	case "gitserver":
		runGitServer()
	default:
		log.Fatalf("unknown HELPER_MODE=%q (want webhook|loadgen|gitserver)", mode)
	}
}

func runWebhook() {
	var mu sync.Mutex
	var events []json.RawMessage

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("/webhook", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		mu.Lock()
		events = append(events, append(json.RawMessage(nil), b...))
		mu.Unlock()
		log.Printf("webhook received: %s", string(b))
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/events", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		cp := append([]json.RawMessage(nil), events...)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(cp)
	})
	srv := &http.Server{Addr: ":8080", Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Println("webhook sink listening on :8080")
	log.Fatal(srv.ListenAndServe())
}

func runLoadgen() {
	target := os.Getenv("TARGET_URL")
	if target == "" {
		log.Fatal("TARGET_URL required")
	}
	client := &http.Client{Timeout: 2 * time.Second}
	log.Printf("loadgen hitting %s at ~10 RPS", target)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for range ticker.C {
		resp, err := client.Get(target)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}
}

func runGitServer() {
	workDir := "/tmp/gitwork"
	bareDir := "/tmp/gitserve/repo.git"
	_ = os.RemoveAll(workDir)
	_ = os.RemoveAll("/tmp/gitserve")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(bareDir), 0o755); err != nil {
		log.Fatal(err)
	}

	mustCmd := func(dir string, name string, args ...string) {
		cmd := exec.Command(name, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=flux-test",
			"GIT_AUTHOR_EMAIL=flux@test.local",
			"GIT_COMMITTER_NAME=flux-test",
			"GIT_COMMITTER_EMAIL=flux@test.local",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			log.Fatalf("cmd %s %v failed: %v\n%s", name, args, err, string(out))
		}
	}

	mustCmd("/tmp", "git", "init", "--bare", bareDir)
	mustCmd(workDir, "git", "init", "-b", "main")
	mustCmd(workDir, "git", "remote", "add", "origin", bareDir)

	var mu sync.Mutex
	commitMode := func(target, appMode string) {
		var subDir, ns, appName string
		if target == "argo" {
			subDir, ns, appName = "argocd", "bb-argocd", "argo-app"
		} else {
			subDir, ns, appName = "flux", "bb-flux", "flux-app"
		}
		if err := os.MkdirAll(filepath.Join(workDir, subDir), 0o755); err != nil {
			log.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		manifest := fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: %s
  namespace: %s
spec:
  replicas: 1
  selector:
    matchLabels:
      app: %s
  template:
    metadata:
      labels:
        app: %s
    spec:
      containers:
        - name: app
          image: sentinel-testapp:blackbox
          imagePullPolicy: Never
          env:
            - name: MODE
              value: "%s"
          ports:
            - containerPort: 8081
          readinessProbe:
            httpGet:
              path: /healthz
              port: 8081
            initialDelaySeconds: 1
            periodSeconds: 1
---
apiVersion: v1
kind: Service
metadata:
  name: %s
  namespace: %s
spec:
  selector:
    app: %s
  ports:
    - port: 8081
      targetPort: 8081
`, appName, ns, appName, appName, appMode, appName, ns, appName)
		if err := os.WriteFile(filepath.Join(workDir, subDir, "deployment.yaml"), []byte(manifest), 0o644); err != nil {
			log.Fatal(err)
		}
		mustCmd(workDir, "git", "add", filepath.Join(subDir, "deployment.yaml"))
		mustCmd(workDir, "git", "commit", "--allow-empty", "-m", "set "+appName+" MODE="+appMode)
		mustCmd(workDir, "git", "push", "origin", "main")
		mustCmd(bareDir, "git", "symbolic-ref", "HEAD", "refs/heads/main")
		mustCmd(bareDir, "git", "update-server-info")
		log.Printf("gitserver committed MODE=%s and updated server-info", appMode)
	}

	commitMode("flux", "healthy")
	commitMode("argo", "healthy")

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("/set-mode", func(w http.ResponseWriter, r *http.Request) {
		m := r.URL.Query().Get("mode")
		if m == "" {
			m = "crash"
		}
		target := r.URL.Query().Get("target")
		commitMode(target, m)
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, "committed mode=%s\n", m)
	})
	gitCGI := &cgi.Handler{
		Path: "/usr/libexec/git-core/git-http-backend",
		Env: []string{
			"GIT_PROJECT_ROOT=/tmp/gitserve",
			"GIT_HTTP_EXPORT_ALL=true",
		},
	}
	mux.Handle("/repo.git/", gitCGI)

	srv := &http.Server{Addr: ":8080", Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Println("gitserver listening on :8080")
	log.Fatal(srv.ListenAndServe())
}
