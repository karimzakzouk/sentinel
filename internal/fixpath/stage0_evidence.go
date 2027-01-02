package fixpath

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"strconv"
	"time"

	"github.com/karimzakzouk/sentinel/internal/discovery"
	"github.com/karimzakzouk/sentinel/internal/failureid"
	"github.com/karimzakzouk/sentinel/internal/llm"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"go.yaml.in/yaml/v3"
)

// probePathSet derives the workload's health/readiness/liveness probe paths dynamically
// from Kubernetes PodSpec probes and Dockerfile HEALTHCHECK — never from a hardcoded name list.
func probePathSet(runtimeSpec *discovery.WorkloadRuntimeSpec, replay *discovery.ReplayRecipe) map[string]bool {
	out := map[string]bool{}
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || p == "/" {
			return
		}
		if u, err := url.Parse(p); err == nil && u.Path != "" {
			p = u.Path
		}
		p = strings.TrimRight(p, "/")
		if p != "" {
			out[p] = true
		}
	}
	if runtimeSpec != nil {
		add(runtimeSpec.ReadinessPath)
		add(runtimeSpec.LivenessPath)
	}
	if replay != nil {
		add(replay.HealthPath)
	}
	return out
}

func isProbePath(path string, probes map[string]bool) bool {
	if len(probes) == 0 {
		return false
	}
	p := strings.TrimSpace(path)
	if u, err := url.Parse(p); err == nil && u.Path != "" {
		p = u.Path
	}
	p = strings.TrimRight(p, "/")
	return probes[p]
}

// ExtractFailingRequestWithRuntime extracts the failing HTTP request while filtering out
// health/readiness/liveness probe paths inferred from the PodSpec/Dockerfile unless the
// incident evidence explicitly shows the probe itself is the failure (and no non-probe route failed).
func ExtractFailingRequestWithRuntime(
	inc core.Incident,
	rawLogs string,
	failID failureid.FailureIdentity,
	runtimeSpec *discovery.WorkloadRuntimeSpec,
	replay *discovery.ReplayRecipe,
) *CapturedRequest {
	probes := probePathSet(runtimeSpec, replay)

	var msgReq *CapturedRequest
	var normalTrafficReq *CapturedRequest
	var probeReq *CapturedRequest
	var probeFailedExplicitly bool

	for _, s := range inc.Signals {
		isSyntheticMonitor := s.Name == "http_probe_failure" ||
			strings.EqualFold(s.Labels["source"], "prober") ||
			strings.Contains(strings.ToLower(s.Message), "synthetic probe")
		if s.Kind == core.SignalProbeFailure && !isSyntheticMonitor {
			probeFailedExplicitly = true
		}
		if normalTrafficReq == nil {
			if tr := strings.TrimSpace(s.Labels["top_route"]); tr != "" && strings.HasPrefix(tr, "/") && !isProbePath(tr, probes) {
				tm := strings.ToUpper(firstNonEmpty(s.Labels["top_method"], "GET"))
				normalTrafficReq = buildCaptured(tm, tr, 0, "", rawLogs, "ebpf_traffic")
			}
		}
		if isSyntheticMonitor {
			continue
		}
		route := firstNonEmpty(s.Labels["http.route"], s.Labels["route"], s.Labels["url.path"], s.Labels["path"])
		if route != "" && strings.HasPrefix(route, "/") {
			method := strings.ToUpper(firstNonEmpty(s.Labels["http.method"], s.Labels["method"], "GET"))
			status := signalStatus(s, failID)
			src := "signal"
			if strings.Contains(strings.ToLower(s.Name), "ebpf") || s.Labels["source"] == "ebpf" {
				src = "ebpf"
			}
			cand := buildCaptured(method, route, status, s.Labels["http.body"], rawLogs, src)
			if isProbePath(route, probes) {
				if probeReq == nil && s.Kind == core.SignalProbeFailure {
					probeReq = cand
				}
				continue
			}
			return cand
		}
		if msgReq == nil && s.Kind != core.SignalProbeFailure {
			if m := reLogHTTPReq.FindStringSubmatch(s.Message); len(m) == 3 && !reOutboundClient.MatchString(s.Message) && !strings.Contains(s.Message, "http://") && !strings.Contains(s.Message, "https://") {
				if !isProbePath(m[2], probes) {
					msgReq = buildCaptured(strings.ToUpper(m[1]), m[2], signalStatus(s, failID), "", rawLogs, "signal_message")
				}
			}
		}
		if probeReq == nil && s.Kind == core.SignalProbeFailure {
			if rawURL := strings.TrimSpace(s.Labels["url"]); rawURL != "" {
				if parsed, err := url.Parse(rawURL); err == nil && strings.HasPrefix(parsed.Path, "/") {
					probeReq = buildCaptured("GET", parsed.RequestURI(), signalStatus(s, failID), "", rawLogs, "probe")
				}
			}
		}
	}
	if msgReq != nil {
		return msgReq
	}

	// 2. Fallback to FailureIdentity extracted route (skip probe paths).
	if failID.HTTPRoute != "" {
		parts := strings.Fields(failID.HTTPRoute)
		if len(parts) == 2 && strings.HasPrefix(parts[1], "/") && !isProbePath(parts[1], probes) {
			return buildCaptured(strings.ToUpper(parts[0]), parts[1], failID.HTTPStatus, "", rawLogs, "log")
		}
	}

	// 3. Scan raw logs for an inbound failing HTTP method + path (ignoring outbound client calls and probe paths).
	for _, line := range strings.Split(rawLogs, "\n") {
		if reOutboundClient.MatchString(line) {
			continue
		}
		m := reLogHTTPReq.FindStringSubmatch(line)
		if len(m) != 3 || isProbePath(m[2], probes) {
			continue
		}
		status := 0
		if cm := reLogHTTPCode.FindStringSubmatch(line); len(cm) == 2 {
			status, _ = strconv.Atoi(cm[1])
		}
		if status < 500 && status != 0 {
			continue
		}
		body := ""
		if bm := reJSONPayload.FindStringSubmatch(line); len(bm) == 2 {
			body = bm[1]
		}
		return buildCaptured(strings.ToUpper(m[1]), m[2], status, body, rawLogs, "log")
	}

	// 4. For time/load-dependent failures (OOM/crash/restart) with no failing route,
	// replay the observed normal application traffic route (excluding probe paths).
	if normalTrafficReq != nil && isTimeOrLoadDependentFailure(inc, rawLogs) {
		return normalTrafficReq
	}

	// 5. Only allow replaying a probe path if a non-synthetic probe failure explicitly occurred.
	if probeFailedExplicitly && probeReq != nil {
		return probeReq
	}
	return nil
}

