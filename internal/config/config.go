package config

import (
	"fmt"
	"os"
	"time"

	"go.yaml.in/yaml/v3"
)

// Config holds Sentinel's static plumbing configuration (loaded from YAML + env).
// Live operational rules (CEL expressions, modes, cooldowns) live in PolicyConfig / CRDs.
type Config struct {
	ListenAddr     string                        `yaml:"listen_addr" json:"listen_addr"`
	Storage        StorageConfig                 `yaml:"storage" json:"storage"`
	Policy         PolicyFileConfig              `yaml:"policy" json:"policy"`
	LLM            LLMConfig                     `yaml:"llm" json:"llm"`
	Detection      DetectionConfig               `yaml:"detection" json:"detection"`
	Verification   VerificationConfig            `yaml:"verification" json:"verification"`
	Forge          ForgeConfig                   `yaml:"forge" json:"forge"`
	Notify         NotifyConfig                  `yaml:"notify" json:"notify"`
	Sandbox        SandboxConfig                 `yaml:"sandbox" json:"sandbox"`
	FixPipeline    FixPipelineConfig             `yaml:"fix_pipeline,omitempty" json:"fix_pipeline,omitempty"`
	MCPServers     []MCPServerConfig             `yaml:"mcp_servers,omitempty" json:"mcp_servers,omitempty"`
	AdapterDirs    []string                      `yaml:"adapter_dirs,omitempty" json:"adapter_dirs,omitempty"`
	PinnedRecipes  map[string]PinnedRecipeConfig `yaml:"pinned_recipes,omitempty" json:"pinned_recipes,omitempty"`
	ServiceRepoMap map[string]RepoRef            `yaml:"service_repo_map,omitempty" json:"service_repo_map,omitempty"`
	Probes         []ProbeTargetConfig           `yaml:"probes,omitempty" json:"probes,omitempty"`
	EBPF           EBPFConfig                    `yaml:"ebpf,omitempty" json:"ebpf,omitempty"`
}

type StorageConfig struct {
	Driver string `yaml:"driver" json:"driver"` // "sqlite" (default) | "postgres"
	DSN    string `yaml:"dsn" json:"dsn"`       // sqlite file path or postgres://...
}

type PolicyFileConfig struct {
	DefaultMode string `yaml:"default_mode" json:"default_mode"` // "observe" (default) | "approve" | "auto"
	Preset      string `yaml:"preset" json:"preset"`             // "conservative" | "balanced" | "autonomous"
	PolicyFile  string `yaml:"policy_file,omitempty" json:"policy_file,omitempty"`
	WatchCRDs   bool   `yaml:"watch_crds,omitempty" json:"watch_crds,omitempty"`
}

// LLMEndpointLimits documents optional advisory rate/token limits for an endpoint.
type LLMEndpointLimits struct {
	RequestsPerMinute int `yaml:"requests_per_minute,omitempty" json:"requests_per_minute,omitempty"`
	RequestsPerDay    int `yaml:"requests_per_day,omitempty" json:"requests_per_day,omitempty"`
	TokensPerMinute   int `yaml:"tokens_per_minute,omitempty" json:"tokens_per_minute,omitempty"`
}

