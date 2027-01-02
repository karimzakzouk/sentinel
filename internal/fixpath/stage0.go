package fixpath

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/karimzakzouk/sentinel/internal/discovery"
	"github.com/karimzakzouk/sentinel/internal/failureid"
	"github.com/karimzakzouk/sentinel/internal/llm"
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
	reLogHTTPReq     = regexp.MustCompile(`\b(GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS)\s+(/[A-Za-z0-9_./?&=%{}:-]+)`)
	reLogHTTPCode    = regexp.MustCompile(`(?i)(?:status[=: ]+|HTTP/\d\.\d\s+|->\s*)([45]\d{2})\b`)
	reJSONPayload    = regexp.MustCompile(`(?i)(?:body|payload|request)[=: ]+(\{[^\r\n]{2,500}\})`)
	reOutboundClient = regexp.MustCompile(`(?i)(?:request for|calling|upstream|client|outbound)\s+["']?https?://`)
	rePortFlagInline = regexp.MustCompile(`(--port|-p)(?:=|\s+)\d+`)
	reDigitsOnly     = regexp.MustCompile(`^\d+$`)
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
// route mentions in signal messages, synthetic probe URLs, FailureIdentity, or raw inbound
// access/error logs. Evidence is ranked: a server-side failing route (eBPF/metric labels, or
// "METHOD /route" in a signal message) beats a synthetic probe URL, because probe failures are
// often a symptom (the pod crashed or stopped answering) of a failure on an application route.
func ExtractFailingRequest(inc core.Incident, rawLogs string, failID failureid.FailureIdentity) *CapturedRequest {
	var probeReq *CapturedRequest
	var msgReq *CapturedRequest
	for _, s := range inc.Signals {
		route := firstNonEmpty(s.Labels["http.route"], s.Labels["route"], s.Labels["url.path"], s.Labels["path"])
		if route != "" && strings.HasPrefix(route, "/") {
			method := strings.ToUpper(firstNonEmpty(s.Labels["http.method"], s.Labels["method"], "GET"))
			status := signalStatus(s, failID)
			src := "signal"
			if strings.Contains(strings.ToLower(s.Name), "ebpf") || s.Labels["source"] == "ebpf" {
				src = "ebpf"
			}
			return buildCaptured(method, route, status, s.Labels["http.body"], rawLogs, src)
		}
		if msgReq == nil && s.Kind != core.SignalProbeFailure {
			if m := reLogHTTPReq.FindStringSubmatch(s.Message); len(m) == 3 && !reOutboundClient.MatchString(s.Message) && !strings.Contains(s.Message, "http://") && !strings.Contains(s.Message, "https://") {
				msgReq = buildCaptured(strings.ToUpper(m[1]), m[2], signalStatus(s, failID), "", rawLogs, "signal_message")
			}
		}
		if probeReq == nil {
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
	if probeReq != nil {
		return probeReq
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

// formatStartShellCommand renders a ReplayRecipe's StartCommand into a POSIX shell fragment.
// Rewrites explicit --port <N> / -p <N> flags to use the runtime "$PORT" variable (unquoted
// inside double quotes so the shell expands it cleanly) and handles sh -c scripts verbatim.
func formatStartShellCommand(startCmd []string) string {
	if len(startCmd) == 0 {
		return ""
	}
	if len(startCmd) == 3 && (startCmd[0] == "sh" || startCmd[0] == "/bin/sh" || startCmd[0] == "bash" || startCmd[0] == "/bin/bash") && startCmd[1] == "-c" {
		body := rePortFlagInline.ReplaceAllString(startCmd[2], "$1 $PORT")
		return body
	}
	var parts []string
	for i := 0; i < len(startCmd); i++ {
		tok := startCmd[i]
		if (tok == "--port" || tok == "-p") && i+1 < len(startCmd) && reDigitsOnly.MatchString(startCmd[i+1]) {
			parts = append(parts, tok, `"$PORT"`)
			i++
			continue
		}
		if strings.HasPrefix(tok, "--port=") && reDigitsOnly.MatchString(strings.TrimPrefix(tok, "--port=")) {
			parts = append(parts, `--port="$PORT"`)
			continue
		}
		if strings.HasPrefix(tok, "-p=") && reDigitsOnly.MatchString(strings.TrimPrefix(tok, "-p=")) {
			parts = append(parts, `-p="$PORT"`)
			continue
		}
		parts = append(parts, shellQuote(tok))
	}
	return "exec " + strings.Join(parts, " ")
}

func renderEnvExports(env map[string]string) string {
	if len(env) == 0 {
		return ""
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		// Never override dynamic replay port vars with static Dockerfile/Deployment defaults.
		switch k {
		case "PORT", "SERVER_PORT", "HEALTH_PORT", "BIND":
			continue
		}
		if k == "" {
			continue
		}
		fmt.Fprintf(&b, "export %s=%s\n", k, shellQuote(env[k]))
	}
	return b.String()
}

func renderBuildSteps(buildCmds [][]string) string {
	if len(buildCmds) == 0 {
		return ""
	}
	var b strings.Builder
	for _, cmd := range buildCmds {
		if len(cmd) == 0 {
			continue
		}
		var line string
		if len(cmd) == 3 && (cmd[0] == "sh" || cmd[0] == "/bin/sh") && cmd[1] == "-c" {
			line = cmd[2]
		} else {
			var q []string
			for _, tok := range cmd {
				q = append(q, shellQuote(tok))
			}
			line = strings.Join(q, " ")
		}
		fmt.Fprintf(&b, "(%s) >/tmp/sentinel_build.log 2>&1 || { echo 'build step failed: %s'; tail -n 50 /tmp/sentinel_build.log; exit 2; }\n", line, strings.ReplaceAll(line, "'", ""))
	}
	return b.String()
}

// BuildHTTPReplayScript constructs a portable shell replay script from a discovered ReplayRecipe.
// It runs any derived build steps, starts the service on an ephemeral localhost port, waits for
// TCP/HTTP readiness without requiring curl, replays the captured/logged HTTP request, and exits
// non-zero when the server returns >= 500, times out, or crashes.
func BuildHTTPReplayScript(replay *discovery.ReplayRecipe, req *CapturedRequest) []string {
	if replay == nil || len(replay.StartCommand) == 0 || req == nil {
		return nil
	}
	startLine := formatStartShellCommand(replay.StartCommand)
	envBlock := renderEnvExports(replay.Env)
	buildBlock := renderBuildSteps(replay.BuildCommands)
	healthPath := replay.HealthPath
	if healthPath == "" {
		healthPath = "/"
	}

	bodyToSend := req.Body
	bodyNote := ""
	if bodyToSend == "" && methodTakesBody(req.Method) {
		bodyToSend = "{}"
		bodyNote = "echo 'NOTE: HTTP request body was not captured by telemetry/logs; replaying with empty JSON {}'"
	}

	script := fmt.Sprintf(`set -u
export PATH="$PWD/.sentinel-bin:$PATH"
PORT=18943
%sexport PORT=$PORT
export SERVER_PORT=$PORT
export HEALTH_PORT=$PORT
export BIND="0.0.0.0:$PORT"
%s%s
(%s) >/tmp/sentinel_srv.log 2>&1 &
SRV_PID=$!
trap 'kill $SRV_PID 2>/dev/null || true' EXIT

# Wait up to 35s for the server to listen on localhost:$PORT (portable across images without curl).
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
  elif command -v wget >/dev/null 2>&1; then
    wget -q -T 1 -O /dev/null "http://127.0.0.1:$PORT%s" >/dev/null 2>&1 && READY=1 && break
  else
    (echo >/dev/tcp/127.0.0.1/$PORT) >/dev/null 2>&1 && READY=1 && break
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
  CODE=$(wget -S -T 15 -O /tmp/sentinel_replay_body "$URL" 2>&1 | awk '/HTTP//{c=$2} END{print c+0}')
fi

echo "SENTINEL_REPLAY_HTTP $METHOD $REQ_PATH -> HTTP $CODE"
head -c 500 /tmp/sentinel_replay_body 2>/dev/null || true
echo ""
echo "--- server log tail ---"
tail -n 40 /tmp/sentinel_srv.log 2>/dev/null || true

if [ "$CODE" -eq 0 ] || [ "$CODE" -ge 500 ]; then
  exit 1
fi
exit 0`, envBlock, buildBlock, bodyNote, startLine, healthPath, healthPath, shellQuote(req.Method), shellQuote(req.Path), shellQuote(bodyToSend))
	return []string{"sh", "-c", script}
}

// BuildReplayVerifyScript verifies empirically that a proposed ReplayRecipe builds, stays alive,
// and accepts connections on the discovered port (or responds on HealthPath).
func BuildReplayVerifyScript(replay *discovery.ReplayRecipe) []string {
	if replay == nil || len(replay.StartCommand) == 0 {
		return nil
	}
	startLine := formatStartShellCommand(replay.StartCommand)
	envBlock := renderEnvExports(replay.Env)
	buildBlock := renderBuildSteps(replay.BuildCommands)
	healthPath := replay.HealthPath
	if healthPath == "" {
		healthPath = "/"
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
for i in $(seq 1 30); do
  if ! kill -0 $SRV_PID 2>/dev/null; then
    echo "server exited prematurely"
    tail -n 40 /tmp/sentinel_srv.log
    exit 2
  fi
  if command -v curl >/dev/null 2>&1; then
    curl -sS --max-time 1 "http://127.0.0.1:$PORT%s" >/dev/null 2>&1 && echo "REPLAY_VERIFY_OK" && exit 0
  elif command -v python3 >/dev/null 2>&1; then
    python3 -c "import socket; s=socket.create_connection(('127.0.0.1', $PORT), 1); s.close()" 2>/dev/null && echo "REPLAY_VERIFY_OK" && exit 0
  elif command -v node >/dev/null 2>&1; then
    node -e "const n=require('net'); const s=n.connect($PORT,'127.0.0.1',()=>{s.end();process.exit(0)}); s.on('error',()=>process.exit(1)); setTimeout(()=>process.exit(1),1000)" 2>/dev/null && echo "REPLAY_VERIFY_OK" && exit 0
  elif command -v wget >/dev/null 2>&1; then
    wget -q -T 1 -O /dev/null "http://127.0.0.1:$PORT%s" >/dev/null 2>&1 && echo "REPLAY_VERIFY_OK" && exit 0
  else
    (echo >/dev/tcp/127.0.0.1/$PORT) >/dev/null 2>&1 && echo "REPLAY_VERIFY_OK" && exit 0
  fi
  sleep 1
done
echo "server did not become ready on port $PORT within 30s"
tail -n 40 /tmp/sentinel_srv.log
exit 2`, envBlock, buildBlock, startLine, healthPath, healthPath)
	return []string{"sh", "-c", script}
}

// proposeAndVerifyReplayWithLLM asks the LLM to propose a build+start recipe from repository
// evidence (CI configs, Makefile, README, scripts, manifests) and empirically verifies it in
// the sandbox (process stays up and discovered port accepts connections).
func proposeAndVerifyReplayWithLLM(
	ctx context.Context,
	prov llm.Provider,
	repoDir string,
	runSandbox func(ctx context.Context, cmd []string) (int, string, error),
) *discovery.ReplayRecipe {
	if prov == nil || runSandbox == nil || repoDir == "" {
		return nil
	}
	bundle, err := discovery.GatherEvidence(repoDir)
	if err != nil || len(bundle.Files) == 0 {
		return nil
	}
	var ev strings.Builder
	total := 0
	for _, f := range bundle.Files {
		chunk := f.Content
		if len(chunk) > 2000 {
			chunk = chunk[:2000] + "\n... (truncated)"
		}
		if total+len(chunk) > 10000 {
			break
		}
		fmt.Fprintf(&ev, "--- %s ---\n%s\n", f.Path, chunk)
		total += len(chunk)
	}
	prompt := fmt.Sprintf(`From the repository evidence below, determine how to build (if needed) and start this HTTP service locally in a sandbox where PORT, SERVER_PORT, and BIND env vars are set.
Return ONLY a JSON object with this exact schema:
{"build_commands":[["sh","-c","..."]],"start_command":["..."],"env":{},"port":8080,"health_path":"/health"}

Repository evidence:
%s`, ev.String())

	resp, err := prov.Chat(ctx, llm.ChatRequest{
		Messages: []llm.Message{
			{Role: "system", Content: "You extract exact build and run commands from repository evidence. Return valid JSON only."},
			{Role: "user", Content: prompt},
		},
		Temperature: 0,
	})
	if err != nil {
		return nil
	}
	raw := strings.TrimSpace(resp.Message.Content)
	if s := strings.IndexByte(raw, '{'); s >= 0 {
		if e := strings.LastIndexByte(raw, '}'); e > s {
			raw = raw[s : e+1]
		}
	}
	var proposed discovery.ReplayRecipe
	if json.Unmarshal([]byte(raw), &proposed) != nil || len(proposed.StartCommand) == 0 {
		return nil
	}
	proposed.Source = "llm_verified"
	if proposed.Port <= 0 {
		proposed.Port = 8080
	}
	if proposed.HealthPath == "" {
		proposed.HealthPath = "/health"
	}
	verifyCmd := BuildReplayVerifyScript(&proposed)
	exitCode, out, vErr := runSandbox(ctx, verifyCmd)
	if vErr != nil || exitCode != 0 || !strings.Contains(out, "REPLAY_VERIFY_OK") {
		return nil
	}
	proposed.Verified = true
	return &proposed
}

// TryDeterministicReplay runs the HTTP replay script in the sandbox against BASE.
// Primary source: the service's live workload pod spec + parsed Dockerfile (cached on FrozenRecipe).
// Secondary fallback: LLM-proposed start command from repo evidence, empirically verified and cached.
// Returns (repro, "") when the replay genuinely reproduces a 5xx/crash/timeout on BASE,
// or (nil, reason) when Stage 0 cannot deterministically reproduce (so Stage 2 takes over).
func TryDeterministicReplay(
	ctx context.Context,
	prov llm.Provider,
	frozenRecipe *discovery.FrozenRecipe,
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

	var replay *discovery.ReplayRecipe
	if frozenRecipe != nil && frozenRecipe.ReplayRecipe != nil && len(frozenRecipe.ReplayRecipe.StartCommand) > 0 {
		replay = frozenRecipe.ReplayRecipe
	} else {
		var rtSpec *discovery.WorkloadRuntimeSpec
		if frozenRecipe != nil {
			rtSpec = frozenRecipe.RuntimeSpec
		}
		replay = discovery.DeriveReplayRecipe(repoDir, rtSpec)
	}

	runReplay := func(r *discovery.ReplayRecipe) (int, string, []string, error) {
		cmd := BuildHTTPReplayScript(r, req)
		code, out, err := runSandbox(ctx, cmd)
		return code, out, cmd, err
	}

	var (
		exitCode  int
		out       string
		replayCmd []string
		err       error
	)

	if replay != nil {
		exitCode, out, replayCmd, err = runReplay(replay)
		if err == nil && exitCode != 2 && !strings.Contains(out, "server exited prematurely") && !strings.Contains(out, "did not become ready on port") && !strings.Contains(out, "build step failed:") {
			replay.Verified = true
			if frozenRecipe != nil {
				frozenRecipe.ReplayRecipe = replay
			}
		} else {
			// Primary Dockerfile/podSpec could not start standalone; fall back to LLM-proposed verified replay.
			if llmReplay := proposeAndVerifyReplayWithLLM(ctx, prov, repoDir, runSandbox); llmReplay != nil {
				if frozenRecipe != nil {
					frozenRecipe.ReplayRecipe = llmReplay
				}
				replay = llmReplay
				exitCode, out, replayCmd, err = runReplay(replay)
			}
		}
	} else {
		// No Dockerfile or podSpec start command; use LLM-proposed empirically verified replay.
		if llmReplay := proposeAndVerifyReplayWithLLM(ctx, prov, repoDir, runSandbox); llmReplay != nil {
			if frozenRecipe != nil {
				frozenRecipe.ReplayRecipe = llmReplay
			}
			replay = llmReplay
			exitCode, out, replayCmd, err = runReplay(replay)
		} else {
			return nil, "no runnable start command discovered from pod spec, Dockerfile, or repo evidence"
		}
	}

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
	if exitCode == 2 || strings.Contains(out, "server exited prematurely") || strings.Contains(out, "did not become ready on port") || strings.Contains(out, "build step failed:") {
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

func signalStatus(s core.Signal, failID failureid.FailureIdentity) int {
	status := 0
	if sc := firstNonEmpty(s.Labels["http.status_code"], s.Labels["http.status"], s.Labels["status_code"], s.Labels["status"]); sc != "" {
		status, _ = strconv.Atoi(sc)
	}
	if status == 0 {
		if m := reLogHTTPCode.FindStringSubmatch(s.Message); len(m) == 2 {
			status, _ = strconv.Atoi(m[1])
		}
	}
	if status == 0 {
		status = failID.HTTPStatus
	}
	return status
}

func buildCaptured(method, route string, status int, body, rawLogs, src string) *CapturedRequest {
	body = strings.TrimSpace(body)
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