// WaitForRequestEvidence treats incident evidence as a live stream rather than a stale enqueue-time
// snapshot: if an HTTP workload has no non-probe failing route yet, it polls refreshFn in a bounded
// evidence-driven window and returns immediately the moment a failing route arrives.
func WaitForRequestEvidence(
	ctx context.Context,
	inc core.Incident,
	rawLogs string,
	failID failureid.FailureIdentity,
	frozenRecipe *discovery.FrozenRecipe,
	refreshFn func(context.Context) core.Incident,
	maxWait time.Duration,
	pollInterval time.Duration,
) (core.Incident, *CapturedRequest) {
	var rt *discovery.WorkloadRuntimeSpec
	var rr *discovery.ReplayRecipe
	if frozenRecipe != nil {
		rt = frozenRecipe.RuntimeSpec
		rr = frozenRecipe.ReplayRecipe
	}
	if refreshFn != nil {
		if latest := refreshFn(ctx); latest.ID != "" {
			inc = latest
		}
	}
	req := ExtractFailingRequestWithRuntime(inc, rawLogs, failID, rt, rr)
	// Return immediately if we already have a non-probe request, or no refresh stream, or non-HTTP workload.
	if (req != nil && req.Source != "probe") || refreshFn == nil || maxWait <= 0 {
		return inc, req
	}
	// Only wait if this workload looks like an HTTP service (has a discovered HTTP port or start command).
	isHTTPService := rr != nil && len(rr.StartCommand) > 0 && rr.Port > 0
	if !isHTTPService && rt != nil && len(rt.Ports) > 0 {
		isHTTPService = true
	}
	if !isHTTPService {
		return inc, req
	}
	if pollInterval <= 0 {
		pollInterval = 2 * time.Second
	}
	deadline := time.Now().Add(maxWait)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return inc, req
		case <-ticker.C:
			if latest := refreshFn(ctx); latest.ID != "" {
				inc = latest
				if cand := ExtractFailingRequestWithRuntime(inc, rawLogs, failID, rt, rr); cand != nil && cand.Source != "probe" {
					return inc, cand
				}
			}
		}
	}
	return inc, ExtractFailingRequestWithRuntime(inc, rawLogs, failID, rt, rr)
}

