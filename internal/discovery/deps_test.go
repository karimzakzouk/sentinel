package discovery

import (
	"os"
	"path/filepath"
	"strings"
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
	if !strings.Contains(plan.Env["DATABASE_URL"], "127.0.0.1:5432/appdb") {
		t.Fatalf("expected DATABASE_URL from app service, got %+v", plan.Env)
	}
}


func TestDiscoverDependencies_RealMarketlyDeploymentManifestsAndCluster(t *testing.T) {
	// 1. checkout-api: valueFrom.secretKeyRef (CHECKOUT_DATABASE_URL -> marketly-db-credentials/checkout-url)
	checkoutDir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(checkoutDir, "k8s"), 0o755)
	_ = os.WriteFile(filepath.Join(checkoutDir, "k8s", "deployment.yaml"), []byte(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: checkout-api
  namespace: marketly
spec:
  template:
    spec:
      containers:
        - name: app
          image: ghcr.io/marketly-org/checkout-api:sha-c1a7098
          env:
            - name: CHECKOUT_DATABASE_URL
              valueFrom:
                secretKeyRef:
                  name: marketly-db-credentials
                  key: checkout-url
            - name: CHECKOUT_PAYMENTS_API_URL
              value: "http://payments-api.marketly.svc.cluster.local:8080"
`), 0o644)

	cluster := &ClusterDependencyContext{
		Namespace:    "marketly",
		WorkloadName: "checkout-api",
		Services: []ClusterServiceInfo{
			{Name: "postgres", Namespace: "marketly", Ports: []int{5432}, Image: "postgres:16-alpine"},
			{Name: "redis", Namespace: "marketly", Ports: []int{6379}, Image: "redis:7-alpine"},
		},
	}
	plan := DiscoverDependenciesWithCluster(checkoutDir, cluster)
	if len(plan.Services) != 1 || plan.Services[0].Name != "postgres" || plan.Services[0].Image != "postgres:16-alpine" {
		t.Fatalf("expected postgres:16-alpine sidecar for checkout-api, got %+v", plan.Services)
	}
	if got := plan.Env["CHECKOUT_DATABASE_URL"]; !strings.Contains(got, "127.0.0.1:5432/checkout") || !strings.Contains(got, "sslmode=disable") {
		t.Fatalf("expected sandbox CHECKOUT_DATABASE_URL for checkout db, got %q", got)
	}

	// 2. analytics-worker: literal POSTGRES_HOST + POSTGRES_DB + secretKeyRef REDIS_URL/POSTGRES_USER/POSTGRES_PASSWORD
	analyticsDir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(analyticsDir, "k8s"), 0o755)
	_ = os.WriteFile(filepath.Join(analyticsDir, "k8s", "deployment.yaml"), []byte(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: analytics-worker
  namespace: marketly
spec:
  template:
    spec:
      containers:
        - name: app
          env:
            - name: REDIS_URL
              valueFrom:
                secretKeyRef:
                  name: marketly-redis-credentials
                  key: url
            - name: POSTGRES_HOST
              value: "postgres.marketly.svc.cluster.local"
            - name: POSTGRES_USER
              valueFrom:
                secretKeyRef:
                  name: marketly-db-credentials
                  key: analytics-user
            - name: POSTGRES_PASSWORD
              valueFrom:
                secretKeyRef:
                  name: marketly-db-credentials
                  key: analytics-password
            - name: POSTGRES_DB
              value: "marketly_analytics"
`), 0o644)
	aPlan := DiscoverDependenciesWithCluster(analyticsDir, cluster)
	if len(aPlan.Services) != 2 {
		t.Fatalf("expected postgres + redis sidecars for analytics-worker, got %+v", aPlan.Services)
	}
	if aPlan.Env["POSTGRES_HOST"] != "127.0.0.1" || aPlan.Env["POSTGRES_DB"] != "marketly_analytics" || aPlan.Env["REDIS_URL"] != "redis://127.0.0.1:6379/0" {
		t.Fatalf("unexpected analytics-worker env: %+v", aPlan.Env)
	}

	// 3. host:port pair (postgres:5432, redis:6379)
	hpPlan := DiscoverDependencies(t.TempDir(), map[string]string{
		"DB_ADDR":    "postgres:5432",
		"CACHE_ADDR": "redis.marketly.svc.cluster.local:6379",
	})
	if len(hpPlan.Services) != 2 {
		t.Fatalf("expected postgres + redis from host:port pairs, got %+v", hpPlan.Services)
	}
}

func TestExtractDeterministicCandidates_CapturesCMakeBuildSteps(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, ".github", "workflows", "ci.yml"), []byte(`name: CI
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - name: Configure
        run: cmake -S . -B build -G Ninja -DCMAKE_BUILD_TYPE=Debug
      - name: Build
        run: cmake --build build --parallel "$(nproc)"
      - name: Test
        run: ctest --test-dir build --output-on-failure
`), 0o644)
	bundle, err := GatherEvidence(dir)
	if err != nil {
		t.Fatalf("GatherEvidence: %v", err)
	}
	cands := ExtractDeterministicCandidates(bundle)
	var ctestCand *RecipeCandidate
	for i := range cands {
		if strings.Contains(strings.Join(cands[i].TestCommand, " "), "ctest") {
			ctestCand = &cands[i]
			break
		}
	}
	if ctestCand == nil {
		t.Fatalf("expected ctest candidate, got %+v", cands)
	}
	var joined []string
	for _, s := range ctestCand.SetupCommands {
		joined = append(joined, strings.Join(s, " "))
	}
	allSetup := strings.Join(joined, " || ")
	if !strings.Contains(allSetup, "cmake -S . -B build") || !strings.Contains(allSetup, "cmake --build build") {
		t.Fatalf("expected cmake configure and build steps in SetupCommands, got %v", joined)
	}
}
