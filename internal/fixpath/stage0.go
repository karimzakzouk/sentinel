package fixpath

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/karimzakzouk/sentinel/internal/failureid"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

// CapturedRequest represents a failing HTTP request extracted from eBPF telemetry or logs.
type CapturedRequest struct {
	Method     string
	Path       string
	StatusCode int
	Body       string
	Source     string // "ebpf" | "signal" | "log"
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
	reLogHTTPReq  = regexp.MustCompile(`\b(GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS)\s+(/[A-Za-z0-9_./?&=%{}:-]+)`)
	reLogHTTPCode = regexp.MustCompile(`(?i)(?:status[=: ]+|HTTP/\d\.\d\s+|->\s*)([45]\d{2})\b`)
	reJSONPayload = regexp.MustCompile(`(?i)(?:body|payload|request)[=: ]+(\{[^\r\n]{2,500}\})`)
)

// ExtractFailingRequest extracts a deterministic HTTP request from eBPF signal labels,
// FailureIdentity, or raw error logs.
func ExtractFailingRequest(inc core.Incident, rawLogs string, failID failureid.FailureIdentity) *CapturedRequest {
	// 1. Prefer structured eBPF / signal labels first.
	for _, s := range inc.Signals {
		route := firstNonEmpty(s.Labels["http.route"], s.Labels["route"], s.Labels["url.path"], s.Labels["path"])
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
		src := "signal"
		if strings.Contains(strings.ToLower(s.Name), "ebpf") || s.Labels["source"] == "ebpf" {
			src = "ebpf"
		}
		return &CapturedRequest{
			Method:     method,
			Path:       route,
			StatusCode: status,
			Body:       s.Labels["http.body"],
			Source:     src,
		}
	}

	// 2. Fallback to FailureIdentity extracted route.
	if failID.HTTPRoute != "" {
		parts := strings.Fields(failID.HTTPRoute)
		if len(parts) == 2 && strings.HasPrefix(parts[1], "/") {
			body := ""
			if m := reJSONPayload.FindStringSubmatch(rawLogs); len(m) == 2 {
				body = m[1]
			}
			return &CapturedRequest{
				Method:     strings.ToUpper(parts[0]),
				Path:       parts[1],
				StatusCode: failID.HTTPStatus,
				Body:       body,
				Source:     "log",
			}
		}
	}

	// 3. Scan raw logs for a failing HTTP method + path.
	for _, line := range strings.Split(rawLogs, "\n") {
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
		body := ""
		if bm := reJSONPayload.FindStringSubmatch(line); len(bm) == 2 {
			body = bm[1]
		}
		return &CapturedRequest{
			Method:     strings.ToUpper(m[1]),
			Path:       m[2],
			StatusCode: status,
			Body:       body,
			Source:     "log",
		}
	}

	return nil
}

// DiscoverReplayStartCommand inspects a repository's Dockerfile (if present) for a runnable
// CMD/ENTRYPOINT that can be launched locally inside the sandbox for deterministic HTTP replay.
// Returns nil when no self-contained start command is discoverable.
func DiscoverReplayStartCommand(repoDir string) []string {
	b, err := os.ReadFile(filepath.Join(repoDir, "Dockerfile"))
	if err != nil {
		return nil
	}
	var cmdLine string
	for _, raw := range strings.Split(string(b), "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(strings.ToUpper(line), "CMD ") {
			cmdLine = strings.TrimSpace(line[4:])
		}
	}
	if cmdLine == "" {
		return nil
	}
	// Parse JSON array form: CMD ["python", "app.py"]
	if strings.HasPrefix(cmdLine, "[") && strings.HasSuffix(cmdLine, "]") {
		inner := strings.TrimSpace(cmdLine[1 : len(cmdLine)-1])
		var out []string
		for _, tok := range strings.Split(inner, ",") {
			tok = strings.Trim(strings.TrimSpace(tok), "\"'")
			if tok != "" {
				out = append(out, tok)
			}
		}
		return out
	}
	return []string{"sh", "-c", cmdLine}
}

// BuildHTTPReplayScript constructs a self-contained shell replay command that starts the service
// on an ephemeral localhost port, waits briefly for readiness, replays the exact failing HTTP request,
// and exits non-zero when the server returns >= 500 or crashes (failing on base, passing once fixed).
func BuildHTTPReplayScript(startCmd []string, req *CapturedRequest) []string {
	if len(startCmd) == 0 || req == nil {
		return nil
	}
	var quotedStart []string
	for _, a := range startCmd {
		quotedStart = append(quotedStart, shellQuote(a))
	}
	curlArgs := fmt.Sprintf("curl -sS -o /tmp/sentinel_replay_body -w '%%{http_code}' -X %s", shellQuote(req.Method))
	if req.Body != "" {
		curlArgs += fmt.Sprintf(" -H 'Content-Type: application/json' -d %s", shellQuote(req.Body))
	}
	script := fmt.Sprintf(`set -u
PORT=18943
export PORT=$PORT
(%s) >/tmp/sentinel_srv.log 2>&1 &
SRV_PID=$!
trap 'kill $SRV_PID 2>/dev/null || true' EXIT
for i in 1 2 3 4 5 6 7 8 9 10; do
  if ! kill -0 $SRV_PID 2>/dev/null; then
    echo "SENTINEL_REPLAY: server exited prematurely"
    cat /tmp/sentinel_srv.log
    exit 1
  fi
  if curl -s -o /dev/null http://127.0.0.1:$PORT/ 2>/dev/null; then
    break
  fi
  sleep 0.5
done
CODE=$(%s "http://127.0.0.1:$PORT%s" 2>/tmp/sentinel_curl.err || echo "000")
echo "SENTINEL_REPLAY: %s %s -> HTTP $CODE"
cat /tmp/sentinel_replay_body 2>/dev/null || true
echo ""
if [ "$CODE" = "000" ] || [ "$CODE" -ge 500 ]; then
  cat /tmp/sentinel_srv.log
  exit 1
fi
exit 0`, strings.Join(quotedStart, " "), curlArgs, req.Path, req.Method, req.Path)
	return []string{"sh", "-c", script}
}

// TryDeterministicReplay runs the HTTP replay script in the sandbox against BASE.
// Returns (repro, "") when the replay genuinely reproduces a 5xx/crash on BASE,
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
		return nil, fmt.Sprintf("replay of %s %s succeeded (HTTP <500) on base; requires richer state/unit repro", req.Method, req.Path)
	}
	if strings.Contains(out, "server exited prematurely") || strings.Contains(out, "HTTP 000") {
		return nil, "service could not start standalone in sealed sandbox (likely requires external dependencies)"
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
