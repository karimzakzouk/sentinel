package discovery

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeriveReplayRecipe_RealMarketlyDockerfilesAndDeployments(t *testing.T) {
	cases := []struct {
		name            string
		dockerfile      string
		deploymentYAML  string
		wantStartSubstr string
		wantBuildSubstr string
		wantPort        int
		wantHealth      string
		wantEnvKey      string
	}{
		{
			name:            "checkout-api",
			dockerfile:      "# Build stage\nFROM python:3.12-slim AS builder\n\nWORKDIR /app\n\nRUN pip install --no-cache-dir uv\n\nCOPY pyproject.toml requirements.txt ./\nRUN uv pip install --system --no-cache -r requirements.txt\n\nCOPY app/ ./app/\n\n# Runtime stage\nFROM python:3.12-slim AS runtime\n\nWORKDIR /app\n\nRUN groupadd -r app && useradd -r -g app app\n\nCOPY --from=builder /usr/local/lib/python3.12/site-packages /usr/local/lib/python3.12/site-packages\nCOPY --from=builder /usr/local/bin /usr/local/bin\nCOPY --from=builder /app/app ./app\n\nUSER app\n\nEXPOSE 8080\n\nHEALTHCHECK --interval=10s --timeout=3s --start-period=5s --retries=3 \\\n    CMD python -c \"import httpx; httpx.get('http://localhost:8080/health').raise_for_status()\" || exit 1\n\nCMD [\"uvicorn\", \"app.main:app\", \"--host\", \"0.0.0.0\", \"--port\", \"8080\", \"--workers\", \"2\"]\n",
			deploymentYAML:  "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: checkout-api\n  namespace: marketly\n  labels:\n    app: checkout-api\n    tier: api\n  annotations:\n    sentinel.io/repo: \"marketly-org/checkout-api\"\n    sentinel.io/branch: \"main\"\n    sentinel.io/auto-merge: \"true\"\nspec:\n  replicas: 3\n  selector:\n    matchLabels:\n      app: checkout-api\n  strategy:\n    type: RollingUpdate\n    rollingUpdate:\n      maxSurge: 1\n      maxUnavailable: 0\n  template:\n    metadata:\n      labels:\n        app: checkout-api\n        tier: api\n    spec:\n      containers:\n        - name: app\n          image: ghcr.io/marketly-org/checkout-api:sha-c1a7098\n          ports:\n            - containerPort: 8080\n          env:\n            - name: CHECKOUT_DATABASE_URL\n              valueFrom:\n                secretKeyRef:\n                  name: marketly-db-credentials\n                  key: checkout-url\n            - name: CHECKOUT_PAYMENTS_API_URL\n              value: \"http://payments-api.marketly.svc.cluster.local:8080\"\n            - name: CHECKOUT_INVENTORY_API_URL\n              value: \"http://inventory-api.marketly.svc.cluster.local:8080\"\n            - name: CHECKOUT_SHIPPING_API_URL\n              value: \"http://shipping-api.marketly.svc.cluster.local:8080\"\n            - name: CHECKOUT_LOG_LEVEL\n              value: \"info\"\n          resources:\n            requests:\n              cpu: 50m\n              memory: 128Mi\n            limits:\n              cpu: 500m\n              memory: 512Mi\n          livenessProbe:\n            httpGet:\n              path: /health\n              port: 8080\n            initialDelaySeconds: 5\n            periodSeconds: 10\n          readinessProbe:\n            httpGet:\n              path: /ready\n              port: 8080\n            initialDelaySeconds: 3\n            periodSeconds: 5\n",
			wantStartSubstr: "uvicorn app.main:app --host 0.0.0.0 --port 8080 --workers 2",
			wantPort:        8080,
			wantHealth:      "/ready",
			wantEnvKey:      "CHECKOUT_LOG_LEVEL",
		},
		{
			name:            "payments-api",
			dockerfile:      "# Build stage\nFROM golang:1.22-alpine AS builder\n\nWORKDIR /app\n\nRUN apk add --no-cache git ca-certificates\n\nCOPY go.mod go.sum ./\nRUN go mod download\n\nCOPY . .\n\nRUN CGO_ENABLED=0 GOOS=linux go build -ldflags=\"-s -w\" -o /payments-api ./cmd/server\n\n# Runtime stage\nFROM alpine:3.20 AS runtime\n\nRUN apk --no-cache add ca-certificates\nRUN addgroup -S app && adduser -S app -G app\n\nWORKDIR /app\n\nCOPY --from=builder /payments-api .\nUSER app\n\nEXPOSE 8080\n\nHEALTHCHECK --interval=10s --timeout=3s --start-period=5s --retries=3 \\\n    CMD wget -qO- http://localhost:8080/health || exit 1\n\nCMD [\"./payments-api\"]\n",
			wantStartSubstr: "./payments-api",
			wantBuildSubstr: "go build",
			wantPort:        8080,
			wantHealth:      "/health",
		},
		{
			name:            "user-api",
			dockerfile:      "# Build stage\nFROM node:20-alpine AS builder\n\nWORKDIR /app\n\nCOPY package.json package-lock.json* ./\nRUN npm install --production=false\n\nCOPY tsconfig.json ./\nCOPY src/ ./src/\n\nRUN npm run build\nRUN npm prune --production\n\n# Runtime stage\nFROM node:20-alpine AS runtime\n\nRUN addgroup -S app && adduser -S app -G app\n\nWORKDIR /app\n\nCOPY --from=builder /app/node_modules ./node_modules\nCOPY --from=builder /app/dist ./dist\nCOPY --from=builder /app/package.json ./\n\nUSER app\n\nEXPOSE 8080\n\nHEALTHCHECK --interval=10s --timeout=3s --start-period=5s --retries=3 \\\n    CMD wget -qO- http://localhost:8080/health || exit 1\n\nCMD [\"node\", \"dist/server.js\"]\n",
			wantStartSubstr: "node dist/server.js",
			wantBuildSubstr: "npm run build",
			wantPort:        8080,
			wantHealth:      "/health",
		},
		{
			name:            "search-api",
			dockerfile:      "# syntax=docker/dockerfile:1.6\n\n# ---- Build stage ----\nFROM rust:1.78-bookworm AS builder\n\nWORKDIR /app\n\n# Build dependencies in a separate layer for better caching.\n# We need at least a dummy Cargo.toml + main.rs to do this.\nRUN mkdir src && echo \"fn main() {}\" > src/main.rs\n\nCOPY Cargo.toml Cargo.lock ./\nRUN cargo build --release || true\n\n# Now copy the real source and build the actual binary.\nCOPY src/ ./src/\n\n# Touch the source so cargo rebuilds with the real code, not the dummy.\nRUN touch src/main.rs && cargo build --release --bin search-api\n\n# ---- Runtime stage ----\nFROM debian:bookworm-slim AS runtime\n\nRUN apt-get update \\\n    && apt-get install -y --no-install-recommends ca-certificates libssl3 \\\n    && rm -rf /var/lib/apt/lists/*\n\nWORKDIR /app\n\nRUN groupadd -r app && useradd -r -g app -d /app app\n\nCOPY --from=builder /app/target/release/search-api /usr/local/bin/search-api\n\nUSER app\n\nEXPOSE 8080\n\nENV PORT=8080\nENV RUST_LOG=info\n\nCMD [\"search-api\"]\n",
			wantStartSubstr: "search-api",
			wantBuildSubstr: "cargo build --release --bin search-api",
			wantPort:        8080,
			wantHealth:      "/health",
			wantEnvKey:      "RUST_LOG",
		},
		{
			name:            "shipping-api",
			dockerfile:      "# syntax=docker/dockerfile:1.6\n\n# ---- Build stage ----\nFROM maven:3.9-eclipse-temurin-21 AS builder\n\nWORKDIR /build\n\n# Pre-fetch dependencies for better layer caching.\nCOPY pom.xml ./\nRUN mvn -B -q dependency:go-offline\n\nCOPY src/ ./src/\n\nRUN mvn -B -q clean package -DskipTests\n\n# ---- Runtime stage ----\nFROM eclipse-temurin:21-jre AS runtime\n\nRUN groupadd -r app && useradd -r -g app -d /app app\n\nWORKDIR /app\n\nCOPY --from=builder /build/target/shipping-api-*.jar /app/shipping-api.jar\n\nUSER app\n\nEXPOSE 8080\n\nENV JAVA_OPTS=\"-XX:MaxRAMPercentage=75 -XX:+ExitOnOutOfMemoryError\"\nENV SERVER_PORT=8080\n\nENTRYPOINT [\"sh\", \"-c\", \"exec java $JAVA_OPTS -jar /app/shipping-api.jar\"]\n",
			deploymentYAML:  "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: shipping-api\n  namespace: marketly\n  labels:\n    app: shipping-api\n    tier: api\n  annotations:\n    sentinel.io/repo: \"marketly-org/shipping-api\"\n    sentinel.io/branch: \"main\"\n    sentinel.io/auto-merge: \"true\"\nspec:\n  replicas: 3\n  selector:\n    matchLabels:\n      app: shipping-api\n  strategy:\n    type: RollingUpdate\n    rollingUpdate:\n      maxSurge: 1\n      maxUnavailable: 0\n  template:\n    metadata:\n      labels:\n        app: shipping-api\n        tier: api\n    spec:\n      containers:\n        - name: app\n          image: ghcr.io/marketly-org/shipping-api:sha-c4ad1f0\n          ports:\n            - containerPort: 8080\n          env:\n            - name: SHIPPING_CARRIER_URL\n              value: \"https://api.example-carrier.com/v1/quote\"\n            - name: SHIPPING_CARRIER_API_KEY\n              valueFrom:\n                secretKeyRef:\n                  name: marketly-carrier-credentials\n                  key: api-key\n            - name: SERVER_PORT\n              value: \"8080\"\n          resources:\n            requests:\n              cpu: 250m\n              memory: 256Mi\n            limits:\n              cpu: \"1\"\n              memory: 512Mi\n          # JVM boot is CPU-heavy; liveness must not fire before the app\n          # has actually bound its port (up to 3 min grace at 1 CPU).\n          startupProbe:\n            httpGet:\n              path: /health\n              port: 8080\n            periodSeconds: 5\n            failureThreshold: 36\n          livenessProbe:\n            httpGet:\n              path: /health\n              port: 8080\n            initialDelaySeconds: 15\n            periodSeconds: 10\n          readinessProbe:\n            httpGet:\n              path: /ready\n              port: 8080\n            initialDelaySeconds: 5\n            periodSeconds: 5\n",
			wantStartSubstr: "exec java $JAVA_OPTS -jar ./shipping-api.jar",
			wantBuildSubstr: "mvn -B -q clean package -DskipTests",
			wantPort:        8080,
			wantHealth:      "/ready",
			wantEnvKey:      "JAVA_OPTS",
		},
		{
			name:            "analytics-worker",
			dockerfile:      "# syntax=docker/dockerfile:1.6\n\n# ---- Build stage ----\nFROM ruby:3.3-slim AS builder\n\nWORKDIR /app\n\nRUN apt-get update \\\n    && apt-get install -y --no-install-recommends build-essential libpq-dev \\\n    && rm -rf /var/lib/apt/lists/*\n\nCOPY Gemfile Gemfile.lock* ./\nRUN bundle config set without \"development test\" \\\n    && bundle install --jobs 4 --retry 3\n\nCOPY . .\n\n# ---- Runtime stage ----\nFROM ruby:3.3-slim AS runtime\n\nRUN apt-get update \\\n    && apt-get install -y --no-install-recommends libpq5 ca-certificates \\\n    && rm -rf /var/lib/apt/lists/* \\\n    && groupadd -r app && useradd -r -g app -d /app app\n\nWORKDIR /app\n\nCOPY --from=builder /usr/local/bundle /usr/local/bundle\nCOPY --from=builder /app /app\n\nUSER app\n\nEXPOSE 8080\n\nENV HEALTH_PORT=8080\nENV REDIS_URL=redis://redis:6379/1\nENV RACK_ENV=production\n\nCMD [\"bundle\", \"exec\", \"sidekiq\", \"-C\", \"config/sidekiq.yml\", \"-r\", \"./app/sidekiq_init.rb\"]\n",
			wantStartSubstr: "bundle exec sidekiq",
			wantPort:        8080,
			wantHealth:      "/health",
			wantEnvKey:      "RACK_ENV",
		},
		{
			name:            "notification-worker",
			dockerfile:      "# syntax=docker/dockerfile:1.6\n\n# ---- Build stage ----\nFROM python:3.12-slim AS builder\n\nWORKDIR /app\n\nENV PIP_NO_CACHE_DIR=1 \\\n    PIP_DISABLE_PIP_VERSION_CHECK=1\n\nCOPY requirements.txt ./\nRUN pip install --no-cache-dir -r requirements.txt\n\nCOPY app/ ./app/\nCOPY tests/ ./tests/\nCOPY pyproject.toml ./\n\n# ---- Runtime stage ----\nFROM python:3.12-slim AS runtime\n\nRUN apt-get update \\\n    && apt-get install -y --no-install-recommends ca-certificates \\\n    && rm -rf /var/lib/apt/lists/* \\\n    && groupadd -r app && useradd -r -g app -d /app app\n\nWORKDIR /app\n\nCOPY --from=builder /usr/local/lib/python3.12/site-packages /usr/local/lib/python3.12/site-packages\nCOPY --from=builder /usr/local/bin /usr/local/bin\nCOPY --from=builder /app /app\n\nUSER app\n\nEXPOSE 8080\n\nENV HEALTH_PORT=8080 \\\n    PYTHONUNBUFFERED=1 \\\n    PYTHONDONTWRITEBYTECODE=1\n\nCMD [\"celery\", \"-A\", \"app.celery_app\", \"worker\", \"--loglevel=info\", \"--concurrency=4\", \"-Q\", \"notifications\"]\n",
			wantStartSubstr: "celery -A app.celery_app worker",
			wantPort:        8080,
			wantHealth:      "/health",
			wantEnvKey:      "PYTHONUNBUFFERED",
		},
		{
			name:            "recommendation-engine",
			dockerfile:      "# syntax=docker/dockerfile:1.6\n\n# ---- Build stage ----\nFROM gcc:13-bookworm AS builder\n\n# Build tools + gRPC/Protobuf development libraries. We use the Debian\n# packages rather than building gRPC from source to keep the image\n# build under ~10 minutes.\nRUN apt-get update \\\n    && apt-get install -y --no-install-recommends \\\n        cmake \\\n        ninja-build \\\n        pkg-config \\\n        libgrpc++-dev \\\n        libprotobuf-dev \\\n        protobuf-compiler \\\n        protobuf-compiler-grpc \\\n        libabsl-dev \\\n    && rm -rf /var/lib/apt/lists/*\n\nWORKDIR /build\n\nCOPY CMakeLists.txt ./\nCOPY src/ ./src/\nCOPY tests/ ./tests/\n\nRUN cmake -S . -B build -G Ninja -DCMAKE_BUILD_TYPE=Release \\\n    && cmake --build build --parallel \"$(nproc)\"\n\n# ---- Runtime stage ----\nFROM debian:bookworm-slim AS runtime\n\nRUN apt-get update \\\n    && apt-get install -y --no-install-recommends \\\n        libgrpc++1.51 \\\n        libprotobuf32 \\\n        libabsl20220623 \\\n        libatomic1 \\\n        ca-certificates \\\n    && rm -rf /var/lib/apt/lists/* \\\n    && groupadd -r app && useradd -r -g app -d /app app\n\nWORKDIR /app\n\nCOPY --from=builder /build/build/recommendation-engine /usr/local/bin/recommendation-engine\n\n# The binary is compiled with gcc 13 and requires its runtime libraries\n# (GLIBCXX_3.4.32); bookworm's libstdc++6 only ships 3.4.30. Copy the\n# compiler's lib dir from the build stage and let the loader find it\n# first. Newer libstdc++ is backwards-compatible with the bookworm\n# libgrpc++/libabsl the binary also links.\nCOPY --from=builder /usr/local/lib64 /usr/local/lib64\nENV LD_LIBRARY_PATH=/usr/local/lib64\n\nUSER app\n\nEXPOSE 50051\n\nENV BIND=0.0.0.0:50051\n\nCMD [\"recommendation-engine\"]\n",
			wantStartSubstr: "recommendation-engine",
			wantBuildSubstr: "cmake --build build",
			wantPort:        50051,
			wantHealth:      "/health",
			wantEnvKey:      "BIND",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(tc.dockerfile), 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.deploymentYAML != "" {
				_ = os.MkdirAll(filepath.Join(dir, "k8s"), 0o755)
				_ = os.WriteFile(filepath.Join(dir, "k8s", "deployment.yaml"), []byte(tc.deploymentYAML), 0o644)
			}
			rec := DeriveReplayRecipe(dir, nil)
			if rec == nil {
				t.Fatalf("expected non-nil ReplayRecipe")
			}
			startJoined := strings.Join(rec.StartCommand, " ")
			if !strings.Contains(startJoined, tc.wantStartSubstr) {
				t.Errorf("start command = %q, want substring %q", startJoined, tc.wantStartSubstr)
			}
			if tc.wantBuildSubstr != "" {
				var builds []string
				for _, b := range rec.BuildCommands {
					builds = append(builds, strings.Join(b, " "))
				}
				allBuilds := strings.Join(builds, " ; ")
				if !strings.Contains(allBuilds, tc.wantBuildSubstr) {
					t.Errorf("build commands = %q, want substring %q", allBuilds, tc.wantBuildSubstr)
				}
			}
			if rec.Port != tc.wantPort {
				t.Errorf("port = %d, want %d", rec.Port, tc.wantPort)
			}
			if rec.HealthPath != tc.wantHealth {
				t.Errorf("health = %q, want %q", rec.HealthPath, tc.wantHealth)
			}
			if tc.wantEnvKey != "" && rec.Env[tc.wantEnvKey] == "" {
				t.Errorf("expected env key %q to be populated, got env=%v", tc.wantEnvKey, rec.Env)
			}
		})
	}
}