// isTimeOrLoadDependentFailure reports whether the incident evidence suggests a crash/OOM/restart/leak
// that may require a bounded sequence of requests rather than a single request to trigger.
func isTimeOrLoadDependentFailure(inc core.Incident, rawLogs string) bool {
	for _, s := range inc.Signals {
		kindLow := strings.ToLower(string(s.Kind))
		if s.Kind == core.SignalHardFailure || strings.Contains(kindLow, "crash") || strings.Contains(kindLow, "oom") || strings.Contains(kindLow, "restart") {
			return true
		}
		low := strings.ToLower(s.Name + " " + s.Message)
		for _, kw := range []string{"oom", "crashloop", "killed", "exit code 137", "out of memory", "memory leak", "heap", "restart", "sigkill"} {
			if strings.Contains(low, kw) {
				return true
			}
		}
	}
	lowLogs := strings.ToLower(rawLogs)
	for _, kw := range []string{"out of memory", "oomkilled", "heap out of memory", "memoryerror", "cannot allocate memory"} {
		if strings.Contains(lowLogs, kw) {
			return true
		}
	}
	return false
}

// SynthesizeBodiesFromOpenAPI scans repoDir for OpenAPI/Swagger specs matching method+path and
// synthesizes a minimal valid JSON request body from its requestBody schema.
func SynthesizeBodiesFromOpenAPI(repoDir, method, reqPath string) []string {
	if repoDir == "" || reqPath == "" {
		return nil
	}
	cleanPath := reqPath
	if idx := strings.IndexByte(cleanPath, '?'); idx >= 0 {
		cleanPath = cleanPath[:idx]
	}
	cleanPath = strings.TrimRight(cleanPath, "/")
	if cleanPath == "" {
		cleanPath = "/"
	}
	methodLow := strings.ToLower(strings.TrimSpace(method))

	var bodies []string
	scanned := 0
	_ = filepath.WalkDir(repoDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || scanned > 64 {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || name == "vendor" || name == "target" || name == "build" {
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if ext != ".yaml" && ext != ".yml" && ext != ".json" {
			return nil
		}
		info, iErr := d.Info()
		if iErr != nil || info.Size() > 512*1024 {
			return nil
		}
		scanned++
		raw, rErr := os.ReadFile(p)
		if rErr != nil {
			return nil
		}
		txt := string(raw)
		if !strings.Contains(txt, "openapi") && !strings.Contains(txt, "swagger") {
			return nil
		}
		var doc map[string]any
		if ext == ".json" {
			if err := json.Unmarshal(raw, &doc); err != nil {
				return nil
			}
		} else {
			if err := yaml.Unmarshal(raw, &doc); err != nil {
				return nil
			}
		}
		paths, ok := doc["paths"].(map[string]any)
		if !ok {
			return nil
		}
		var op map[string]any
		for specPath, item := range paths {
			if !openAPIPathMatches(specPath, cleanPath) {
				continue
			}
			if itemMap, ok := item.(map[string]any); ok {
				if mObj, ok := itemMap[methodLow].(map[string]any); ok {
					op = mObj
					break
				}
			}
		}
		if op == nil {
			return nil
		}
		schema := extractOpenAPIRequestSchema(op, doc)
		if schema == nil {
			return nil
		}
		val := synthesizeJSONValueFromSchema(schema, doc, 0)
		if b, err := json.Marshal(val); err == nil && len(b) > 2 {
			bodies = append(bodies, string(b))
		}
		return nil
	})
	return bodies
}

func openAPIPathMatches(specPath, actualPath string) bool {
	s := strings.Trim(strings.TrimSpace(specPath), "/")
	a := strings.Trim(strings.TrimSpace(actualPath), "/")
	if s == a {
		return true
	}
	sp := strings.Split(s, "/")
	ap := strings.Split(a, "/")
	if len(sp) != len(ap) {
		return false
	}
	for i := range sp {
		if strings.HasPrefix(sp[i], "{") && strings.HasSuffix(sp[i], "}") {
			continue
		}
		if sp[i] != ap[i] {
			return false
		}
	}
	return true
}

func extractOpenAPIRequestSchema(op, doc map[string]any) map[string]any {
	rb, ok := op["requestBody"].(map[string]any)
	if !ok {
		return nil
	}
	content, ok := rb["content"].(map[string]any)
	if !ok {
		return nil
	}
	for ct, media := range content {
		if !strings.Contains(strings.ToLower(ct), "json") {
			continue
		}
		if mMap, ok := media.(map[string]any); ok {
			if sc, ok := mMap["schema"].(map[string]any); ok {
				return resolveOpenAPIRef(sc, doc)
			}
		}
	}
	return nil
}

func resolveOpenAPIRef(schema, doc map[string]any) map[string]any {
	ref, _ := schema["$ref"].(string)
	if !strings.HasPrefix(ref, "#/") {
		return schema
	}
	parts := strings.Split(strings.TrimPrefix(ref, "#/"), "/")
	var cur any = doc
	for _, p := range parts {
		m, ok := cur.(map[string]any)
		if !ok {
			return schema
		}
		cur = m[p]
	}
	if resolved, ok := cur.(map[string]any); ok {
		return resolved
	}
	return schema
}

func synthesizeJSONValueFromSchema(schema, doc map[string]any, depth int) any {
	if depth > 4 || schema == nil {
		return map[string]any{}
	}
	schema = resolveOpenAPIRef(schema, doc)
	if ex, ok := schema["example"]; ok && ex != nil {
		return ex
	}
	if def, ok := schema["default"]; ok && def != nil {
		return def
	}
	if enum, ok := schema["enum"].([]any); ok && len(enum) > 0 {
		return enum[0]
	}
	typ, _ := schema["type"].(string)
	switch typ {
	case "object", "":
		props, _ := schema["properties"].(map[string]any)
		out := map[string]any{}
		for k, v := range props {
			if pm, ok := v.(map[string]any); ok {
				out[k] = synthesizeJSONValueFromSchema(pm, doc, depth+1)
			}
		}
		return out
	case "array":
		if items, ok := schema["items"].(map[string]any); ok {
			return []any{synthesizeJSONValueFromSchema(items, doc, depth+1)}
		}
		return []any{}
	case "integer":
		return 1
	case "number":
		return 10.0
	case "boolean":
		return true
	case "string":
		return "test"
	default:
		return "test"
	}
}

// SynthesizeBodiesFromHandlerWithLLM locates source files mentioning the failing route in repoDir
// and asks the LLM to propose 1-3 valid JSON request bodies that match the handler's schema and
// exercise the failing path. Each proposed body is empirically verified against the running service.
func SynthesizeBodiesFromHandlerWithLLM(
	ctx context.Context,
	prov llm.Provider,
	repoDir string,
	req *CapturedRequest,
	rawLogs string,
) []string {
	if prov == nil || repoDir == "" || req == nil {
		return nil
	}
	pathNeedle := req.Path
	if idx := strings.IndexByte(pathNeedle, '?'); idx >= 0 {
		pathNeedle = pathNeedle[:idx]
	}
	segs := strings.Split(strings.Trim(pathNeedle, "/"), "/")
	lastSeg := ""
	if len(segs) > 0 {
		lastSeg = segs[len(segs)-1]
	}

	var excerpts strings.Builder
	matchedFiles := 0
	_ = filepath.WalkDir(repoDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || matchedFiles >= 3 {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || name == "vendor" || name == "target" || name == "build" || name == "dist" {
				return filepath.SkipDir
			}
			return nil
		}
		info, iErr := d.Info()
		if iErr != nil || info.Size() > 128*1024 {
			return nil
		}
		raw, rErr := os.ReadFile(p)
		if rErr != nil {
			return nil
		}
		txt := string(raw)
		if strings.Contains(txt, pathNeedle) || (lastSeg != "" && len(lastSeg) >= 4 && strings.Contains(txt, "/"+lastSeg)) {
			rel, _ := filepath.Rel(repoDir, p)
			if len(txt) > 3500 {
				txt = txt[:3500] + "\n... (truncated)"
			}
			fmt.Fprintf(&excerpts, "--- %s ---\n%s\n", rel, txt)
			matchedFiles++
		}
		return nil
	})
	if matchedFiles == 0 {
		return nil
	}
	logSnippet := strings.TrimSpace(rawLogs)
	if len(logSnippet) > 1500 {
		logSnippet = logSnippet[len(logSnippet)-1500:]
	}

	prompt := fmt.Sprintf(
		"Failing HTTP endpoint: %s %s (observed status %d)\n\n"+
			"Error Logs:\n%s\n\n"+
			"Handler Source Files:\n%s\n\n"+
			"Synthesize 1 to 3 valid JSON request body objects matching the handler's expected request schema "+
			"that exercise this endpoint and are likely to reproduce the observed failure (include realistic edge cases if evidenced by the code/logs, e.g. zero/missing optional fields, decimal amounts, etc.).\n"+
			"Reply with ONLY a JSON array of JSON objects, e.g. [{\"field\":\"value\"}].",
		req.Method, req.Path, req.StatusCode, logSnippet, excerpts.String(),
	)
	resp, err := prov.Chat(ctx, llm.ChatRequest{
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: "You synthesize minimal valid JSON HTTP request bodies from handler source code and error logs to reproduce production failures. Output ONLY a raw JSON array of objects."},
			{Role: llm.RoleUser, Content: prompt},
		},
		Temperature: 0,
	})
	if err != nil {
		return nil
	}
	raw := strings.TrimSpace(resp.Message.Content)
	if start := strings.IndexByte(raw, '['); start >= 0 {
		if end := strings.LastIndexByte(raw, ']'); end > start {
			raw = raw[start : end+1]
		}
	}
	var arr []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &arr); err != nil {
		return nil
	}
	var out []string
	for _, item := range arr {
		s := strings.TrimSpace(string(item))
		if len(s) >= 2 && s[0] == '{' {
			out = append(out, s)
		}
		if len(out) >= 3 {
			break
		}
	}
	return out
}

