package config

import (
	"strings"
	"testing"
	"time"
)

func TestLoadExporterSourcesFromJSON(t *testing.T) {
	sources, err := loadExporterSources("", `[{"source_id":"jp","base_url":"https://jp-xhttp-contabo.svc.plus","expected_node_id":"jp-xhttp-contabo.svc.plus","expected_env":"prod","enabled":true,"timeout_seconds":20}]`)
	if err != nil {
		t.Fatalf("load sources: %v", err)
	}
	if len(sources) != 1 {
		t.Fatalf("expected 1 source, got %d", len(sources))
	}
	if sources[0].SourceID != "jp" || sources[0].BaseURL != "https://jp-xhttp-contabo.svc.plus" {
		t.Fatalf("unexpected source %#v", sources[0])
	}
	if sources[0].TimeoutSeconds != 20 {
		t.Fatalf("expected timeout 20, got %d", sources[0].TimeoutSeconds)
	}
}

func TestLoadExporterSourcesFallsBackToLegacyBaseURL(t *testing.T) {
	sources, err := loadExporterSources("http://127.0.0.1:8080", "")
	if err != nil {
		t.Fatalf("load legacy source: %v", err)
	}
	if len(sources) != 1 {
		t.Fatalf("expected 1 source, got %d", len(sources))
	}
	if sources[0].SourceID != "default" || sources[0].BaseURL != "http://127.0.0.1:8080" {
		t.Fatalf("unexpected source %#v", sources[0])
	}
}

func TestPushModeDoesNotRequireExporterSource(t *testing.T) {
	t.Setenv("APP_ENV", "test")
	t.Setenv("DATABASE_URL", "postgres://example")
	t.Setenv("INTERNAL_SERVICE_TOKEN", "token")
	t.Setenv("BILLING_INGEST_MODE", "push")
	t.Setenv("EXPORTER_BASE_URL", "")
	t.Setenv("EXPORTER_SOURCES_JSON", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("load push config: %v", err)
	}
	if cfg.IngestMode != "push" || cfg.PullEnabled {
		t.Fatalf("unexpected push config: %#v", cfg)
	}
	if len(cfg.ExporterSources) != 0 {
		t.Fatalf("push mode must not configure exporter pull sources: %#v", cfg.ExporterSources)
	}
}

func TestPortOverridesVPSDefaultListenAddress(t *testing.T) {
	t.Setenv("APP_ENV", "test")
	t.Setenv("DATABASE_URL", "postgres://example")
	t.Setenv("INTERNAL_SERVICE_TOKEN", "token")
	t.Setenv("BILLING_INGEST_MODE", "push")
	t.Setenv("LISTEN_ADDR", "")
	t.Setenv("PORT", "8080")
	t.Setenv("EXPORTER_BASE_URL", "")
	t.Setenv("EXPORTER_SOURCES_JSON", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("load port-aware config: %v", err)
	}
	if got, want := cfg.ListenAddr, ":8080"; got != want {
		t.Fatalf("ListenAddr = %q, want %q", got, want)
	}
}

func TestVPSDefaultListenAddressIsPreserved(t *testing.T) {
	t.Setenv("APP_ENV", "test")
	t.Setenv("DATABASE_URL", "postgres://example")
	t.Setenv("INTERNAL_SERVICE_TOKEN", "token")
	t.Setenv("BILLING_INGEST_MODE", "push")
	t.Setenv("LISTEN_ADDR", "")
	t.Setenv("PORT", "")
	t.Setenv("EXPORTER_BASE_URL", "")
	t.Setenv("EXPORTER_SOURCES_JSON", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("load VPS config: %v", err)
	}
	if got, want := cfg.ListenAddr, ":8081"; got != want {
		t.Fatalf("ListenAddr = %q, want %q", got, want)
	}
}

func TestSupabaseConnectURIOverridesDatabaseURL(t *testing.T) {
	t.Setenv("APP_ENV", "test")
	t.Setenv("DATABASE_URL", "postgres://vps.example/billing")
	t.Setenv("SUPABASE_CONNECT_URI", "postgres://supabase.example/billing")
	t.Setenv("SUPABASE_CONNECT_URL", "postgres://legacy-alias.example/billing")
	t.Setenv("INTERNAL_SERVICE_TOKEN", "token")
	t.Setenv("BILLING_INGEST_MODE", "push")
	t.Setenv("EXPORTER_BASE_URL", "")
	t.Setenv("EXPORTER_SOURCES_JSON", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if got, want := cfg.DatabaseURL, "postgres://supabase.example/billing"; got != want {
		t.Fatalf("DatabaseURL = %q, want %q", got, want)
	}
}

func TestSupabaseConnectURLIsTransitionAlias(t *testing.T) {
	t.Setenv("APP_ENV", "test")
	t.Setenv("DATABASE_URL", "postgres://vps.example/billing")
	t.Setenv("SUPABASE_CONNECT_URI", "")
	t.Setenv("SUPABASE_CONNECT_URL", "postgres://supabase-alias.example/billing")
	t.Setenv("INTERNAL_SERVICE_TOKEN", "token")
	t.Setenv("BILLING_INGEST_MODE", "push")
	t.Setenv("EXPORTER_BASE_URL", "")
	t.Setenv("EXPORTER_SOURCES_JSON", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if got, want := cfg.DatabaseURL, "postgres://supabase-alias.example/billing"; got != want {
		t.Fatalf("DatabaseURL = %q, want %q", got, want)
	}
}

func TestParseImageRefWithFullShaTag(t *testing.T) {
	tag, commit, version := parseImageRef("registry.example.com/billing-service:sha-0123456789abcdef0123456789abcdef01234567")
	if tag != "sha-0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("unexpected tag %q", tag)
	}
	if commit != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("unexpected commit %q", commit)
	}
	if version != commit {
		t.Fatalf("expected version to equal commit, got %q vs %q", version, commit)
	}
}