// LLMEndpointConfig defines a single explicit LLM endpoint in the ordered failover chain.
// BaseURL MUST be the full explicit request URL (e.g. "https://api.groq.com/openai/v1/chat/completions")
// — Sentinel never guesses or mutates /v1 suffixes on configured endpoints.
type LLMEndpointConfig struct {
	Name                string            `yaml:"name" json:"name"`
	Protocol            string            `yaml:"protocol" json:"protocol"` // "openai" | "anthropic" (extensible via ProtocolAdapter registry)
	BaseURL             string            `yaml:"base_url" json:"base_url"`
	Model               string            `yaml:"model" json:"model"`
	APIKeyEnv           string            `yaml:"api_key_env,omitempty" json:"api_key_env,omitempty"`
	SecretRef           string            `yaml:"secret_ref,omitempty" json:"secret_ref,omitempty"`
	Timeout             time.Duration     `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	MaxTokensPerRequest int               `yaml:"max_tokens_per_request,omitempty" json:"max_tokens_per_request,omitempty"`
	Limits              LLMEndpointLimits `yaml:"limits,omitempty" json:"limits,omitempty"`
	// Optional pricing override (USD per 1M tokens), used only when the endpoint's own /models API
	// does not advertise pricing (e.g. Azure OpenAI, self-hosted gateways). Discovery wins when present.
	PromptPricePer1M     *float64 `yaml:"prompt_price_per_1m,omitempty" json:"prompt_price_per_1m,omitempty"`
	CompletionPricePer1M *float64 `yaml:"completion_price_per_1m,omitempty" json:"completion_price_per_1m,omitempty"`
	// Optional cached-input price; when unset, cached prompt tokens are billed at the prompt price.
	CachedPromptPricePer1M *float64 `yaml:"cached_prompt_price_per_1m,omitempty" json:"cached_prompt_price_per_1m,omitempty"`
}

type LLMConfig struct {
	Endpoints       []LLMEndpointConfig `yaml:"endpoints,omitempty" json:"endpoints,omitempty"`
	MaxBudgetUSD    float64             `yaml:"max_budget_usd" json:"max_budget_usd"`
	MaxTokensPerRun int                 `yaml:"max_tokens_per_run" json:"max_tokens_per_run"`
	MaxSteps        int                 `yaml:"max_steps" json:"max_steps"`

	// Optional global rolling 24h caps across all incidents (0 = disabled). Persisted in the store.
	DailyMaxTokens int     `yaml:"daily_max_tokens,omitempty" json:"daily_max_tokens,omitempty"`
	DailyMaxUSD    float64 `yaml:"daily_max_usd,omitempty" json:"daily_max_usd,omitempty"`

	// In-call wait for short cooldowns (e.g. TPM refills) when every endpoint is cooling down.
	// nil = defaults (25s, 3 waits). Explicit 0 disables in-call waiting.
	MaxInCallWait  *time.Duration `yaml:"max_in_call_wait,omitempty" json:"max_in_call_wait,omitempty"`
	MaxInCallWaits *int           `yaml:"max_in_call_waits,omitempty" json:"max_in_call_waits,omitempty"`

	DeferredRetry DeferredRetryConfig `yaml:"deferred_retry,omitempty" json:"deferred_retry,omitempty"`

	// Legacy single-endpoint fields (normalized into Endpoints[0] only when Endpoints is empty).
	Provider  string `yaml:"provider,omitempty" json:"provider,omitempty"`
	BaseURL   string `yaml:"base_url,omitempty" json:"base_url,omitempty"`
	APIKeyEnv string `yaml:"api_key_env,omitempty" json:"api_key_env,omitempty"`
	Model     string `yaml:"model,omitempty" json:"model,omitempty"`
	FixModel  string `yaml:"fix_model,omitempty" json:"fix_model,omitempty"`
}

// ResolvedEndpoints returns the ordered list of LLM endpoints. When Endpoints is configured,
// entries are returned verbatim with their explicit full BaseURL. Only legacy single-endpoint
// configs (Endpoints empty) are normalized for backward compatibility.
func (c LLMConfig) ResolvedEndpoints() []LLMEndpointConfig {
	if len(c.Endpoints) > 0 {
		out := make([]LLMEndpointConfig, len(c.Endpoints))
		copy(out, c.Endpoints)
		return out
	}
	if c.Model == "" && c.BaseURL == "" && c.APIKeyEnv == "" && c.Provider == "" {
		return nil
	}
	proto := c.Provider
	if proto == "" || proto == "openai-compatible" {
		proto = "openai"
	}
	url := c.BaseURL
	if url == "" {
		if proto == "anthropic" {
			url = "https://api.anthropic.com/v1/messages"
		} else {
			url = "https://api.openai.com/v1/chat/completions"
		}
	} else {
		// Legacy single-endpoint callers (e.g. unit tests passing httptest.Server.URL) pass a bare host.
		if proto == "anthropic" && len(url) > 0 && url[len(url)-1] != '/' && !containsPath(url, "/messages") {
			url += "/v1/messages"
		} else if proto != "anthropic" && !containsPath(url, "/chat/completions") {
			if len(url) >= 3 && url[len(url)-3:] == "/v1" {
				url += "/chat/completions"
			} else {
				url += "/v1/chat/completions"
			}
		}
	}
	return []LLMEndpointConfig{{
		Name:      "default",
		Protocol:  proto,
		BaseURL:   url,
		Model:     c.Model,
		APIKeyEnv: c.APIKeyEnv,
	}}
}

// HasAnyKey reports whether at least one resolved endpoint has an API key available in env.
func (c LLMConfig) HasAnyKey() bool {
	for _, ep := range c.ResolvedEndpoints() {
		if ep.APIKeyEnv != "" && os.Getenv(ep.APIKeyEnv) != "" {
			return true
		}
	}
	return false
}

func containsPath(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

type DetectionConfig struct {
	Enabled              bool          `yaml:"enabled" json:"enabled"`
	WarmupDuration       time.Duration `yaml:"warmup_duration" json:"warmup_duration"`
	MinBaselineHits      int           `yaml:"min_baseline_hits" json:"min_baseline_hits"`
	ZScoreThreshold      float64       `yaml:"z_score_threshold" json:"z_score_threshold"`
	RolloutRecency       time.Duration `yaml:"rollout_recency" json:"rollout_recency"`
	IncidentCooldown     time.Duration `yaml:"incident_cooldown,omitempty" json:"incident_cooldown,omitempty"`
	LogScanInterval      time.Duration `yaml:"log_scan_interval,omitempty" json:"log_scan_interval,omitempty"`
	LogErrorThreshold    int           `yaml:"log_error_threshold,omitempty" json:"log_error_threshold,omitempty"`
	LogExcludeNamespaces []string      `yaml:"log_exclude_namespaces,omitempty" json:"log_exclude_namespaces,omitempty"`
	LogErrorPatterns     []string      `yaml:"log_error_patterns,omitempty" json:"log_error_patterns,omitempty"`
	CrashWaitingReasons  []string      `yaml:"crash_waiting_reasons,omitempty" json:"crash_waiting_reasons,omitempty"`
	CrashIgnoreExitCodes []int         `yaml:"crash_ignore_exit_codes,omitempty" json:"crash_ignore_exit_codes,omitempty"`
}

type VerificationConfig struct {
	ShortHorizon    time.Duration `yaml:"short_horizon" json:"short_horizon"`
	LongHorizon     time.Duration `yaml:"long_horizon" json:"long_horizon"`
	PollInterval    time.Duration `yaml:"poll_interval" json:"poll_interval"`
	MinTrafficFloor float64       `yaml:"min_traffic_floor" json:"min_traffic_floor"`
	Alpha           float64       `yaml:"alpha" json:"alpha"` // Mann-Whitney U significance level
}

type ForgeConfig struct {
	Provider   string `yaml:"provider" json:"provider"` // "github" | "gitlab" | "gitea"
	BaseURL    string `yaml:"base_url,omitempty" json:"base_url,omitempty"`
	TokenEnv   string `yaml:"token_env,omitempty" json:"token_env,omitempty"`
	BaseBranch string `yaml:"base_branch,omitempty" json:"base_branch,omitempty"`
}

type NotifyConfig struct {
	SlackWebhookEnv string `yaml:"slack_webhook_env,omitempty" json:"slack_webhook_env,omitempty"`
	WebhookURL      string `yaml:"webhook_url,omitempty" json:"webhook_url,omitempty"`
}

type SandboxConfig struct {
	Driver         string        `yaml:"driver" json:"driver"` // "local" | "k8s"
	Namespace      string        `yaml:"namespace,omitempty" json:"namespace,omitempty"`
	DefaultTimeout time.Duration `yaml:"default_timeout" json:"default_timeout"`
	Image          string        `yaml:"image,omitempty" json:"image,omitempty"`
	// APIEnabled exposes POST /api/v1/sandbox/runs, which executes a command through the
	// configured sandbox driver. Disabled by default because it runs caller-supplied commands.
	APIEnabled bool `yaml:"api_enabled,omitempty" json:"api_enabled,omitempty"`
}

type FixPipelineConfig struct {
	// TriggerWithoutMitigation allows the fix pipeline to open a PR even when no cluster mitigation
	// ran (e.g. observe mode or latent defects with no previous healthy revision). Defaults to true.
	TriggerWithoutMitigation *bool         `yaml:"trigger_without_mitigation,omitempty" json:"trigger_without_mitigation,omitempty"`
	MaxConcurrent            int           `yaml:"max_concurrent,omitempty" json:"max_concurrent,omitempty"`
	RunTimeout               time.Duration `yaml:"run_timeout,omitempty" json:"run_timeout,omitempty"`
	Candidates               int           `yaml:"candidates,omitempty" json:"candidates,omitempty"`
}

func (c FixPipelineConfig) ShouldTriggerWithoutMitigation() bool {
	if c.TriggerWithoutMitigation == nil {
		return true
	}
	return *c.TriggerWithoutMitigation
}

type MCPServerConfig struct {
	Name          string   `yaml:"name" json:"name"`
	URL           string   `yaml:"url" json:"url"`
	AllowedTools  []string `yaml:"allowed_tools,omitempty" json:"allowed_tools,omitempty"`
	AuthHeaderEnv string   `yaml:"auth_header_env,omitempty" json:"auth_header_env,omitempty"`
}


type EBPFConfig struct {
	Enabled               *bool         `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	ScrapeInterval        time.Duration `yaml:"scrape_interval,omitempty" json:"scrape_interval,omitempty"`
	ScrapeTimeout         time.Duration `yaml:"scrape_timeout,omitempty" json:"scrape_timeout,omitempty"`
	AgentNamespace        string        `yaml:"agent_namespace,omitempty" json:"agent_namespace,omitempty"`
	AgentLabelSelector    string        `yaml:"agent_label_selector,omitempty" json:"agent_label_selector,omitempty"`
	MetricsPort           int           `yaml:"metrics_port,omitempty" json:"metrics_port,omitempty"`
	MetricsPath           string        `yaml:"metrics_path,omitempty" json:"metrics_path,omitempty"`
	StaticTargets         []string      `yaml:"static_targets,omitempty" json:"static_targets,omitempty"`
	ExcludeNamespaces     []string      `yaml:"exclude_namespaces,omitempty" json:"exclude_namespaces,omitempty"`
	MinWarmupWindows      int           `yaml:"min_warmup_windows,omitempty" json:"min_warmup_windows,omitempty"`
	MinRequestsPerWindow  int           `yaml:"min_requests_per_window,omitempty" json:"min_requests_per_window,omitempty"`
	ErrorRateMultiplier   float64       `yaml:"error_rate_multiplier,omitempty" json:"error_rate_multiplier,omitempty"`
	ErrorRateSigma        float64       `yaml:"error_rate_sigma,omitempty" json:"error_rate_sigma,omitempty"`
	ZeroBaselineErrorRate float64       `yaml:"zero_baseline_error_rate,omitempty" json:"zero_baseline_error_rate,omitempty"`
	ColdStartErrorRate    float64       `yaml:"cold_start_error_rate,omitempty" json:"cold_start_error_rate,omitempty"`
	LatencyMultiplier     float64       `yaml:"latency_multiplier,omitempty" json:"latency_multiplier,omitempty"`
	LatencySigma          float64       `yaml:"latency_sigma,omitempty" json:"latency_sigma,omitempty"`
	ConsecutiveAnomalies  int           `yaml:"consecutive_anomalies,omitempty" json:"consecutive_anomalies,omitempty"`
}