// BuildHTTPBurstReplayScript builds a bounded request-sequence replay script for time/load-dependent
// failures (e.g. memory leaks, crash-after-N-requests). Replays up to maxReqs requests within 15s,
// stopping immediately on first HTTP >= 500, connection reset, or server process exit.
func BuildHTTPBurstReplayScript(replay *discovery.ReplayRecipe, req *CapturedRequest, maxReqs int) []string {
	if replay == nil || len(replay.StartCommand) == 0 || req == nil {
		return nil
	}
	if maxReqs <= 1 {
		return BuildHTTPReplayScript(replay, req)
	}
	if maxReqs > 60 {
		maxReqs = 60
	}
	startLine := formatStartShellCommand(replay.StartCommand)
	envBlock := renderEnvExports(replay.Env)
	buildBlock := renderBuildSteps(replay.BuildCommands)
	healthPath := replay.HealthPath
	if healthPath == "" {
		healthPath = "/"
	}
	bodyToSend := req.Body
	if bodyToSend == "" && methodTakesBody(req.Method) {
		bodyToSend = "{}"
	}
	script := fmt.Sprintf(`set -u
export PATH="$PWD/.sentinel-bin:$PATH"
PORT=18943
%sexport PORT=$PORT
export SERVER_PORT=$PORT
export HEALTH_PORT=$PORT
export BIND="0.0.0.0:$PORT"
%s(%s) >/tmp/sentinel_srv.log 2>&1 &
SRV_PID=$!
trap 'kill $SRV_PID 2>/dev/null || true' EXIT

READY=0
for i in $(seq 1 35); do
  if ! kill -0 $SRV_PID 2>/dev/null; then
    echo "server exited prematurely"
    tail -n 60 /tmp/sentinel_srv.log
    exit 2
  fi
  if command -v curl >/dev/null 2>&1; then
    curl -sS --max-time 1 "http://127.0.0.1:$PORT%s" >/dev/null 2>&1 && READY=1 && break
  elif command -v python3 >/dev/null 2>&1; then
    python3 -c "import socket; s=socket.create_connection(('127.0.0.1', $PORT), 1); s.close()" 2>/dev/null && READY=1 && break
  elif command -v node >/dev/null 2>&1; then
    node -e "const n=require('net'); const s=n.connect($PORT,'127.0.0.1',()=>{s.end();process.exit(0)}); s.on('error',()=>process.exit(1)); setTimeout(()=>process.exit(1),1000)" 2>/dev/null && READY=1 && break
  fi
  sleep 1
done
if [ "$READY" -ne 1 ]; then
  echo "server did not become ready on port $PORT within 35s"
  tail -n 60 /tmp/sentinel_srv.log
  exit 2
fi

METHOD=%s
REQ_PATH=%s
REQ_BODY=%s
rm -f /tmp/sentinel_replay_body
URL="http://127.0.0.1:$PORT$REQ_PATH"
START_TS=$(date +%%s)
LAST_CODE="200"
FAIL_AT=0

for n in $(seq 1 %d); do
  NOW_TS=$(date +%%s)
  if [ $((NOW_TS - START_TS)) -ge 15 ]; then
    break
  fi
  if ! kill -0 $SRV_PID 2>/dev/null; then
    echo "SENTINEL_REPLAY_BURST server crashed after $((n-1)) requests"
    tail -n 50 /tmp/sentinel_srv.log 2>/dev/null || true
    exit 1
  fi
  CODE="000"
  if command -v curl >/dev/null 2>&1; then
    if [ -n "$REQ_BODY" ]; then
      CODE=$(curl -sS --max-time 5 -o /tmp/sentinel_replay_body -w '%%{http_code}' -X "$METHOD" -H 'Content-Type: application/json' -d "$REQ_BODY" "$URL" || true)
    else
      CODE=$(curl -sS --max-time 5 -o /tmp/sentinel_replay_body -w '%%{http_code}' -X "$METHOD" "$URL" || true)
    fi
  elif command -v python3 >/dev/null 2>&1; then
    CODE=$(python3 -c "import sys,urllib.request,urllib.error
data=sys.argv[3].encode() if sys.argv[3] else None
hdrs={'Content-Type':'application/json'} if data else {}
req=urllib.request.Request(sys.argv[2],data=data,headers=hdrs,method=sys.argv[1])
try:
  with urllib.request.urlopen(req,timeout=5) as r: print(r.status)
except urllib.error.HTTPError as e: print(e.code)
except Exception: print('000')" "$METHOD" "$URL" "$REQ_BODY")
  elif command -v node >/dev/null 2>&1; then
    CODE=$(node -e 'const [m,u,b]=process.argv.slice(1);const o={method:m,signal:AbortSignal.timeout(5000)};if(b){o.headers={"Content-Type":"application/json"};o.body=b;}fetch(u,o).then(r=>console.log(r.status)).catch(()=>console.log("000"));' "$METHOD" "$URL" "$REQ_BODY")
  fi
  LAST_CODE="$CODE"
  if [ "$CODE" -eq 0 ] || [ "$CODE" -ge 500 ]; then
    FAIL_AT=$n
    break
  fi
done

echo "SENTINEL_REPLAY_BURST $METHOD $REQ_PATH last_http=$LAST_CODE fail_at=$FAIL_AT"
head -c 500 /tmp/sentinel_replay_body 2>/dev/null || true
echo ""
echo "--- server log tail ---"
tail -n 40 /tmp/sentinel_srv.log 2>/dev/null || true
if [ "$FAIL_AT" -gt 0 ] || ! kill -0 $SRV_PID 2>/dev/null; then
  exit 1
fi
exit 0`, envBlock, buildBlock, startLine, healthPath, shellQuote(req.Method), shellQuote(req.Path), shellQuote(bodyToSend), maxReqs)
	return []string{"sh", "-c", script}
}
