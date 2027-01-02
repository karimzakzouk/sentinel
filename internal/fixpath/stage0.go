package fixpath

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/karimzakzouk/sentinel/internal/failureid"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

// CapturedRequest represents a failing HTTP request extracted from eBPF telemetry, probes, or logs.
type CapturedRequest struct {
	Method      string
	Path        string
	StatusCode  int
	Body        string
	BodyMissing bool   // true when method normally carries a body (POST/PUT/PATCH) and telemetry/logs had none
	Source      string // "ebpf" | "probe" | "signal" | "log"
}

// DeterministicRepro is a Stage 0 model-free reproduction artifact verified against BASE.
type DeterministicRepro struct {
	Kind       string // "http_replay"
	Request    *CapturedRequest
	Command    []string
	BaseExit   int
	BaseOutput string
}

// CorrelateDeploy checks whether the incident correlates with a recent deploy (image or config change)
// and produces a first-class Stage 0 rollback recommendation. Respects policyMode: observe mode
// produces a recommendation only and never auto-executes.
func CorrelateDeploy(
	inc core.Incident,
	recentDiff string,
	triggerSummary string,
	lastGoodRev string,
	buggyImage string,
	prevImages []string,
	policyMode string,
) *core.RollbackRecommendation {
	var fromRev, toRev, fromImg, toImg, reason string

	if inc.Investigation != nil && inc.Investigation.TriggerChange != nil {
		tc := inc.Investigation.TriggerChange
		if s, ok := tc.Before["revision"].(string); ok && s != "" {
			toRev = s
		}
		if s, ok := tc.After["revision"].(string); ok && s != "" {
			fromRev = s
		}
		if s, ok := tc.Before["images"].(string); ok && s != "" {
			toImg = s
		}
		if s, ok := tc.After["images"].(string); ok && s != "" {
			fromImg = s
		}
		if triggerSummary == "" {
			triggerSummary = tc.Summary
		}
		reason = fmt.Sprintf("incident correlated with recent %s change (%s)", tc.Kind, tc.Summary)
	}

	if toRev == "" && lastGoodRev != "" {
		toRev = lastGoodRev
	}
	if fromImg == "" && buggyImage != "" {
		fromImg = buggyImage
	}
	if toImg == "" && len(prevImages) > 0 {
		for _, img := range prevImages {
			if img != "" && img != buggyImage {
				toImg = img
				break
			}
		}
	}

	hasCorrelation := reason != "" || (lastGoodRev != "" && strings.TrimSpace(recentDiff) != "") || (toImg != "" && toImg != fromImg)
	if !hasCorrelation {
		return nil
	}
	if reason == "" {
		if toImg != "" && fromImg != "" && toImg != fromImg {
			reason = fmt.Sprintf("incident onset follows rollout from %s to %s", toImg, fromImg)
		} else {
			reason = fmt.Sprintf("incident onset correlates with recent revision change from %s", toRev)
		}
	}

	action := "eligible_for_rollback"
	if strings.EqualFold(strings.TrimSpace(policyMode), "observe") ||
		(inc.PolicyVerdict != nil && strings.EqualFold(inc.PolicyVerdict.Decision, "observe")) {
		action = "recommend_only"
	}

	return &core.RollbackRecommendation{
		Recommended:    true,
		Action:         action,
		PolicyMode:     policyMode,
		Reason:         reason,
		TriggerSummary: triggerSummary,
		FromRevision:   fromRev,
		ToRevision:     toRev,
		FromImage:      fromImg,
		ToImage:        toImg,
	}
}

var (
	reLogHTTPReq      = regexp.MustCompile(`\b(GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS)\s+(/[A-Za-z0-9_./?&=%{}:-]+)`)
	reLogHTTPCode     = regexp.MustCompile(`(?i)(?:status[=: ]+|HTTP/\d\.\d\s+|->\s*)([45]\d{2})\b`)
	reJSONPayload     = regexp.MustCompile(`(?i)(?:body|payload|request)[=: ]+(\{[^\r\n]{2,500}\})`)
	reOutboundClient  = regexp.MustCompile(`(?i)(?:request for|calling|upstream|client|outbound)\s+["']?https?://`)
	rePortFlag        = regexp.MustCompile(`(--port|-p)(?:=|\s+)\d+`)
)