// ShouldEnable returns true by default (nil) unless explicitly disabled.
func (c EBPFConfig) ShouldEnable() bool {
	if c.Enabled == nil {
		return true
	}
	return *c.Enabled
}

type ProbeTargetConfig struct {
	EntityID       string        `yaml:"entity_id" json:"entity_id"`
	URL            string        `yaml:"url" json:"url"`
	MetricsURL     string        `yaml:"metrics_url,omitempty" json:"metrics_url,omitempty"`
	Interval       time.Duration `yaml:"interval,omitempty" json:"interval,omitempty"`
	ErrorThreshold float64       `yaml:"error_threshold,omitempty" json:"error_threshold,omitempty"`
	WindowSize     int           `yaml:"window_size,omitempty" json:"window_size,omitempty"`
}

type PinnedRecipeConfig struct {
	SetupCommands [][]string        `yaml:"setup_commands,omitempty" json:"setup_commands,omitempty"`
	TestCommand   []string          `yaml:"test_command" json:"test_command"`
	ListCommand   []string          `yaml:"list_command,omitempty" json:"list_command,omitempty"`
	SandboxImage  string            `yaml:"sandbox_image,omitempty" json:"sandbox_image,omitempty"`
	Env           map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	TestFileGlobs []string          `yaml:"test_file_globs,omitempty" json:"test_file_globs,omitempty"`
	SkipPatterns  []string          `yaml:"skip_patterns,omitempty" json:"skip_patterns,omitempty"`
}

