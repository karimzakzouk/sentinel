package discovery

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDiscoverDependencies_GitHubActionsAndK8sURI(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755); err != nil {
		t.Fatal(err)
	}
	gha := `
jobs:
  test:
    services:
      postgres:
        image: postgres:16-alpine
        env:
          POSTGRES_USER: marketly
          POSTGRES_PASSWORD: secret
          POSTGRES_DB: payments
        ports:
          - 5432:5432
    env:
      PAYMENTS_DATABASE_URL: postgresql://marketly:secret@postgres:5432/payments
    steps:
      - run: go test ./...
`
	if err := os.WriteFile(filepath.Join(dir, ".github", "workflows", "ci.yml"), []byte(gha), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "k8s"), 0o755); err != nil {
		t.Fatal(err)
	}
	k8s := `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: payments-api
spec:
  template:
    spec:
      containers:
        - name: payments-api
          env:
            - name: REDIS_URL
              value: redis://redis.marketly.svc.cluster.local:6379/0
`
	if err := os.WriteFile(filepath.Join(dir, "k8s", "deployment.yaml"), []byte(k8s), 0o644); err != nil {
		t.Fatal(err)
	}

	plan := DiscoverDependencies(dir, map[string]string{
		"EXTRA_DB_URL": "postgresql://marketly:secret@payments-db.marketly.svc:5432/payments",
	})
	if len(plan.Services) != 2 {
		t.Fatalf("expected 2 services (postgres, redis), got %d: %+v", len(plan.Services), plan.Services)
	}
	var pgFound, redisFound bool
	for _, s := range plan.Services {
		if s.Name == "postgres" {
			pgFound = true
			if s.Env["POSTGRES_DB"] != "payments" {
				t.Fatalf("expected POSTGRES_DB=payments, got %+v", s.Env)
			}
			hasAlias := false
			for _, a := range s.HostAliases {
				if a == "payments-db" {
					hasAlias = true
				}
			}
			if !hasAlias {
				t.Fatalf("expected payments-db host alias merged onto postgres, got %+v", s.HostAliases)
			}
		}
		if s.Name == "redis" {
			redisFound = true
		}
	}
	if !pgFound || !redisFound {
		t.Fatalf("missing expected services: pg=%v redis=%v", pgFound, redisFound)
	}
}

func TestDiscoverDependencies_DockerCompose(t *testing.T) {
	dir := t.TempDir()
	compose := `
services:
  app:
    build: .
    environment:
      - DATABASE_URL=postgres://app:pw@db:5432/appdb
  db:
    image: postgres:15
    environment:
      POSTGRES_USER: app
      POSTGRES_PASSWORD: pw
      POSTGRES_DB: appdb
    ports:
      - "5432:5432"
`
	if err := os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}
	plan := DiscoverDependencies(dir, nil)
	if len(plan.Services) != 1 || plan.Services[0].Name != "db" || plan.Services[0].Image != "postgres:15" {
		t.Fatalf("unexpected compose services: %+v", plan.Services)
	}
	if plan.Env["DATABASE_URL"] != "postgres://app:pw@db:5432/appdb" {
		t.Fatalf("expected DATABASE_URL from app service, got %+v", plan.Env)
	}
}
