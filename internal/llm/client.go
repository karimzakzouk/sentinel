package llm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/karimzakzouk/sentinel/internal/config"
)

type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type Message struct {
	Role       Role       `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
}

type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	// CachedPromptTokens is the subset of PromptTokens served from the provider's prompt cache.
	CachedPromptTokens int     `json:"cached_prompt_tokens,omitempty"`
	EstimatedUSD       float64 `json:"estimated_usd"`
}

type ChatRequest struct {
	Model       string    `json:"model"`
	Messages    []Message `json:"messages"`
	Tools       []ToolDef `json:"tools,omitempty"`
	Temperature float64   `json:"temperature,omitempty"`
	MaxTokens   int       `json:"max_tokens,omitempty"`
}

type ChatResponse struct {
	Message  Message `json:"message"`
	Usage    Usage   `json:"usage"`
	Endpoint string  `json:"endpoint,omitempty"`
	Model    string  `json:"model,omitempty"`
}

type Provider interface {
	Chat(ctx context.Context, req ChatRequest) (ChatResponse, error)
}

// ErrBudgetExceeded is returned when the configured token or USD budget is exhausted.
var ErrBudgetExceeded = errors.New("llm budget exceeded")

// AllEndpointsExhaustedError is returned when every configured LLM endpoint is rate-limited
// or temporarily unavailable, carrying the earliest time any endpoint will leave cooldown.
type AllEndpointsExhaustedError struct {
	NextRetryAt time.Time
	Reasons     []string
}

func (e *AllEndpointsExhaustedError) Error() string {
	return fmt.Sprintf("all LLM endpoints exhausted (next retry at %s): %s",
		e.NextRetryAt.UTC().Format(time.RFC3339), strings.Join(e.Reasons, "; "))
}

type BudgetTracker struct {
	mu            sync.Mutex
	onUsage       func()
	maxTokens     int
	maxUSD        float64
	usedTokens    int
	usedUSD       float64
	priceInPer1M  float64
	priceOutPer1M float64
}

func NewBudgetTracker(maxTokens int, maxUSD float64) *BudgetTracker {
	return &BudgetTracker{
		maxTokens:     maxTokens,
		maxUSD:        maxUSD,
		priceInPer1M:  3.0,
		priceOutPer1M: 15.0,
	}
}

func (b *BudgetTracker) Check() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.maxTokens > 0 && b.usedTokens >= b.maxTokens {
		return fmt.Errorf("%w: tokens (%d/%d)", ErrBudgetExceeded, b.usedTokens, b.maxTokens)
	}
	if b.maxUSD > 0 && b.usedUSD >= b.maxUSD {
		return fmt.Errorf("%w: cost ($%.4f/$%.4f)", ErrBudgetExceeded, b.usedUSD, b.maxUSD)
	}
	return nil
}

func (b *BudgetTracker) Record(u Usage) Usage {
	return b.RecordWithPricing(u, 0, 0, 0, false)
}

// usageCost computes USD cost, billing the cached subset of prompt tokens at the cached price.
func usageCost(u Usage, inP, outP, cachedP float64) float64 {
	cached := u.CachedPromptTokens
	if cached < 0 {
		cached = 0
	}
	if cached > u.PromptTokens {
		cached = u.PromptTokens
	}
	return (float64(u.PromptTokens-cached)/1e6)*inP + (float64(cached)/1e6)*cachedP + (float64(u.CompletionTokens)/1e6)*outP
}

// RecordWithPricing records token usage using dynamically discovered per-1M pricing when
// hasDiscoveredPricing is true (including $0.00 for free models), falling back to default pricing otherwise.
func (b *BudgetTracker) RecordWithPricing(u Usage, priceInPer1M, priceOutPer1M, cachedPricePer1M float64, hasDiscoveredPricing bool) Usage {
	if b == nil {
		return u
	}
	inP, outP := b.priceInPer1M, b.priceOutPer1M
	cachedP := inP
	if hasDiscoveredPricing {
		inP, outP = priceInPer1M, priceOutPer1M
		cachedP = cachedPricePer1M
	}
	cost := usageCost(u, inP, outP, cachedP)
	u.EstimatedUSD = cost
	b.mu.Lock()
	b.usedTokens += u.PromptTokens + u.CompletionTokens
	b.usedUSD += cost
	f := b.onUsage
	b.mu.Unlock()
	if f != nil {
		f()
	}
	return u
}

// RestoreUsage carries spend across durable deferred retries of the same incident.
func (b *BudgetTracker) RestoreUsage(tokens int, usd float64) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.usedTokens, b.usedUSD = tokens, usd
}

// OnUsage sets a callback invoked after usage is recorded. Set it before using the tracker.
func (b *BudgetTracker) OnUsage(f func()) {
	if b != nil {
		b.onUsage = f
	}
}

func (b *BudgetTracker) Totals() (tokens int, usd float64) {
	if b == nil {
		return 0, 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.usedTokens, b.usedUSD
}

type endpointState struct {
	cfg           config.LLMEndpointConfig
	apiKey        string
	httpClient    *http.Client
	cooldownUntil time.Time
	lastErr       string
	caps          *ModelCapabilities
}

// HTTPClient is an ordered multi-endpoint LLM router that dispatches via pluggable ProtocolAdapters,
// fails over automatically on 429 (honoring Retry-After and X-Should-Retry), 5xx, and timeouts,
// and tracks per-endpoint cooldowns so rate-limited endpoints are never hammered.
type HTTPClient struct {
	mu              sync.Mutex
	endpoints       []*endpointState
	budget          *BudgetTracker
	maxRetries      int
	baseDelay       time.Duration
	defaultCooldown time.Duration
	maxInCallWait   time.Duration
	maxInCallWaits  int
	daily           *DailyCap
	nowFn           func() time.Time
	lastEndpoint    string
	lastModel       string
}

func NewHTTPClient(cfg config.LLMConfig, budget *BudgetTracker) *HTTPClient {
	resolved := cfg.ResolvedEndpoints()
	eps := make([]*endpointState, 0, len(resolved))
	for i, ep := range resolved {
		if ep.Name == "" {
			ep.Name = fmt.Sprintf("endpoint-%d", i+1)
		}
		apiKey := ""
		if ep.APIKeyEnv != "" {
			apiKey = os.Getenv(ep.APIKeyEnv)
		}
		timeout := ep.Timeout
		if timeout <= 0 {
			timeout = 90 * time.Second
		}
		eps = append(eps, &endpointState{
			cfg:        ep,
			apiKey:     apiKey,
			httpClient: &http.Client{Timeout: timeout},
		})
	}
	c := &HTTPClient{
		endpoints:       eps,
		budget:          budget,
		maxRetries:      1,
		baseDelay:       250 * time.Millisecond,
		defaultCooldown: 30 * time.Second,
		maxInCallWait:   25 * time.Second,
		maxInCallWaits:  3,
		nowFn:           time.Now,
	}
	if cfg.MaxInCallWait != nil {
		c.maxInCallWait = *cfg.MaxInCallWait
	}
	if cfg.MaxInCallWaits != nil {
		c.maxInCallWaits = *cfg.MaxInCallWaits
	}
	return c
}

func (c *HTTPClient) Budget() *BudgetTracker { return c.budget }

func (c *HTTPClient) WithRetryConfig(maxRetries int, baseDelay time.Duration) *HTTPClient {
	c.maxRetries = maxRetries
	c.baseDelay = baseDelay
	return c
}

func (c *HTTPClient) WithDefaultCooldown(d time.Duration) *HTTPClient {
	c.defaultCooldown = d
	return c
}

// WithMaxInCallWait sets the maximum short cooldown duration (e.g. TPM bucket refill)
// that Chat() will wait in-place before returning AllEndpointsExhaustedError.
func (c *HTTPClient) WithMaxInCallWait(d time.Duration) *HTTPClient {
	c.maxInCallWait = d
	return c
}

// DiscoverCapabilities queries each configured endpoint's /models API to learn
// context window size, tool-calling support, and live token pricing.
func (c *HTTPClient) DiscoverCapabilities(ctx context.Context) map[string]ModelCapabilities {
	out := make(map[string]ModelCapabilities, len(c.endpoints))
	for _, ep := range c.endpoints {
		if ep.cfg.APIKeyEnv != "" && ep.apiKey == "" {
			continue
		}
		if caps, ok := DiscoverEndpointCapabilities(ctx, ep.cfg, ep.apiKey, ep.httpClient); ok {
			capsCopy := caps
			c.mu.Lock()
			ep.caps = &capsCopy
			c.mu.Unlock()
			out[ep.cfg.Name] = capsCopy
		}
	}
	return out
}

// Capabilities returns the currently discovered capabilities keyed by endpoint name.
func (c *HTTPClient) Capabilities() map[string]ModelCapabilities {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]ModelCapabilities, len(c.endpoints))
	for _, ep := range c.endpoints {
		if ep.caps != nil {
			out[ep.cfg.Name] = *ep.caps
		}
	}
	return out
}

func (c *HTTPClient) LastUsed() (endpoint, model string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastEndpoint, c.lastModel
}

func (c *HTTPClient) Chat(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	if err := c.checkBudgets(ctx); err != nil {
		return ChatResponse{}, err
	}
	if len(c.endpoints) == 0 {
		return ChatResponse{}, fmt.Errorf("no LLM endpoints configured")
	}

	maxInCallWaits := c.maxInCallWaits
	for waitRound := 0; waitRound <= maxInCallWaits; waitRound++ {
		resp, err := c.chatOnce(ctx, req)
		if err == nil {
			return resp, nil
		}
		var exhausted *AllEndpointsExhaustedError
		if !errors.As(err, &exhausted) {
			return ChatResponse{}, err
		}
		wait := exhausted.NextRetryAt.Sub(c.nowFn().UTC())
		if waitRound < maxInCallWaits && c.maxInCallWait > 0 && wait <= c.maxInCallWait {
			if wait < 0 {
				wait = 0
			}
			wait += 250 * time.Millisecond
			log.Printf("llm router: all endpoints in short cooldown, waiting %s for earliest retry at %s", wait, exhausted.NextRetryAt.Format(time.RFC3339))
			select {
			case <-ctx.Done():
				return ChatResponse{}, ctx.Err()
			case <-time.After(wait):
				continue
			}
		}
		return ChatResponse{}, exhausted
	}
	return ChatResponse{}, fmt.Errorf("llm router: exhausted in-call waits")
}

func (c *HTTPClient) chatOnce(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	now := c.nowFn().UTC()
	var exhaustedReasons []string
	var earliestRetry time.Time
	shortRateLimitRetries := map[*endpointState]int{}

	for _, ep := range c.endpoints {
		// Skip endpoints whose APIKeyEnv is declared but unset in the environment.
		if ep.cfg.APIKeyEnv != "" && ep.apiKey == "" {
			exhaustedReasons = append(exhaustedReasons, fmt.Sprintf("%s: missing env %s", ep.cfg.Name, ep.cfg.APIKeyEnv))
			continue
		}

		c.mu.Lock()
		cd := ep.cooldownUntil
		lastErr := ep.lastErr
		caps := ep.caps
		c.mu.Unlock()

		if len(req.Tools) > 0 && caps != nil && caps.SupportsTools != nil && !*caps.SupportsTools {
			exhaustedReasons = append(exhaustedReasons, fmt.Sprintf("%s: model %s does not support tool calling", ep.cfg.Name, ep.cfg.Model))
			continue
		}

		if now.Before(cd) {
			exhaustedReasons = append(exhaustedReasons, fmt.Sprintf("%s: in cooldown until %s (%s)", ep.cfg.Name, cd.UTC().Format(time.RFC3339), lastErr))
			if earliestRetry.IsZero() || cd.Before(earliestRetry) {
				earliestRetry = cd
			}
			continue
		}

		adapter, err := GetProtocol(ep.cfg.Protocol)
		if err != nil {
			exhaustedReasons = append(exhaustedReasons, fmt.Sprintf("%s: %v", ep.cfg.Name, err))
			continue
		}

	retrySame:

		epReq := req
		epReq.Model = ep.cfg.Model
		if epReq.Model == "" {
			epReq.Model = req.Model
		}
		if ep.cfg.MaxTokensPerRequest > 0 && (epReq.MaxTokens == 0 || epReq.MaxTokens > ep.cfg.MaxTokensPerRequest) {
			epReq.MaxTokens = ep.cfg.MaxTokensPerRequest
		}

		body, headers, err := adapter.BuildRequest(epReq, ep.apiKey)
		if err != nil {
			return ChatResponse{}, fmt.Errorf("endpoint %s build request: %w", ep.cfg.Name, err)
		}

		resp, failover, cooldown, callErr := c.callEndpoint(ctx, ep, adapter, body, headers)
		if callErr == nil {
			c.mu.Lock()
			ep.cooldownUntil = time.Time{}
			ep.lastErr = ""
			c.lastEndpoint = ep.cfg.Name
			c.lastModel = epReq.Model
			c.mu.Unlock()

			resp.Usage = c.recordUsageWithCaps(ctx, resp.Usage, caps, ep.cfg)
			resp.Endpoint = ep.cfg.Name
			resp.Model = epReq.Model
			return resp, nil
		}

		if !failover {
			// Deterministic client-side 4xx (e.g. HTTP 400 malformed request): do not fail over.
			return ChatResponse{}, callErr
		}

		// A short, provider-declared rate-limit cooldown (Retry-After / retry-after-ms) means this
		// endpoint is usable again within the in-call wait budget. Keep endpoint priority: wait for it
		// and retry it instead of dropping to a lower-priority endpoint.
		if failover && shortRateLimitRetries[ep] < c.maxInCallWaits && c.maxInCallWait > 0 &&
			cooldown > 0 && cooldown <= c.maxInCallWait && isRateLimited(callErr) {
			shortRateLimitRetries[ep]++
			wait := cooldown + 250*time.Millisecond
			log.Printf("llm router: endpoint %s (%s) rate limited, retry-after %s; waiting %s and retrying same endpoint", ep.cfg.Name, ep.cfg.Model, cooldown, wait)
			select {
			case <-ctx.Done():
				return ChatResponse{}, ctx.Err()
			case <-time.After(wait):
			}
			goto retrySame
		}

		retryAt := c.nowFn().UTC().Add(cooldown)
		var timed *cooldownError
		if errors.As(callErr, &timed) {
			retryAt = timed.until
		}
		c.mu.Lock()
		ep.cooldownUntil = retryAt
		ep.lastErr = callErr.Error()
		c.mu.Unlock()

		log.Printf("llm router: endpoint %s (%s) unavailable, failing over (cooldown until %s): %v",
			ep.cfg.Name, ep.cfg.Model, retryAt.Format(time.RFC3339), callErr)
		exhaustedReasons = append(exhaustedReasons, fmt.Sprintf("%s: %v", ep.cfg.Name, callErr))
		if earliestRetry.IsZero() || retryAt.Before(earliestRetry) {
			earliestRetry = retryAt
		}
	}

	if earliestRetry.IsZero() {
		earliestRetry = c.nowFn().UTC().Add(c.defaultCooldown)
	}
	return ChatResponse{}, &AllEndpointsExhaustedError{
		NextRetryAt: earliestRetry,
		Reasons:     exhaustedReasons,
	}
}

func isRateLimited(err error) bool {
	return err != nil && strings.Contains(err.Error(), "llm HTTP 429")
}

func (c *HTTPClient) callEndpoint(ctx context.Context, ep *endpointState, adapter ProtocolAdapter, body []byte, headers map[string]string) (respOut ChatResponse, failover bool, cooldown time.Duration, err error) {
	retries := 0
	if len(c.endpoints) == 1 && c.maxRetries > 0 {
		retries = c.maxRetries
	}
	genAttempt := 0
	for attempt := 0; attempt <= retries; attempt++ {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.cfg.BaseURL, bytes.NewReader(body))
		if err != nil {
			return ChatResponse{}, false, 0, err
		}
		for k, v := range headers {
			httpReq.Header.Set(k, v)
		}

		resp, err := ep.httpClient.Do(httpReq)
		if err != nil {
			if ctx.Err() != nil {
				return ChatResponse{}, false, 0, ctx.Err()
			}
			if attempt < retries {
				select {
				case <-ctx.Done():
					return ChatResponse{}, false, 0, ctx.Err()
				case <-time.After(c.baseDelay << attempt):
					continue
				}
			}
			return ChatResponse{}, true, c.defaultCooldown, fmt.Errorf("transport error: %w", err)
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return ChatResponse{}, true, c.defaultCooldown, fmt.Errorf("read response: %w", readErr)
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			parsed, pErr := adapter.ParseResponse(raw)
			if pErr != nil {
				return ChatResponse{}, true, c.defaultCooldown, fmt.Errorf("parse response: %w", pErr)
			}
			return parsed, false, 0, nil
		}

		httpErr := fmt.Errorf("llm HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		switch {
		case resp.StatusCode == http.StatusTooManyRequests:
			observed := c.nowFn().UTC()
			ra := rateLimitCooldown(resp.Header, raw, observed)
			noRetry := strings.EqualFold(resp.Header.Get("X-Should-Retry"), "false")
			if attempt < retries && !noRetry && ra == 0 {
				select {
				case <-ctx.Done():
					return ChatResponse{}, false, 0, ctx.Err()
				case <-time.After(c.baseDelay << attempt):
					continue
				}
			}
			cd := ra
			if cd <= 0 {
				if noRetry {
					cd = 15 * time.Minute
				} else {
					cd = 60 * time.Second
				}
			}
			return ChatResponse{}, true, cd, &cooldownError{error: httpErr, until: observed.Add(cd)}

		case resp.StatusCode >= 500:
			observed := c.nowFn().UTC()
			ra := rateLimitCooldown(resp.Header, raw, observed)
			if attempt < retries && ra == 0 {
				select {
				case <-ctx.Done():
					return ChatResponse{}, false, 0, ctx.Err()
				case <-time.After(c.baseDelay << attempt):
					continue
				}
			}
			cd := ra
			if cd <= 0 {
				cd = c.defaultCooldown
			}
			return ChatResponse{}, true, cd, &cooldownError{error: httpErr, until: observed.Add(cd)}

		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound:
			return ChatResponse{}, true, 15 * time.Minute, httpErr

		case resp.StatusCode == http.StatusBadRequest && isModelToolCallFailure(raw):
			// The provider rejected the MODEL's generated tool call (e.g. Groq tool_use_failed when
			// gpt-oss leaks harmony channel tokens into the tool name). The request itself was valid,
			// and generation is stochastic, so retry the same endpoint a bounded number of times,
			// then fail over to the next endpoint instead of aborting the whole agent run.
			if genAttempt < maxGenerationRetries {
				genAttempt++
				log.Printf("llm router: endpoint %s returned model tool-call failure, regenerating (%d/%d)", ep.cfg.Name, genAttempt, maxGenerationRetries)
				attempt--
				continue // does not consume the transport/429 retry budget
			}
			return ChatResponse{}, true, time.Second, httpErr

		default:
			return ChatResponse{}, false, 0, httpErr
		}
	}
	return ChatResponse{}, true, c.defaultCooldown, fmt.Errorf("endpoint %s retries exhausted", ep.cfg.Name)
}

func parseRetryAfter(val string, now time.Time) time.Duration {
	val = strings.TrimSpace(val)
	if val == "" {
		return 0
	}
	if secs, err := strconv.Atoi(val); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(val); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

// WithDailyCap attaches the optional global rolling daily cap.
func (c *HTTPClient) WithDailyCap(d *DailyCap) *HTTPClient {
	c.daily = d
	return c
}

// checkBudgets enforces the per-incident budget carried by ctx (falling back to the
// client-level tracker only when a caller explicitly supplied one) and the global daily cap.
func (c *HTTPClient) checkBudgets(ctx context.Context) error {
	if b := BudgetFromContext(ctx); b != nil {
		if err := b.Check(); err != nil {
			return err
		}
	} else if err := c.budget.Check(); err != nil {
		return err
	}
	return c.daily.Check(ctx)
}

// resolvePricing picks per-1M USD prices for an endpoint: prices discovered from the provider's
// /models API win; otherwise the endpoint's optional configured price override is used; otherwise
// the caller's conservative defaults apply (hasPricing=false).
func resolvePricing(caps *ModelCapabilities, ep *config.LLMEndpointConfig) (inP, outP, cachedP float64, hasPricing bool) {
	if caps != nil && caps.PricingDiscovered {
		inP, outP, hasPricing = caps.PromptPricePer1M, caps.ComplPricePer1M, true
	} else if ep != nil && ep.PromptPricePer1M != nil && ep.CompletionPricePer1M != nil {
		inP, outP, hasPricing = *ep.PromptPricePer1M, *ep.CompletionPricePer1M, true
	}
	cachedP = inP
	if ep != nil && ep.CachedPromptPricePer1M != nil {
		cachedP = *ep.CachedPromptPricePer1M
	}
	return inP, outP, cachedP, hasPricing
}

func (c *HTTPClient) recordUsageWithCaps(ctx context.Context, u Usage, caps *ModelCapabilities, epCfg config.LLMEndpointConfig) Usage {
	inP, outP, cachedP, hasPricing := resolvePricing(caps, &epCfg)
	if b := BudgetFromContext(ctx); b != nil {
		u = b.RecordWithPricing(u, inP, outP, cachedP, hasPricing)
	} else if c.budget != nil {
		u = c.budget.RecordWithPricing(u, inP, outP, cachedP, hasPricing)
	} else if hasPricing {
		u.EstimatedUSD = usageCost(u, inP, outP, cachedP)
	}
	if c.daily != nil {
		_ = c.daily.Record(ctx, u)
	}
	return u
}

func (c *HTTPClient) recordUsage(ctx context.Context, u Usage) Usage {
	if b := BudgetFromContext(ctx); b != nil {
		u = b.Record(u)
	} else {
		u = c.budget.Record(u)
	}
	if c.daily != nil {
		if err := c.daily.Record(ctx, u); err != nil {
			log.Printf("llm daily spend persist failed: %v", err)
		}
	}
	return u
}

const maxGenerationRetries = 2

// isModelToolCallFailure reports whether a 400 response is the provider rejecting the model's
// generated tool call rather than a malformed client request.
func isModelToolCallFailure(raw []byte) bool {
	body := strings.ToLower(string(raw))
	return strings.Contains(body, "tool_use_failed") || strings.Contains(body, "tool call validation failed")
}
