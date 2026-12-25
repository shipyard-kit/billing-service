package config

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"billing-service/internal/dbruntime"
	"github.com/joho/godotenv"
)

type ExporterSource struct {
	SourceID       string
	BaseURL        string
	ExpectedNodeID string
	ExpectedEnv    string
	Enabled        bool
	TimeoutSeconds int
}

const (
	// DefaultDBConnMaxIdleTime keeps idle Go pool connections shorter than
	// PostgreSQL's idle_session_timeout (10m) to avoid stale-conn EOF races.
	DefaultDBConnMaxIdleTime = 5 * time.Minute
	// DefaultDBConnMaxLifetime bounds connection age so long-lived backends
	// recycle periodically and release accumulated per-session memory.
	DefaultDBConnMaxLifetime = 30 * time.Minute
)

type Config struct {
	DatabaseRuntime dbruntime.Config
	ImageRef        string
	ImageTag        string
	ImageCommit     string
	ImageVersion    string
	ExporterBaseURL string
	ExporterSources []ExporterSource
	// IngestMode is the authoritative usage ingestion path. The default is
	// push: Vector delivers exporter snapshots to Billing. Direct exporter
	// pulling is retained only as an explicit compatibility mode, and
	// disabled suppresses all background ingestion/writers for Mode A canary.
	IngestMode                string
	PullEnabled               bool
	InternalServiceToken      string
	DatabaseURL               string
	DatabaseMaxOpenConns      int
	DatabaseMaxIdleConns      int
	DatabaseConnMaxIdleTime   time.Duration
	DatabaseConnMaxLifetime   time.Duration
	DatabasePingTimeout       time.Duration
	DatabaseStartupRetries    int
	DatabaseRetryInterval     time.Duration
	ListenAddr                string
	CollectInterval           time.Duration
	DefaultRegion             string
	SourceRevision            string
	PricePerByte              float64
	InitialIncludedQuotaBytes int64
	InitialBalance            float64

	// AWS FinOps Config
	AWSAccessKeyID     string
	AWSSecretAccessKey string

	// GCP FinOps Config
	GCPCredentialsJSON string
	GCPBillingProject  string
	GCPBillingDataset  string
	GCPBillingTable    string

	// Azure FinOps Config
	AzureTenantID       string
	AzureClientID       string
	AzureClientSecret   string
	AzureSubscriptionID string

	// OpenCost is an allocation source, never an authoritative cloud bill.
	OpenCostEndpoint  string
	OpenCostAuthToken string

	ArrearsSuspendThreshold time.Duration
	ArrearsSweepInterval    time.Duration
	DualBucketQuotaEnforce  bool
	CoreV1PostgresEnabled   bool
}

// IngestDisabled reports whether usage ingestion and background billing
// writers are explicitly suppressed (e.g. Mode A ephemeral Cloud Run canary).
func (c Config) IngestDisabled() bool {
	return c.IngestMode == "disabled"
}

// RuntimeImageMetadata uses the same IMAGE-derived fields as Service.Ping.
func (c Config) RuntimeImageMetadata() map[string]any {
	return map[string]any{"image": c.ImageRef, "tag": c.ImageTag, "commit": c.ImageCommit, "version": c.ImageVersion}
}