func TestDeriveReplayRecipe_PodSpecOverridesDockerfileEntrypointAndCmd(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM alpine:3.20\nEXPOSE 8080\nENTRYPOINT [\"/bin/app\"]\nCMD [\"--mode=prod\"]\n"), 0o644)

	// Case 1: podSpec.Args overrides Dockerfile CMD, preserves ENTRYPOINT
	r1 := DeriveReplayRecipe(dir, &WorkloadRuntimeSpec{Args: []string{"--mode=debug"}, ReadinessPath: "/readyz", ReadinessPort: 9090})
	if got := strings.Join(r1.StartCommand, " "); got != "/bin/app --mode=debug" {
		t.Fatalf("args override = %q, want /bin/app --mode=debug", got)
	}
	if r1.Port != 9090 || r1.HealthPath != "/readyz" {
		t.Fatalf("probe override got port=%d health=%q", r1.Port, r1.HealthPath)
	}

	// Case 2: podSpec.Command overrides ENTRYPOINT and clears Dockerfile CMD per K8s semantics
	r2 := DeriveReplayRecipe(dir, &WorkloadRuntimeSpec{Command: []string{"/bin/custom-srv"}})
	if got := strings.Join(r2.StartCommand, " "); got != "/bin/custom-srv" {
		t.Fatalf("command override = %q, want /bin/custom-srv", got)
	}
}
