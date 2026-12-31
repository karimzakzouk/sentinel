package redact

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

type rule struct {
	name string
	re   *regexp.Regexp
	repl string
}

var defaultRules = []rule{
	{
		name: "pem_private_key",
		re:   regexp.MustCompile("(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----"),
		repl: "[REDACTED:PRIVATE_KEY]",
	},
	{
		name: "bearer_token",
		re:   regexp.MustCompile(`(?i)(authorization\s*[:=]\s*bearer\s+)[A-Za-z0-9._~+/=-]{8,}`),
		repl: "${1}[REDACTED:BEARER]",
	},
	{
		name: "github_token",
		re:   regexp.MustCompile(`\b(gh[pousr]_[A-Za-z0-9_]{20,}|github_pat_[A-Za-z0-9_]{20,})\b`),
		repl: "[REDACTED:GITHUB_TOKEN]",
	},
	{
		name: "aws_access_key",
		re:   regexp.MustCompile(`\b(AKIA|ASIA)[0-9A-Z]{16}\b`),
		repl: "[REDACTED:AWS_KEY]",
	},
	{
		name: "openai_anthropic_key",
		re:   regexp.MustCompile(`\b(sk-(?:proj-|ant-)?[A-Za-z0-9_-]{20,})\b`),
		repl: "[REDACTED:API_KEY]",
	},
	{
		name: "slack_token",
		re:   regexp.MustCompile(`\b(xox[baprs]-[A-Za-z0-9-]{10,})\b`),
		repl: "[REDACTED:SLACK_TOKEN]",
	},
	{
		name: "jwt",
		re:   regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`),
		repl: "[REDACTED:JWT]",
	},
	{
		name: "dsn_password",
		re:   regexp.MustCompile(`((?:postgres|postgresql|mysql|redis|mongodb|amqp)://[^:/\s]+:)([^@\s]+)(@)`),
		repl: "${1}[REDACTED:PASSWORD]${3}",
	},
	{
		name: "kv_secret",
		re:   regexp.MustCompile(`(?i)(\b(?:password|passwd|secret|api_key|apikey|access_token|private_key|client_secret)\b\s*[:=]\s*["']?)([^\s"',;}{\]]{6,})(["']?)`),
		repl: "${1}[REDACTED:SECRET]${3}",
	},
}

func Text(s string) string {
	out := s
	for _, r := range defaultRules {
		out = r.re.ReplaceAllString(out, r.repl)
	}
	return out
}

func HashValue(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func HashMap(data map[string][]byte) map[string]string {
	out := make(map[string]string, len(data))
	for k, v := range data {
		out[k] = HashValue(v)
	}
	return out
}

func FrameUntrusted(source, raw string) string {
	clean := Text(raw)
	clean = strings.ReplaceAll(clean, "</untrusted_data>", "&lt;/untrusted_data&gt;")
	return fmt.Sprintf("<untrusted_data source=%q>\n%s\n</untrusted_data>", source, clean)
}