func TestParseImageRefRejectsIncompleteSha(t *testing.T) {
	tag, commit, version := parseImageRef("registry.example.com/billing-service:sha-1234")
	if tag != "sha-1234" || commit != "" || version != "" {
		t.Fatalf("expected partial parse failure, got tag=%q commit=%q version=%q", tag, commit, version)
	}
}

func TestParseImageRefWithDigest(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	digest := "@sha256:" + strings.Repeat("a", 64)
	for _, prefix := range []string{"sha-", ""} {
		tag, commit, version := parseImageRef("registry.example.com:5000/billing-service:" + prefix + sha + digest)
		if tag != prefix+sha || commit != sha || version != sha {
			t.Fatalf("digest-qualified metadata differs: %q %q %q", tag, commit, version)
		}
	}
	for _, ref := range []string{"registry.example.com:5000/billing-service" + digest, "billing-service" + digest} {
		tag, commit, version := parseImageRef(ref)
		if tag != "" || commit != "" || version != "" {
			t.Fatalf("digest-only image invented tag or source identity: %q %q %q", tag, commit, version)
		}
	}
}

func TestArrearsSuspendThresholdDefaultsToThreeDays(t *testing.T) {
	t.Setenv("APP_ENV", "test")
	t.Setenv("DATABASE_URL", "postgres://example")
	t.Setenv("INTERNAL_SERVICE_TOKEN", "token")
	t.Setenv("BILLING_INGEST_MODE", "push")
	t.Setenv("EXPORTER_BASE_URL", "")
	t.Setenv("EXPORTER_SOURCES_JSON", "")
	t.Setenv("ARREARS_SUSPEND_THRESHOLD", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if got, want := cfg.ArrearsSuspendThreshold, 3*24*time.Hour; got != want {
		t.Fatalf("ArrearsSuspendThreshold = %v, want %v", got, want)
	}
}

func TestArrearsSuspendThresholdOverride(t *testing.T) {
	t.Setenv("APP_ENV", "test")
	t.Setenv("DATABASE_URL", "postgres://example")
	t.Setenv("INTERNAL_SERVICE_TOKEN", "token")
	t.Setenv("BILLING_INGEST_MODE", "push")
	t.Setenv("EXPORTER_BASE_URL", "")
	t.Setenv("EXPORTER_SOURCES_JSON", "")
	t.Setenv("ARREARS_SUSPEND_THRESHOLD", "48h")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if got, want := cfg.ArrearsSuspendThreshold, 48*time.Hour; got != want {
		t.Fatalf("ArrearsSuspendThreshold = %v, want %v", got, want)
	}
}

func TestDualBucketQuotaEnforceDefaultsFalseAndParsesBool(t *testing.T) {
	t.Setenv("APP_ENV", "test")
	t.Setenv("DATABASE_URL", "postgres://example")
	t.Setenv("INTERNAL_SERVICE_TOKEN", "token")
	t.Setenv("BILLING_INGEST_MODE", "push")
	t.Setenv("EXPORTER_BASE_URL", "")
	t.Setenv("EXPORTER_SOURCES_JSON", "")
	t.Setenv("DUAL_BUCKET_QUOTA_ENFORCE", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.DualBucketQuotaEnforce {
		t.Fatalf("expected DualBucketQuotaEnforce to default to false")
	}

	t.Setenv("DUAL_BUCKET_QUOTA_ENFORCE", "true")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if !cfg.DualBucketQuotaEnforce {
		t.Fatalf("expected DualBucketQuotaEnforce=true when env is set")
	}
}

func TestCoreV1PostgresEnabledDefaultsFalseAndParsesBool(t *testing.T) {
	t.Setenv("APP_ENV", "test")
	t.Setenv("DATABASE_URL", "postgres://example")
	t.Setenv("INTERNAL_SERVICE_TOKEN", "token")
	t.Setenv("BILLING_INGEST_MODE", "push")
	t.Setenv("EXPORTER_BASE_URL", "")
	t.Setenv("EXPORTER_SOURCES_JSON", "")
	t.Setenv("CORE_V1_POSTGRES_ENABLED", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.CoreV1PostgresEnabled {
		t.Fatalf("expected CoreV1PostgresEnabled to default to false")
	}

	t.Setenv("CORE_V1_POSTGRES_ENABLED", "true")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if !cfg.CoreV1PostgresEnabled {
		t.Fatalf("expected CoreV1PostgresEnabled=true when env is set")
	}
}

func TestDisabledIngestModeSuppressesPullAndSources(t *testing.T) {
	t.Setenv("APP_ENV", "test")
	t.Setenv("DATABASE_URL", "postgres://example")
	t.Setenv("INTERNAL_SERVICE_TOKEN", "token")
	t.Setenv("BILLING_INGEST_MODE", "disabled")
	t.Setenv("EXPORTER_BASE_URL", "https://ignored.example")
	t.Setenv("EXPORTER_SOURCES_JSON", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("load disabled config: %v", err)
	}
	if cfg.IngestMode != "disabled" || !cfg.IngestDisabled() || cfg.PullEnabled {
		t.Fatalf("unexpected disabled config: %#v", cfg)
	}
	if len(cfg.ExporterSources) != 0 {
		t.Fatalf("disabled mode must clear exporter pull sources: %#v", cfg.ExporterSources)
	}
}

func TestInvalidIngestModeMentionsDisabledOption(t *testing.T) {
	t.Setenv("APP_ENV", "test")
	t.Setenv("DATABASE_URL", "postgres://example")
	t.Setenv("INTERNAL_SERVICE_TOKEN", "token")
	t.Setenv("BILLING_INGEST_MODE", "sideways")

	_, err := Load()
	if err == nil {
		t.Fatal("expected error for invalid BILLING_INGEST_MODE")
	}
	if !strings.Contains(err.Error(), "push, pull, or disabled") {
		t.Fatalf("unexpected error message: %v", err)
	}
}

func TestDatabasePoolLifecycleDefaults(t *testing.T) {
	t.Setenv("APP_ENV", "test")
	t.Setenv("DATABASE_URL", "postgres://example")
	t.Setenv("INTERNAL_SERVICE_TOKEN", "token")
	t.Setenv("BILLING_INGEST_MODE", "push")
	t.Setenv("DB_CONN_MAX_IDLE_TIME", "")
	t.Setenv("DB_CONN_MAX_LIFETIME", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.DatabaseConnMaxIdleTime != DefaultDBConnMaxIdleTime {
		t.Fatalf("DatabaseConnMaxIdleTime = %v, want %v", cfg.DatabaseConnMaxIdleTime, DefaultDBConnMaxIdleTime)
	}
	if cfg.DatabaseConnMaxLifetime != DefaultDBConnMaxLifetime {
		t.Fatalf("DatabaseConnMaxLifetime = %v, want %v", cfg.DatabaseConnMaxLifetime, DefaultDBConnMaxLifetime)
	}
}

func TestDatabasePoolLifecycleOverrides(t *testing.T) {
	t.Setenv("APP_ENV", "test")
	t.Setenv("DATABASE_URL", "postgres://example")
	t.Setenv("INTERNAL_SERVICE_TOKEN", "token")
	t.Setenv("BILLING_INGEST_MODE", "push")
	t.Setenv("DB_CONN_MAX_IDLE_TIME", "2m")
	t.Setenv("DB_CONN_MAX_LIFETIME", "15m")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.DatabaseConnMaxIdleTime != 2*time.Minute {
		t.Fatalf("DatabaseConnMaxIdleTime = %v, want 2m", cfg.DatabaseConnMaxIdleTime)
	}
	if cfg.DatabaseConnMaxLifetime != 15*time.Minute {
		t.Fatalf("DatabaseConnMaxLifetime = %v, want 15m", cfg.DatabaseConnMaxLifetime)
	}
}

func TestDatabasePoolLifecycleRejectsInvalidValues(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  string
		val  string
	}{
		{name: "idle invalid", key: "DB_CONN_MAX_IDLE_TIME", val: "not-a-duration"},
		{name: "idle zero", key: "DB_CONN_MAX_IDLE_TIME", val: "0s"},
		{name: "idle negative", key: "DB_CONN_MAX_IDLE_TIME", val: "-1m"},
		{name: "lifetime invalid", key: "DB_CONN_MAX_LIFETIME", val: "bogus"},
		{name: "lifetime zero", key: "DB_CONN_MAX_LIFETIME", val: "0s"},
		{name: "lifetime negative", key: "DB_CONN_MAX_LIFETIME", val: "-5m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("APP_ENV", "test")
			t.Setenv("DATABASE_URL", "postgres://example")
			t.Setenv("INTERNAL_SERVICE_TOKEN", "token")
			t.Setenv("BILLING_INGEST_MODE", "push")
			t.Setenv("DB_CONN_MAX_IDLE_TIME", "")
			t.Setenv("DB_CONN_MAX_LIFETIME", "")
			t.Setenv(tc.key, tc.val)

			if _, err := Load(); err == nil {
				t.Fatalf("expected error for %s=%q", tc.key, tc.val)
			}
		})
	}
}
