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
	ListenAddr     string              `yaml:"listen_addr" json:"listen_addr"`
	Storage        StorageConfig       `yaml:"storage" json:"storage"`
	Policy         PolicyFileConfig    `yaml:"policy" json:"policy"`
	LLM            LLMConfig           `yaml:"llm" json:"llm"`
	Detection      DetectionConfig     `yaml:"detection" json:"detection"`
	Verification   VerificationConfig  `yaml:"verification" json:"verification"`
	Forge          ForgeConfig         `yaml:"forge" json:"forge"`
	Notify         NotifyConfig        `yaml:"notify" json:"notify"`
	Sandbox        SandboxConfig       `yaml:"sandbox" json:"sandbox"`
	MCPServers     []MCPServerConfig   `yaml:"mcp_servers,omitempty" json:"mcp_servers,omitempty"`
	AdapterDirs    []string            `yaml:"adapter_dirs,omitempty" json:"adapter_dirs,omitempty"`
	ServiceRepoMap map[string]RepoRef  `yaml:"service_repo_map,omitempty" json:"service_repo_map,omitempty"`
	Probes         []ProbeTargetConfig `yaml:"probes,omitempty" json:"probes,omitempty"`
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

type LLMConfig struct {
	Provider        string  `yaml:"provider" json:"provider"` // "openai" | "anthropic"
	BaseURL         string  `yaml:"base_url,omitempty" json:"base_url,omitempty"`
	APIKeyEnv       string  `yaml:"api_key_env,omitempty" json:"api_key_env,omitempty"`
	Model           string  `yaml:"model" json:"model"`
	FixModel        string  `yaml:"fix_model,omitempty" json:"fix_model,omitempty"`
	MaxBudgetUSD    float64 `yaml:"max_budget_usd" json:"max_budget_usd"`
	MaxTokensPerRun int     `yaml:"max_tokens_per_run" json:"max_tokens_per_run"`
	MaxSteps        int     `yaml:"max_steps" json:"max_steps"`
}

type DetectionConfig struct {
	Enabled         bool          `yaml:"enabled" json:"enabled"`
	WarmupDuration  time.Duration `yaml:"warmup_duration" json:"warmup_duration"`
	MinBaselineHits int           `yaml:"min_baseline_hits" json:"min_baseline_hits"`
	ZScoreThreshold float64       `yaml:"z_score_threshold" json:"z_score_threshold"`
	RolloutRecency  time.Duration `yaml:"rollout_recency" json:"rollout_recency"`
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
}

type MCPServerConfig struct {
	Name          string   `yaml:"name" json:"name"`
	URL           string   `yaml:"url" json:"url"`
	AllowedTools  []string `yaml:"allowed_tools,omitempty" json:"allowed_tools,omitempty"`
	AuthHeaderEnv string   `yaml:"auth_header_env,omitempty" json:"auth_header_env,omitempty"`
}

type ProbeTargetConfig struct {
	EntityID       string        `yaml:"entity_id" json:"entity_id"`
	URL            string        `yaml:"url" json:"url"`
	MetricsURL     string        `yaml:"metrics_url,omitempty" json:"metrics_url,omitempty"`
	Interval       time.Duration `yaml:"interval,omitempty" json:"interval,omitempty"`
	ErrorThreshold float64       `yaml:"error_threshold,omitempty" json:"error_threshold,omitempty"`
	WindowSize     int           `yaml:"window_size,omitempty" json:"window_size,omitempty"`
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
			Provider:   "github",
			TokenEnv:   "GITHUB_TOKEN",
			BaseBranch: "main",
		},
		Sandbox: SandboxConfig{
			Driver:         "local",
			Namespace:      "sentinel-sandbox",
			DefaultTimeout: 5 * time.Minute,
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