type RepoRef struct {
	RepoURL    string `yaml:"repo_url" json:"repo_url"`
	Subdir     string `yaml:"subdir,omitempty" json:"subdir,omitempty"`
	BaseBranch string `yaml:"base_branch,omitempty" json:"base_branch,omitempty"`
}

// Default returns Sentinel's zero-dependency, safe-by-default configuration.
func Default() Config {
	return Config{
		ListenAddr: ":8080",
		Storage: StorageConfig{
			Driver: "sqlite",
			DSN:    "sentinel.db",
		},
		Policy: PolicyFileConfig{
			DefaultMode: "observe",
			Preset:      "conservative",
			WatchCRDs:   true,
		},
		LLM: LLMConfig{
			Provider:        "openai",
			APIKeyEnv:       "OPENAI_API_KEY",
			Model:           "gpt-4o",
			MaxBudgetUSD:    2.0,
			MaxTokensPerRun: 120000,
			MaxSteps:        16,
		},
		Detection: DetectionConfig{
			Enabled:         true,
			WarmupDuration:  24 * time.Hour,
			MinBaselineHits: 20,
			ZScoreThreshold: 3.5,
			RolloutRecency:  30 * time.Minute,
		},
		Verification: VerificationConfig{
			ShortHorizon:    10 * time.Minute,
			LongHorizon:     24 * time.Hour,
			PollInterval:    30 * time.Second,
			MinTrafficFloor: 1.0,
			Alpha:           0.05,
		},
		Forge: ForgeConfig{
			Provider:   "auto",
			TokenEnv:   "GITHUB_TOKEN",
			BaseBranch: "",
		},
		Sandbox: SandboxConfig{
			Driver:         "local",
			Namespace:      "sentinel-sandbox",
			DefaultTimeout: 5 * time.Minute,
		},
		EBPF: EBPFConfig{
			ScrapeInterval: 5 * time.Second,
			ScrapeTimeout:  4 * time.Second,
			MetricsPort:    8999,
			MetricsPath:    "/metrics",
		},
	}
}

