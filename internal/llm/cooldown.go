package llm

import (
	"encoding/json"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var retryInMessage = regexp.MustCompile(`(?i)(?:try again|retry) in\s+([0-9]+(?:\.[0-9]+)?(?:ms|h|m|s)(?:[0-9]+(?:\.[0-9]+)?(?:ms|h|m|s))*)`)

type cooldownFields map[string]string

func normalizeCooldownKey(k string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(k)), "_", "-")
}

func collectCooldownFields(v any, out cooldownFields) {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			switch s := val.(type) {
			case string:
				out[normalizeCooldownKey(k)] = s
			case float64:
				out[normalizeCooldownKey(k)] = strconv.FormatFloat(s, 'f', -1, 64)
			default:
				collectCooldownFields(val, out)
			}
		}
	case []any:
		for _, item := range x {
			collectCooldownFields(item, out)
		}
	}
}

// rateLimitCooldown determines how long a rate-limited endpoint must wait.
// Explicit Retry-After wins; otherwise reset timestamps from headers or the JSON error body are used.
func rateLimitCooldown(h http.Header, raw []byte, now time.Time) time.Duration {
	if d := parseRetryAfter(h.Get("Retry-After"), now); d > 0 {
		return d
	}
	// Some providers report the cooldown only in milliseconds.
	if ms := strings.TrimSpace(h.Get("Retry-After-Ms")); ms != "" {
		if n, err := strconv.ParseFloat(ms, 64); err == nil && n > 0 {
			return time.Duration(n * float64(time.Millisecond))
		}
	}
	headers := cooldownFields{}
	for k, vals := range h {
		if len(vals) > 0 {
			headers[normalizeCooldownKey(k)] = vals[0]
		}
	}
	body := cooldownFields{}
	var parsed any
	if json.Unmarshal(raw, &parsed) == nil {
		collectCooldownFields(parsed, body)
	}
	if d := parseRetryAfter(body["retry-after"], now); d > 0 {
		return d
	}
	if d := resetCooldown(headers, now); d > 0 {
		return d
	}
	if d := resetCooldown(body, now); d > 0 {
		return d
	}
	if m := retryInMessage.FindSubmatch(raw); len(m) == 2 {
		if d, err := time.ParseDuration(string(m[1])); err == nil && d > 0 {
			return d
		}
	}
	return 0
}

func resetCooldown(f cooldownFields, now time.Time) time.Duration {
	for _, k := range []string{"x-ratelimit-reset", "ratelimit-reset", "reset-at", "resets-at"} {
		if d := parseReset(f[k], now); d > 0 {
			return d
		}
	}
	// Resource-specific limits (requests, tokens): wait until every exhausted resource resets.
	var limited time.Duration
	for _, resource := range []string{"requests", "tokens", "day", "daily", "minute"} {
		d := parseReset(f["x-ratelimit-reset-"+resource], now)
		if d <= 0 {
			continue
		}
		if rem := strings.TrimSpace(f["x-ratelimit-remaining-"+resource]); rem != "" {
			if n, err := strconv.ParseFloat(rem, 64); err == nil && n <= 0 && d > limited {
				limited = d
			}
		}
	}
	return limited
}

func parseReset(val string, now time.Time) time.Duration {
	val = strings.TrimSpace(val)
	if val == "" {
		return 0
	}
	if n, err := strconv.ParseFloat(val, 64); err == nil {
		if math.IsNaN(n) || math.IsInf(n, 0) || n <= 0 {
			return 0
		}
		var d time.Duration
		switch {
		case n >= 1e12: // Unix milliseconds
			d = time.UnixMilli(int64(n)).Sub(now)
		case n >= 1e9: // Unix seconds
			d = time.Unix(int64(n), 0).Sub(now)
		default: // delta seconds
			if n > float64(math.MaxInt64/int64(time.Second)) {
				return 0
			}
			d = time.Duration(n * float64(time.Second))
		}
		if d > 0 {
			return d
		}
		return 0
	}
	if t, err := time.Parse(time.RFC3339Nano, val); err == nil {
		if t.After(now) {
			return t.Sub(now)
		}
		return 0
	}
	if t, err := http.ParseTime(val); err == nil {
		if t.After(now) {
			return t.Sub(now)
		}
		return 0
	}
	if d, err := time.ParseDuration(val); err == nil && d > 0 {
		return d
	}
	return 0
}

// cooldownError preserves the cooldown deadline measured when the response arrived.
type cooldownError struct {
	error
	until time.Time
}

func (e *cooldownError) Unwrap() error { return e.error }