type rawExporterSource struct {
	SourceID       string `json:"source_id"`
	BaseURL        string `json:"base_url"`
	ExpectedNodeID string `json:"expected_node_id"`
	ExpectedEnv    string `json:"expected_env"`
	Enabled        *bool  `json:"enabled"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

func Load() (Config, error) {
	appEnv := strings.TrimSpace(os.Getenv("APP_ENV"))
	if appEnv == "" {
		appEnv = "dev"
	}

	// Progressively load env files, allowing overrides from more specific ones.
	_ = godotenv.Load(".env." + appEnv + ".local")
	_ = godotenv.Load(".env." + appEnv)
	_ = godotenv.Load() // fallback to .env

	imageRef := strings.TrimSpace(os.Getenv("IMAGE"))
	imageTag, imageCommit, imageVersion := parseImageRef(imageRef)
	runtime, managedDSN, err := dbruntime.FromEnvironment()
	if err != nil {
		return Config{}, err
	}
	databaseURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	// SUPABASE_CONNECT_URI is the canonical PostgreSQL connection URI for
	// Supabase runtime use. SUPABASE_CONNECT_URL is accepted as a transition
	// alias, while DATABASE_URL remains the VPS/self-hosted fallback.
	supabaseConnectURI := strings.TrimSpace(os.Getenv("SUPABASE_CONNECT_URI"))
	if supabaseConnectURI == "" {
		supabaseConnectURI = strings.TrimSpace(os.Getenv("SUPABASE_CONNECT_URL"))
	}
	if runtime.Managed() {
		databaseURL = managedDSN
	} else if supabaseConnectURI != "" {
		databaseURL = supabaseConnectURI
	}
	cfg := Config{
		DatabaseRuntime:        runtime,
		ImageRef:               imageRef,
		ImageTag:               imageTag,
		ImageCommit:            imageCommit,
		ImageVersion:           imageVersion,
		ExporterBaseURL:        strings.TrimRight(strings.TrimSpace(os.Getenv("EXPORTER_BASE_URL")), "/"),
		IngestMode:             strings.ToLower(strings.TrimSpace(os.Getenv("BILLING_INGEST_MODE"))),
		InternalServiceToken:   strings.TrimSpace(os.Getenv("INTERNAL_SERVICE_TOKEN")),
		DatabaseURL:            databaseURL,
		DatabaseMaxOpenConns:   int(parseIntEnv("DB_MAX_OPEN_CONNS", 5)),
		DatabaseMaxIdleConns:   int(parseIntEnv("DB_MAX_IDLE_CONNS", 2)),
		DatabasePingTimeout:    parseDurationEnv("DB_PING_TIMEOUT", 3*time.Second),
		DatabaseStartupRetries: int(parseIntEnv("DB_STARTUP_RETRIES", 15)),
		DatabaseRetryInterval:  parseDurationEnv("DB_RETRY_INTERVAL", 2*time.Second),
		ListenAddr:             strings.TrimSpace(os.Getenv("LISTEN_ADDR")),
		DefaultRegion:          strings.TrimSpace(os.Getenv("DEFAULT_REGION")),
		SourceRevision:         strings.TrimSpace(os.Getenv("SOURCE_REVISION")),

		// AWS FinOps Config
		AWSAccessKeyID:     strings.TrimSpace(os.Getenv("AWS_ACCESS_KEY_ID")),
		AWSSecretAccessKey: strings.TrimSpace(os.Getenv("AWS_SECRET_ACCESS_KEY")),

		// GCP FinOps Config
		GCPCredentialsJSON: strings.TrimSpace(os.Getenv("GCP_CREDENTIALS_JSON")),
		GCPBillingProject:  strings.TrimSpace(os.Getenv("GCP_BILLING_PROJECT")),
		GCPBillingDataset:  strings.TrimSpace(os.Getenv("GCP_BILLING_DATASET")),
		GCPBillingTable:    strings.TrimSpace(os.Getenv("GCP_BILLING_TABLE")),

		// Azure FinOps Config
		AzureTenantID:       strings.TrimSpace(os.Getenv("AZURE_TENANT_ID")),
		AzureClientID:       strings.TrimSpace(os.Getenv("AZURE_CLIENT_ID")),
		AzureClientSecret:   strings.TrimSpace(os.Getenv("AZURE_CLIENT_SECRET")),
		AzureSubscriptionID: strings.TrimSpace(os.Getenv("AZURE_SUBSCRIPTION_ID")),

		OpenCostEndpoint:  strings.TrimRight(strings.TrimSpace(os.Getenv("OPENCOST_ENDPOINT")), "/"),
		OpenCostAuthToken: strings.TrimSpace(os.Getenv("OPENCOST_AUTH_TOKEN")),
	}
	if cfg.ListenAddr == "" {
		port := strings.TrimSpace(os.Getenv("PORT"))
		if port == "" {
			cfg.ListenAddr = ":8081"
		} else {
			cfg.ListenAddr = ":" + port
		}
	}
	if cfg.SourceRevision == "" {
		cfg.SourceRevision = "billing-service-v1"
	}
	if cfg.IngestMode == "" {
		cfg.IngestMode = "push"
	}
	switch cfg.IngestMode {
	case "push":
		cfg.PullEnabled = false
	case "pull":
		cfg.PullEnabled = true
	case "disabled":
		cfg.PullEnabled = false
		cfg.ExporterSources = nil
	default:
		return Config{}, fmt.Errorf("BILLING_INGEST_MODE must be push, pull, or disabled, got %q", cfg.IngestMode)
	}

	if cfg.DatabaseURL == "" {
		return Config{}, fmt.Errorf("DATABASE_URL is required")
	}
	if cfg.DatabaseMaxOpenConns < 1 {
		return Config{}, fmt.Errorf("DB_MAX_OPEN_CONNS must be greater than zero")
	}
	if cfg.DatabaseMaxIdleConns < 0 || cfg.DatabaseMaxIdleConns > cfg.DatabaseMaxOpenConns {
		return Config{}, fmt.Errorf("DB_MAX_IDLE_CONNS must be between 0 and DB_MAX_OPEN_CONNS")
	}
	connMaxIdleTime, err := parsePositiveDurationEnv("DB_CONN_MAX_IDLE_TIME", DefaultDBConnMaxIdleTime)
	if err != nil {
		return Config{}, err
	}
	cfg.DatabaseConnMaxIdleTime = connMaxIdleTime
	connMaxLifetime, err := parsePositiveDurationEnv("DB_CONN_MAX_LIFETIME", DefaultDBConnMaxLifetime)
	if err != nil {
		return Config{}, err
	}
	cfg.DatabaseConnMaxLifetime = connMaxLifetime
	if cfg.DatabasePingTimeout <= 0 {
		return Config{}, fmt.Errorf("DB_PING_TIMEOUT must be greater than zero")
	}
	if cfg.DatabaseStartupRetries < 1 {
		return Config{}, fmt.Errorf("DB_STARTUP_RETRIES must be greater than zero")
	}
	if cfg.DatabaseRetryInterval < 0 {
		return Config{}, fmt.Errorf("DB_RETRY_INTERVAL must not be negative")
	}
	// Standby constructs no business handler or exporter and rejects every
	// business request. Requiring a real service token there would distribute
	// an unused credential and prevent the isolated runtime qualification.
	if cfg.InternalServiceToken == "" && runtime.Role != dbruntime.Standby {
		return Config{}, fmt.Errorf("INTERNAL_SERVICE_TOKEN is required")
	}

	if cfg.PullEnabled {
		sources, err := loadExporterSources(cfg.ExporterBaseURL, strings.TrimSpace(os.Getenv("EXPORTER_SOURCES_JSON")))
		if err != nil {
			return Config{}, err
		}
		cfg.ExporterSources = sources
	}

	interval := strings.TrimSpace(os.Getenv("COLLECT_INTERVAL"))
	if interval == "" {
		cfg.CollectInterval = time.Minute
	} else {
		parsed, err := time.ParseDuration(interval)
		if err != nil {
			return Config{}, fmt.Errorf("parse COLLECT_INTERVAL: %w", err)
		}
		cfg.CollectInterval = parsed
	}

	cfg.PricePerByte = parseFloatEnv("PRICE_PER_BYTE", 0)
	cfg.InitialBalance = parseFloatEnv("INITIAL_BALANCE", 0)
	cfg.InitialIncludedQuotaBytes = parseIntEnv("INITIAL_INCLUDED_QUOTA_BYTES", 0)
	cfg.DualBucketQuotaEnforce = parseBoolEnv("DUAL_BUCKET_QUOTA_ENFORCE", false)
	cfg.CoreV1PostgresEnabled = parseBoolEnv("CORE_V1_POSTGRES_ENABLED", false)

	arrearsSuspendThreshold := strings.TrimSpace(os.Getenv("ARREARS_SUSPEND_THRESHOLD"))
	if arrearsSuspendThreshold == "" {
		cfg.ArrearsSuspendThreshold = 3 * 24 * time.Hour
	} else {
		parsed, err := time.ParseDuration(arrearsSuspendThreshold)
		if err != nil {
			return Config{}, fmt.Errorf("parse ARREARS_SUSPEND_THRESHOLD: %w", err)
		}
		cfg.ArrearsSuspendThreshold = parsed
	}

	arrearsSweepInterval := strings.TrimSpace(os.Getenv("ARREARS_SWEEP_INTERVAL"))
	if arrearsSweepInterval == "" {
		cfg.ArrearsSweepInterval = time.Hour
	} else {
		parsed, err := time.ParseDuration(arrearsSweepInterval)
		if err != nil {
			return Config{}, fmt.Errorf("parse ARREARS_SWEEP_INTERVAL: %w", err)
		}
		cfg.ArrearsSweepInterval = parsed
	}
	return cfg, nil
}

var fullSHARegexp = regexp.MustCompile(`^[a-f0-9]{40}$`)

func parseImageRef(imageRef string) (tag, commit, version string) {
	trimmed := strings.TrimSpace(imageRef)
	if trimmed == "" {
		return "", "", ""
	}
	// The digest selects immutable bytes; source identity remains in the tag.
	// Do not parse the sha256 separator (or a registry port) as an image tag.
	trimmed, _, _ = strings.Cut(trimmed, "@")
	colon := strings.LastIndex(trimmed, ":")
	if colon <= strings.LastIndex(trimmed, "/") || colon == len(trimmed)-1 {
		return "", "", ""
	}
	tag = trimmed[colon+1:]
	switch {
	case strings.HasPrefix(tag, "sha-") && fullSHARegexp.MatchString(strings.TrimPrefix(tag, "sha-")):
		commit = strings.TrimPrefix(tag, "sha-")
	case fullSHARegexp.MatchString(tag):
		commit = tag
	}
	if commit != "" {
		version = commit
	}
	return tag, commit, version
}

func loadExporterSources(legacyBaseURL, rawJSON string) ([]ExporterSource, error) {
	if rawJSON == "" {
		if legacyBaseURL == "" {
			return nil, fmt.Errorf("EXPORTER_SOURCES_JSON or EXPORTER_BASE_URL is required")
		}
		return []ExporterSource{{
			SourceID:       "default",
			BaseURL:        strings.TrimRight(strings.TrimSpace(legacyBaseURL), "/"),
			Enabled:        true,
			TimeoutSeconds: 15,
		}}, nil
	}

	var rawSources []rawExporterSource
	if err := json.Unmarshal([]byte(rawJSON), &rawSources); err != nil {
		return nil, fmt.Errorf("parse EXPORTER_SOURCES_JSON: %w", err)
	}
	if len(rawSources) == 0 {
		return nil, fmt.Errorf("EXPORTER_SOURCES_JSON must define at least one source")
	}

	sources := make([]ExporterSource, 0, len(rawSources))
	for _, raw := range rawSources {
		source := ExporterSource{
			SourceID:       strings.TrimSpace(raw.SourceID),
			BaseURL:        strings.TrimRight(strings.TrimSpace(raw.BaseURL), "/"),
			ExpectedNodeID: strings.TrimSpace(raw.ExpectedNodeID),
			ExpectedEnv:    strings.TrimSpace(raw.ExpectedEnv),
			Enabled:        true,
			TimeoutSeconds: raw.TimeoutSeconds,
		}
		if raw.Enabled != nil {
			source.Enabled = *raw.Enabled
		}
		if source.SourceID == "" {
			return nil, fmt.Errorf("EXPORTER_SOURCES_JSON source_id is required")
		}
		if source.BaseURL == "" {
			return nil, fmt.Errorf("EXPORTER_SOURCES_JSON base_url is required for source %s", source.SourceID)
		}
		if source.TimeoutSeconds <= 0 {
			source.TimeoutSeconds = 15
		}
		sources = append(sources, source)
	}
	return sources, nil
}

func parseFloatEnv(key string, fallback float64) float64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return fallback
	}
	return parsed
}

func parseIntEnv(key string, fallback int64) int64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return fallback
	}
	return parsed
}

func parseBoolEnv(key string, fallback bool) bool {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(raw)
	if err != nil {
		return fallback
	}
	return parsed
}

func parseDurationEnv(key string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return fallback
	}
	return parsed
}

func parsePositiveDurationEnv(key string, fallback time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("parse %s: %w", key, err)
	}
	if parsed <= 0 {
		return 0, fmt.Errorf("%s must be greater than zero", key)
	}
	return parsed, nil
}