// Load reads YAML from path on top of Default(), applying key env overrides.
func Load(path string) (Config, error) {
	cfg := Default()
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return cfg, fmt.Errorf("read config %s: %w", path, err)
		}
		if err := yaml.Unmarshal(b, &cfg); err != nil {
			return cfg, fmt.Errorf("parse config %s: %w", path, err)
		}
	}
	if v := os.Getenv("SENTINEL_STORAGE_DRIVER"); v != "" {
		cfg.Storage.Driver = v
	}
	if v := os.Getenv("SENTINEL_STORAGE_DSN"); v != "" {
		cfg.Storage.DSN = v
	}
	if v := os.Getenv("SENTINEL_LISTEN_ADDR"); v != "" {
		cfg.ListenAddr = v
	}
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func (c Config) Validate() error {
	if err := c.LLM.DeferredRetry.Validate(); err != nil {
		return err
	}
	switch c.Storage.Driver {
	case "sqlite", "postgres":
	default:
		return fmt.Errorf("unsupported storage.driver %q (want sqlite or postgres)", c.Storage.Driver)
	}
	if c.Storage.DSN == "" {
		return fmt.Errorf("storage.dsn must not be empty")
	}
	switch c.Policy.DefaultMode {
	case "observe", "approve", "auto":
	default:
		return fmt.Errorf("unsupported policy.default_mode %q", c.Policy.DefaultMode)
	}
	return nil
}