func extractBodyFromLogs(rawLogs string) string {
	if m := reJSONPayload.FindStringSubmatch(rawLogs); len(m) == 2 {
		return strings.TrimSpace(m[1])
	}
	return ""
}

func methodTakesBody(method string) bool {
	switch strings.ToUpper(method) {
	case "POST", "PUT", "PATCH":
		return true
	}
	return false
}

// ExtractFailingRequest extracts a deterministic HTTP request from eBPF signal labels,
// synthetic probe URLs, FailureIdentity, or raw inbound access/error logs.
func ExtractFailingRequest(inc core.Incident, rawLogs string, failID failureid.FailureIdentity) *CapturedRequest {
	// 1. Prefer structured eBPF / signal labels first.
	for _, s := range inc.Signals {
		route := firstNonEmpty(s.Labels["http.route"], s.Labels["route"], s.Labels["url.path"], s.Labels["path"])
		src := "signal"
		if route == "" {
			if rawURL := strings.TrimSpace(s.Labels["url"]); rawURL != "" {
				if parsed, err := url.Parse(rawURL); err == nil && strings.HasPrefix(parsed.Path, "/") {
					route = parsed.RequestURI()
					src = "probe"
				}
			}
		}
		if route == "" || !strings.HasPrefix(route, "/") {
			continue
		}
		method := strings.ToUpper(firstNonEmpty(s.Labels["http.method"], s.Labels["method"], "GET"))
		status := 0
		if sc := firstNonEmpty(s.Labels["http.status_code"], s.Labels["http.status"], s.Labels["status_code"], s.Labels["status"]); sc != "" {
			status, _ = strconv.Atoi(sc)
		}
		if status == 0 {
			status = failID.HTTPStatus
		}
		if strings.Contains(strings.ToLower(s.Name), "ebpf") || s.Labels["source"] == "ebpf" {
			src = "ebpf"
		}
		body := strings.TrimSpace(s.Labels["http.body"])
		if body == "" && methodTakesBody(method) {
			body = extractBodyFromLogs(rawLogs)
		}
		return &CapturedRequest{
			Method:      method,
			Path:        route,
			StatusCode:  status,
			Body:        body,
			BodyMissing: methodTakesBody(method) && body == "",
			Source:      src,
		}
	}

	// 2. Fallback to FailureIdentity extracted route.
	if failID.HTTPRoute != "" {
		parts := strings.Fields(failID.HTTPRoute)
		if len(parts) == 2 && strings.HasPrefix(parts[1], "/") {
			method := strings.ToUpper(parts[0])
			body := ""
			if methodTakesBody(method) {
				body = extractBodyFromLogs(rawLogs)
			}
			return &CapturedRequest{
				Method:      method,
				Path:        parts[1],
				StatusCode:  failID.HTTPStatus,
				Body:        body,
				BodyMissing: methodTakesBody(method) && body == "",
				Source:      "log",
			}
		}
	}

	// 3. Scan raw logs for an inbound failing HTTP method + path (ignoring outbound client calls).
	for _, line := range strings.Split(rawLogs, "\n") {
		if reOutboundClient.MatchString(line) {
			continue
		}
		m := reLogHTTPReq.FindStringSubmatch(line)
		if len(m) != 3 {
			continue
		}
		status := 0
		if cm := reLogHTTPCode.FindStringSubmatch(line); len(cm) == 2 {
			status, _ = strconv.Atoi(cm[1])
		}
		if status < 500 && status != 0 {
			continue
		}
		method := strings.ToUpper(m[1])
		body := ""
		if bm := reJSONPayload.FindStringSubmatch(line); len(bm) == 2 {
			body = bm[1]
		}
		return &CapturedRequest{
			Method:      method,
			Path:        m[2],
			StatusCode:  status,
			Body:        body,
			BodyMissing: methodTakesBody(method) && body == "",
			Source:      "log",
		}
	}

	return nil
}

