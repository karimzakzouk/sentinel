package config

import (
	"fmt"
	"time"
)

// DeferredRetryConfig controls durable fix retries while every LLM endpoint is rate-limited.
type DeferredRetryConfig struct {
	MaxAge                 time.Duration `yaml:"max_age,omitempty" json:"max_age,omitempty"`
	PollInterval           time.Duration `yaml:"poll_interval,omitempty" json:"poll_interval,omitempty"`
	RetryTimeout           time.Duration `yaml:"retry_timeout,omitempty" json:"retry_timeout,omitempty"`
	FallbackDelay          time.Duration `yaml:"fallback_delay,omitempty" json:"fallback_delay,omitempty"`
	SupersedingChangeKinds []string      `yaml:"superseding_change_kinds,omitempty" json:"superseding_change_kinds,omitempty"`
}

// WithDefaults fills unset values.
func (c DeferredRetryConfig) WithDefaults() DeferredRetryConfig {
	if c.MaxAge == 0 {
		c.MaxAge = 24 * time.Hour
	}
	if c.PollInterval == 0 {
		c.PollInterval = 10 * time.Second
	}
	if c.RetryTimeout == 0 {
		c.RetryTimeout = 5 * time.Minute
	}
	if c.FallbackDelay == 0 {
		c.FallbackDelay = time.Minute
	}
	if len(c.SupersedingChangeKinds) == 0 {
		c.SupersedingChangeKinds = []string{"rollout", "gitops_sync", "deploy"}
	}
	return c
}

func (c DeferredRetryConfig) Validate() error {
	for name, d := range map[string]time.Duration{
		"max_age": c.MaxAge, "poll_interval": c.PollInterval,
		"retry_timeout": c.RetryTimeout, "fallback_delay": c.FallbackDelay,
	} {
		if d < 0 {
			return fmt.Errorf("llm.deferred_retry.%s must not be negative", name)
		}
	}
	return nil
}
