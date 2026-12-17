package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

const validBackends = `
postgres:
  url: postgres://u:p@localhost:5432/metering?sslmode=disable
redis:
  url: redis://localhost:6379/0
`

func TestLoadRequiresBothBackends(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantErr string
	}{
		{
			name:    "missing postgres url",
			body:    "redis:\n  url: redis://localhost:6379/0\n",
			wantErr: "postgres.url is required",
		},
		{
			name:    "missing redis url",
			body:    "postgres:\n  url: postgres://u:p@localhost:5432/metering\n",
			wantErr: "redis.url is required",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeConfig(t, dir, "config.yaml", tc.body)

			_, err := Load(dir)
			if err == nil {
				t.Fatalf("expected an error mentioning %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}

// A single file with both backends loads, and defaults fill the unset fields.
func TestLoadDefaultsAndValues(t *testing.T) {
	dir := t.TempDir()
	writeConfig(t, dir, "config.yaml", validBackends+`
port: 9090
renewal:
  interval: 5s
`)

	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Port != 9090 {
		t.Errorf("port = %d, want 9090", cfg.Port)
	}
	if cfg.UserHeader != "X-MaaS-Username" || cfg.GroupsHeader != "X-MaaS-Group" {
		t.Errorf("identity header defaults lost: %+v", cfg)
	}
	if cfg.Renewal.Interval.String() != "5s" {
		t.Errorf("renewal interval = %s, want 5s", cfg.Renewal.Interval)
	}
	if cfg.Reconcile.Interval.String() != "0s" {
		t.Errorf("reconcile interval = %s, want 0s (default)", cfg.Reconcile.Interval)
	}
}

// The deployment shape AGO renders splits non-secret config and secrets into
// separate files in one directory; the loader must merge them.
func TestLoadMergesFiles(t *testing.T) {
	dir := t.TempDir()
	writeConfig(t, dir, "config.yaml", "port: 8080\npostgres:\n  url: postgres://u:p@localhost:5432/metering\n")
	writeConfig(t, dir, "redis.yaml", "redis:\n  url: redis://localhost:6379/0\n")

	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Postgres.URL == "" || cfg.Redis.URL == "" {
		t.Fatalf("expected both backends after merge, got postgres=%q redis=%q", cfg.Postgres.URL, cfg.Redis.URL)
	}
}

func TestLoadRejectsEmptyDirectory(t *testing.T) {
	if _, err := Load(t.TempDir()); err == nil || !strings.Contains(err.Error(), "no config files") {
		t.Fatalf("error = %v, want a no-config-files error", err)
	}
}