// DiscoverReplayStartCommand inspects the repository's own build/start files (Dockerfile,
// package.json, go.mod, Cargo.toml, pom.xml) to produce a shell command that builds (when needed)
// and launches the HTTP service in the sandbox on $PORT / $SERVER_PORT / $BIND.
func DiscoverReplayStartCommand(repoDir string) []string {
	// 1. Go service: build and run the discovered main package directly from source.
	if fileExists(filepath.Join(repoDir, "go.mod")) {
		if mainPkg := findGoMainPackage(repoDir); mainPkg != "" {
			return []string{"sh", "-c", fmt.Sprintf("go build -o /tmp/sentinel_replay_srv %s && exec /tmp/sentinel_replay_srv", shellQuote(mainPkg))}
		}
	}

	// 2. Rust binary service: cargo run from source (uses warm pod's cargo cache).
	if fileExists(filepath.Join(repoDir, "Cargo.toml")) && fileExists(filepath.Join(repoDir, "src", "main.rs")) {
		return []string{"sh", "-c", "cargo build --quiet && exec cargo run --quiet"}
	}

	// 3. Java Maven service: build jar (skip tests) and launch with -Dserver.port=$PORT.
	if fileExists(filepath.Join(repoDir, "pom.xml")) {
		return []string{"sh", "-c", "mvn -B -q -DskipTests package && JAR=$(ls target/*.jar 2>/dev/null | grep -v original | head -1) && exec java -Dserver.port=$PORT -jar \"$JAR\""}
	}

	// 4. Node / TypeScript service: build if package.json has a build script, then start.
	if pkgBytes, err := os.ReadFile(filepath.Join(repoDir, "package.json")); err == nil {
		var pkg struct {
			Scripts map[string]string `json:"scripts"`
		}
		if json.Unmarshal(pkgBytes, &pkg) == nil {
			if _, hasStart := pkg.Scripts["start"]; hasStart {
				if _, hasBuild := pkg.Scripts["build"]; hasBuild {
					return []string{"sh", "-c", "npm run build >/tmp/sentinel_build.log 2>&1 && exec npm start"}
				}
				return []string{"sh", "-c", "exec npm start"}
			}
			if _, hasDev := pkg.Scripts["dev"]; hasDev {
				return []string{"sh", "-c", "exec npm run dev"}
			}
		}
	}

	// 5. Dockerfile CMD / ENTRYPOINT (e.g. Python uvicorn/gunicorn/flask, Ruby, etc.).
	if b, err := os.ReadFile(filepath.Join(repoDir, "Dockerfile")); err == nil {
		var cmdLine string
		for _, raw := range strings.Split(string(b), "\n") {
			line := strings.TrimSpace(raw)
			upper := strings.ToUpper(line)
			if strings.HasPrefix(upper, "CMD ") {
				cmdLine = strings.TrimSpace(line[4:])
			} else if cmdLine == "" && strings.HasPrefix(upper, "ENTRYPOINT ") {
				cmdLine = strings.TrimSpace(line[11:])
			}
		}
		if cmdLine != "" {
			var parts []string
			if strings.HasPrefix(cmdLine, "[") && strings.HasSuffix(cmdLine, "]") {
				var arr []string
				if json.Unmarshal([]byte(cmdLine), &arr) == nil && len(arr) > 0 {
					parts = arr
				}
			}
			if len(parts) > 0 {
				joined := strings.Join(parts, " ")
				joined = rePortFlag.ReplaceAllString(joined, "$1 $PORT")
				return []string{"sh", "-c", "exec " + joined}
			}
			cmdLine = rePortFlag.ReplaceAllString(cmdLine, "$1 $PORT")
			return []string{"sh", "-c", cmdLine}
		}
	}

	return nil
}

func findGoMainPackage(repoDir string) string {
	if fileExists(filepath.Join(repoDir, "main.go")) {
		return "."
	}
	entries, err := os.ReadDir(filepath.Join(repoDir, "cmd"))
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IsDir() && fileExists(filepath.Join(repoDir, "cmd", e.Name(), "main.go")) {
			return "./cmd/" + e.Name()
		}
	}
	return ""
}

