package config

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Port      int             `yaml:"port"`
	Debug     bool            `yaml:"-"`
	TLS       TLSConfig       `yaml:"tls"`
	Postgres  PostgresConfig  `yaml:"postgres"`
	Redis     RedisConfig     `yaml:"redis"`
	Renewal   RenewalConfig   `yaml:"renewal"`
	Reconcile ReconcileConfig `yaml:"reconcile"`
	Catalog   CatalogConfig   `yaml:"catalog"`
	// UserHeader names the HTTP header carrying the authenticated
	// caller's forwarded identity (Praxis proxies the request and
	// forwards the user MaaS authenticated upstream). It feeds the /my
	// scoping and the created_by/updated_by audit columns. Defaults to
	// X-MaaS-Username, the MaaS forwarded-identity convention.
	UserHeader string `yaml:"userHeader"`
	// GroupsHeader names the HTTP header carrying the authenticated
	// caller's groups (Praxis proxies the request and forwards the groups
	// MaaS authenticated upstream). It feeds the /my/utilization scoping.
	// Defaults to X-MaaS-Group, the MaaS forwarded-identity convention.
	GroupsHeader string `yaml:"groupsHeader"`
	// OrganizationHeader names the HTTP header carrying the authenticated
	// caller's organization id (Praxis proxies the request and forwards
	// the organization MaaS authenticated upstream). It feeds the
	// /my/utilization scoping. Defaults to X-MaaS-Organization-ID, the
	// MaaS forwarded-identity convention.
	OrganizationHeader string `yaml:"organizationHeader"`
	// CollectUserIdentity controls whether user identity is recorded in
	// usage events. When false, per-user budget allocation is rejected at
	// policy creation time. Defaults to true.
	CollectUserIdentity *bool `yaml:"collectUserIdentity"`
}

type CatalogConfig struct {
	File     string `yaml:"file"`
	CostToBu int32  `yaml:"cost_to_bu"`
}

type TLSConfig struct {
	CertFile string `yaml:"certFile"`
	KeyFile  string `yaml:"keyFile"`
}

type PostgresConfig struct {
	URL string `yaml:"url"`
}

type RedisConfig struct {
	URL string `yaml:"url"`
}

// RenewalConfig configures the in-process budget renewal sweep loop.
// Zero values fall back to defaults (30s interval, 100 budgets per pass).
type RenewalConfig struct {
	// Interval is the sweep cadence. Budget periods are day-to-month scale,
	// so a renewal landing an interval after the boundary is fine — it
	// fails closed (briefly denying traffic that should now be allowed),
	// the safe direction.
	Interval time.Duration `yaml:"interval"`
	// BatchSize caps the budgets processed per sweep pass; the next pass
	// picks up whatever is left.
	BatchSize int `yaml:"batchSize"`
}

func (c RenewalConfig) RenewalInterval() time.Duration {
	if c.Interval <= 0 {
		return 30 * time.Second
	}
	return c.Interval
}

func (c RenewalConfig) RenewalBatchSize() int {
	if c.BatchSize <= 0 {
		return 100
	}
	return c.BatchSize
}

// ReconcileConfig configures the periodic self-heal that rebuilds balances
// and flags in Redis from the usage ledger. Zero values fall back to
// defaults (10m interval, 100 budgets per pass).
type ReconcileConfig struct {
	// Interval is the cadence of the reconcile loop. It bounds how long
	// drift between the ledger and the Redis counters (or a Redis data
	// loss) can persist: startup reconcile aside, a lost or drifted key
	// is repaired within one reconcile interval.
	Interval time.Duration `yaml:"interval"`
	// BatchSize caps the budgets processed per reconcile pass; the next
	// pass picks up whatever is left.
	BatchSize int `yaml:"batchSize"`
}

func (c ReconcileConfig) ReconcileInterval() time.Duration {
	if c.Interval <= 0 {
		return 10 * time.Minute
	}
	return c.Interval
}

func (c ReconcileConfig) ReconcileBatchSize() int {
	if c.BatchSize <= 0 {
		return 100
	}
	return c.BatchSize
}

func (c *Config) IsCollectUserIdentity() bool {
	return c.CollectUserIdentity == nil || *c.CollectUserIdentity
}

func Load(dir string) (*Config, error) {
	cfg := &Config{
		Port:               8080,
		UserHeader:         "X-MaaS-Username",
		GroupsHeader:       "X-MaaS-Group",
		OrganizationHeader: "X-MaaS-Organization-ID",
	}

	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, fmt.Errorf("listing config files in %s: %w", dir, err)
	}

	if len(files) == 0 {
		return nil, fmt.Errorf("no config files found in %s", dir)
	}

	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("reading config %s: %w", f, err)
		}
		if err := yaml.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("parsing config %s: %w", f, err)
		}
		log.Printf("loaded config from %s", f)
	}

	// Both backends are mandatory in embedded mode and main connects to each
	// eagerly, so a missing URL is a configuration typo worth naming here
	// rather than surfacing as a driver error later.
	if cfg.Postgres.URL == "" {
		return nil, errors.New("postgres.url is required")
	}
	if cfg.Redis.URL == "" {
		return nil, errors.New("redis.url is required")
	}

	return cfg, nil
}
