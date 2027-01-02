package fixpath

import (
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/karimzakzouk/sentinel/internal/discovery"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

type OutboundFaultSpec struct {
	EnvKeys    []string
	Kind       string // "timeout" | "status"
	StatusCode int
	DelaySec   int
}

var reOutboundStatus = regexp.MustCompile(`(?i)(?:rate[_ -]?limit(?:ed)?|too many requests|status[=: ]+)(429|502|503|504)\b`)

func DiscoverOutboundFaultStub(inc core.Incident, rawLogs string, replay *discovery.ReplayRecipe) *OutboundFaultSpec {
	if replay == nil || len(replay.Env) == 0 {
		return nil
	}
	var envKeys []string
	for k, v := range replay.Env {
		u, err := url.Parse(strings.TrimSpace(v))
		if err != nil || u.Scheme != "http" || u.Host == "" {
			continue
		}
		host := strings.ToLower(u.Hostname())
		if host == "localhost" || host == "127.0.0.1" || host == "0.0.0.0" || host == "::1" {
			continue
		}
		envKeys = append(envKeys, k)
	}
	if len(envKeys) == 0 {
		return nil
	}
	sort.Strings(envKeys)

	var ev strings.Builder
	ev.WriteString(rawLogs)
	for _, s := range inc.Signals {
		ev.WriteByte('\n')
		ev.WriteString(s.Message)
	}
	low := strings.ToLower(ev.String())

	if strings.Contains(low, "timed out") || strings.Contains(low, "readtimeout") || strings.Contains(low, "deadline exceeded") {
		return &OutboundFaultSpec{EnvKeys: envKeys, Kind: "timeout", DelaySec: 8}
	}
	if strings.Contains(low, "rate_limited") || strings.Contains(low, "too many requests") || strings.Contains(low, "429") {
		return &OutboundFaultSpec{EnvKeys: envKeys, Kind: "status", StatusCode: 429}
	}
	if m := reOutboundStatus.FindStringSubmatch(low); len(m) == 2 {
		if code, err := strconv.Atoi(m[1]); err == nil && code >= 400 {
			return &OutboundFaultSpec{EnvKeys: envKeys, Kind: "status", StatusCode: code}
		}
	}
	return nil
}

func renderOutboundStubShell(spec *OutboundFaultSpec) string {
	if spec == nil || len(spec.EnvKeys) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("STUB_PID=\"\"\nSTUB_PORT=18944\n")
	if spec.Kind == "timeout" {
		delay := spec.DelaySec
		if delay <= 0 || delay > 10 {
			delay = 8
		}
		fmt.Fprintf(&b, "if command -v python3 >/dev/null 2>&1; then\n"+
			"  python3 -c 'import time,http.server\n"+
			"class H(http.server.BaseHTTPRequestHandler):\n"+
			" def _r(s): time.sleep(%d); s.send_response(504); s.end_headers()\n"+
			" do_GET=do_POST=do_PUT=do_PATCH=do_DELETE=_r\n"+
			" def log_message(s,*a): pass\n"+
			"http.server.ThreadingHTTPServer((\"127.0.0.1\",%d),H).serve_forever()' >/dev/null 2>&1 &\n"+
			"  STUB_PID=$!\nfi\n", delay, 18944)
	} else if spec.Kind == "status" && spec.StatusCode >= 400 {
		fmt.Fprintf(&b, "if command -v python3 >/dev/null 2>&1; then\n"+
			"  python3 -c 'import http.server\n"+
			"class H(http.server.BaseHTTPRequestHandler):\n"+
			" def _r(s): s.send_response(%d); s.send_header(\"Content-Type\",\"application/json\"); s.end_headers(); s.wfile.write(b\"{\\\"error\\\":\\\"upstream_fault\\\"}\")\n"+
			" do_GET=do_POST=do_PUT=do_PATCH=do_DELETE=_r\n"+
			" def log_message(s,*a): pass\n"+
			"http.server.ThreadingHTTPServer((\"127.0.0.1\",%d),H).serve_forever()' >/dev/null 2>&1 &\n"+
			"  STUB_PID=$!\nfi\n", spec.StatusCode, 18944)
	} else {
		return ""
	}
	b.WriteString("if [ -n \"$STUB_PID\" ]; then\n")
	for _, k := range spec.EnvKeys {
		fmt.Fprintf(&b, "  export %s=\"http://127.0.0.1:$STUB_PORT\"\n", k)
	}
	b.WriteString("fi\n")
	return b.String()
}