// BuildHTTPReplayScript constructs a portable shell replay script that starts the service
// on an ephemeral localhost port, waits for readiness without requiring curl, replays the
// captured/logged HTTP request, prints status + body essence + server logs, and exits
// non-zero when the server returns >= 500, times out, or crashes.
func BuildHTTPReplayScript(startCmd []string, req *CapturedRequest) []string {
	if len(startCmd) == 0 || req == nil {
		return nil
	}
	var quotedStart []string
	for _, a := range startCmd {
		quotedStart = append(quotedStart, shellQuote(a))
	}
	bodyToSend := req.Body
	bodyNote := ""
	if bodyToSend == "" && methodTakesBody(req.Method) {
		bodyToSend = "{}"
		bodyNote = "echo 'NOTE: HTTP request body was not captured by telemetry/logs; replaying with empty JSON {}'"
	}
	script := fmt.Sprintf(`set -u
PORT=18943
export PORT=$PORT
export SERVER_PORT=$PORT
export BIND="0.0.0.0:$PORT"
%s
(%s) >/tmp/sentinel_srv.log 2>&1 &
SRV_PID=$!
trap 'kill $SRV_PID 2>/dev/null || true' EXIT

# Wait up to 25s for the server to listen on localhost:$PORT (portable across images without curl).
READY=0
for i in $(seq 1 25); do
  if ! kill -0 $SRV_PID 2>/dev/null; then
    echo "server exited prematurely"
    tail -n 60 /tmp/sentinel_srv.log
    exit 2
  fi
  if command -v curl >/dev/null 2>&1; then
    curl -sS --max-time 1 "http://127.0.0.1:$PORT/" >/dev/null 2>&1 && READY=1 && break
  elif command -v python3 >/dev/null 2>&1; then
    python3 -c "import socket; s=socket.create_connection(('127.0.0.1', $PORT), 1); s.close()" 2>/dev/null && READY=1 && break
  elif command -v node >/dev/null 2>&1; then
    node -e "const n=require('net'); const s=n.connect($PORT,'127.0.0.1',()=>{s.end();process.exit(0)}); s.on('error',()=>process.exit(1)); setTimeout(()=>process.exit(1),1000)" 2>/dev/null && READY=1 && break
  elif command -v wget >/dev/null 2>&1; then
    wget -q -T 1 -O /dev/null "http://127.0.0.1:$PORT/" >/dev/null 2>&1 && READY=1 && break
  else
    (echo >/dev/tcp/127.0.0.1/$PORT) >/dev/null 2>&1 && READY=1 && break
  fi
  sleep 1
done

if [ "$READY" -ne 1 ]; then
  echo "server did not become ready on port $PORT within 25s"
  tail -n 60 /tmp/sentinel_srv.log
  exit 2
fi

METHOD=%s
REQ_PATH=%s
REQ_BODY=%s
URL="http://127.0.0.1:$PORT$REQ_PATH"
CODE="000"

if command -v curl >/dev/null 2>&1; then
  if [ -n "$REQ_BODY" ]; then
    CODE=$(curl -sS --max-time 15 -o /tmp/sentinel_replay_body -w '%%{http_code}' -X "$METHOD" -H 'Content-Type: application/json' -d "$REQ_BODY" "$URL" || echo "000")
  else
    CODE=$(curl -sS --max-time 15 -o /tmp/sentinel_replay_body -w '%%{http_code}' -X "$METHOD" "$URL" || echo "000")
  fi
elif command -v python3 >/dev/null 2>&1; then
  CODE=$(python3 - "$METHOD" "$URL" "$REQ_BODY" <<'PY'
import sys, urllib.request, urllib.error
method, url, body = sys.argv[1], sys.argv[2], sys.argv[3]
data = body.encode('utf-8') if body else None
hdrs = {'Content-Type': 'application/json'} if data is not None else {}
req = urllib.request.Request(url, data=data, headers=hdrs, method=method)
try:
    with urllib.request.urlopen(req, timeout=15) as resp:
        open('/tmp/sentinel_replay_body', 'wb').write(resp.read()[:4096])
        print(resp.status)
except urllib.error.HTTPError as e:
    open('/tmp/sentinel_replay_body', 'wb').write(e.read()[:4096])
    print(e.code)
except Exception as e:
    open('/tmp/sentinel_replay_body', 'w').write(str(e))
    print('000')
PY
)
elif command -v node >/dev/null 2>&1; then
  CODE=$(node -e '
const fs=require("fs");
const [method,url,body]=process.argv.slice(1);
const opts={method, signal: AbortSignal.timeout(15000)};
if (body) { opts.headers={"Content-Type":"application/json"}; opts.body=body; }
fetch(url, opts).then(async r=>{ fs.writeFileSync("/tmp/sentinel_replay_body", (await r.text()).slice(0,4096)); console.log(r.status); }).catch(e=>{ fs.writeFileSync("/tmp/sentinel_replay_body", String(e)); console.log("000"); });
' "$METHOD" "$URL" "$REQ_BODY")
elif command -v wget >/dev/null 2>&1; then
  CODE=$(wget -S -T 15 -O /tmp/sentinel_replay_body "$URL" 2>&1 | awk '/HTTP\//{c=$2} END{print c+0}')
fi

echo "SENTINEL_REPLAY_HTTP $METHOD $REQ_PATH -> HTTP $CODE"
head -c 500 /tmp/sentinel_replay_body 2>/dev/null || true
echo ""
echo "--- server log tail ---"
tail -n 40 /tmp/sentinel_srv.log 2>/dev/null || true

if [ "$CODE" -eq 0 ] || [ "$CODE" -ge 500 ]; then
  exit 1
fi
exit 0`, bodyNote, strings.Join(quotedStart, " "), shellQuote(req.Method), shellQuote(req.Path), shellQuote(bodyToSend))
	return []string{"sh", "-c", script}
}

// TryDeterministicReplay runs the HTTP replay script in the sandbox against BASE.
// Returns (repro, "") when the replay genuinely reproduces a 5xx/crash/timeout on BASE,
// or (nil, reason) when Stage 0 cannot deterministically reproduce (so Stage 2 takes over).
func TryDeterministicReplay(
	ctx context.Context,
	inc core.Incident,
	rawLogs string,
	failID failureid.FailureIdentity,
	repoDir string,
	runSandbox func(ctx context.Context, cmd []string) (int, string, error),
) (*DeterministicRepro, string) {
	req := ExtractFailingRequest(inc, rawLogs, failID)
	if req == nil {
		return nil, "no failing HTTP request evidence captured in signals or logs"
	}
	if runSandbox == nil {
		return nil, "no sandbox runner available for Stage 0 replay"
	}
	startCmd := DiscoverReplayStartCommand(repoDir)
	if len(startCmd) == 0 {
		return nil, "no runnable local start command discovered in repository"
	}
	replayCmd := BuildHTTPReplayScript(startCmd, req)
	exitCode, out, err := runSandbox(ctx, replayCmd)
	if err != nil {
		return nil, fmt.Sprintf("replay execution error: %v", err)
	}
	if exitCode == 0 {
		note := ""
		if req.BodyMissing {
			note = " (request body not captured by telemetry; sent {})"
		}
		return nil, fmt.Sprintf("replay of %s %s succeeded (HTTP <500) on base%s; requires richer state/unit repro", req.Method, req.Path, note)
	}
	if exitCode == 2 || strings.Contains(out, "server exited prematurely") || strings.Contains(out, "did not become ready on port") {
		return nil, fmt.Sprintf("service could not start standalone in sandbox for %s %s: %s", req.Method, req.Path, ExtractSalientFailure(out, 400))
	}
	return &DeterministicRepro{
		Kind:       "http_replay",
		Request:    req,
		Command:    replayCmd,
		BaseExit:   exitCode,
		BaseOutput: out,
	}, ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}
