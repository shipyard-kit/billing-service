package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"billing-service/internal/config"
	"billing-service/internal/dbruntime"
	"billing-service/internal/exporter"
	"billing-service/internal/httpapi"
	"billing-service/internal/observability"
	"billing-service/internal/repository"
	"billing-service/internal/service"

	_ "github.com/jackc/pgx/v5/stdlib"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatal(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := runBilling(ctx, cfg); err != nil {
		log.Fatal(err)
	}
}

func runBilling(ctx context.Context, cfg config.Config) error {
	if cfg.DatabaseRuntime.Managed() {
		reviewed, dsn, err := dbruntime.FromEnvironment()
		if err != nil {
			return err
		}
		if reviewed != cfg.DatabaseRuntime || dsn != cfg.DatabaseURL {
			return fmt.Errorf("managed Billing runtime differs from explicit deployment controls")
		}
	}
	shutdownTracing, tracingProvider, err := observability.ConfigureTracing(ctx, "web-saas-billing")
	if err != nil {
		log.Printf("tracing disabled: %v", err)
	} else {
		defer func() {
			if err := shutdownTracing(context.Background()); err != nil {
				log.Printf("flush traces: %v", err)
			}
		}()
	}

	var runtimeHandler http.Handler
	if cfg.DatabaseRuntime.Role == "standby" {
		runtimeHandler = cfg.DatabaseRuntime.Wrap(nil, cfg.RuntimeImageMetadata)
	} else {
		db, err := openDatabase(ctx, cfg)
		if err != nil {
			return err
		}
		defer db.Close()

		repo := repository.NewPostgres(db, cfg.DualBucketQuotaEnforce)
		svc := service.New(
			cfg,
			exporter.NewClient(cfg.InternalServiceToken),
			repo,
		)
		if cfg.DatabaseRuntime.Managed() {
			schemaVersion, err := verifyNativeRuntimeCheckpoint(ctx, db)
			if err != nil {
				return err
			}
			cfg.DatabaseRuntime.SchemaVersion = schemaVersion
		}

		svc.Start(ctx)

		logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{})).With(
			observability.RuntimeLogAttrs("web-saas-billing")...,
		)
		slog.SetDefault(logger)

		// Initialize and start FinOps Syncer (Cloud Billing)
		if cfg.DatabaseRuntime.MayRunBackgroundWriters() && !cfg.IngestDisabled() {
			finopsSyncer := service.NewFinOpsSyncer(repo, logger, cfg)
			go finopsSyncer.Start(ctx)
			suspendSyncer := service.NewSuspendSyncer(repo, cfg.ArrearsSuspendThreshold, cfg.ArrearsSweepInterval, logger)
			go suspendSyncer.Start(ctx)
		} else if cfg.IngestDisabled() {
			logger.Info("background finops and arrears suspend writers disabled", "ingest_mode", cfg.IngestMode)
		}

		handler := httpapi.New(svc, cfg.InternalServiceToken, db)
		if cfg.CoreV1PostgresEnabled {
			handler.WithCoreV1Store(repository.NewPostgresCoreV1Store(db))
		}
		runtimeHandler = cfg.DatabaseRuntime.Wrap(handler.Routes(), cfg.RuntimeImageMetadata)
	}
	logger := slog.Default()

	server := &http.Server{
		Addr: cfg.ListenAddr,
		Handler: observability.WrapHTTPHandler(
			tracingProvider,
			"web-saas-billing",
			"billing.request",
			observability.RequestLogger(logger, runtimeHandler),
		),
	}

	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if server.Shutdown(shutdown) != nil {
			_ = server.Close()
		}
	}()

	log.Printf("billing-service listening on %s", cfg.ListenAddr)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

type databasePoolLimits struct {
	maxOpen         int
	maxIdle         int
	connMaxIdleTime time.Duration
	connMaxLifetime time.Duration
}

func resolveDatabasePoolLimits(cfg config.Config) databasePoolLimits {
	connMaxIdleTime := cfg.DatabaseConnMaxIdleTime
	if connMaxIdleTime <= 0 {
		connMaxIdleTime = config.DefaultDBConnMaxIdleTime
	}
	connMaxLifetime := cfg.DatabaseConnMaxLifetime
	if connMaxLifetime <= 0 {
		connMaxLifetime = config.DefaultDBConnMaxLifetime
	}
	return databasePoolLimits{
		maxOpen:         cfg.DatabaseMaxOpenConns,
		maxIdle:         cfg.DatabaseMaxIdleConns,
		connMaxIdleTime: connMaxIdleTime,
		connMaxLifetime: connMaxLifetime,
	}
}

func configureDatabasePool(db *sql.DB, cfg config.Config) {
	if db == nil {
		return
	}
	limits := resolveDatabasePoolLimits(cfg)
	if limits.maxOpen > 0 {
		db.SetMaxOpenConns(limits.maxOpen)
	}
	if limits.maxIdle >= 0 {
		db.SetMaxIdleConns(limits.maxIdle)
	}
	db.SetConnMaxIdleTime(limits.connMaxIdleTime)
	db.SetConnMaxLifetime(limits.connMaxLifetime)
}

// openDatabase validates the one configured primary before the HTTP server is
// exposed. It retries startup races (for example, a local PostgreSQL container
// or a freshly reachable Supabase pooler), but never tries another database
// endpoint. Switching primary is an explicit deployment/Vault change followed
// by a process restart.
func openDatabase(ctx context.Context, cfg config.Config) (*sql.DB, error) {
	var lastErr error
	for attempt := 1; attempt <= cfg.DatabaseStartupRetries; attempt++ {
		db, err := observability.OpenPostgres(cfg.DatabaseURL)
		if err == nil {
			configureDatabasePool(db, cfg)
			pingCtx, cancel := context.WithTimeout(ctx, cfg.DatabasePingTimeout)
			err = db.PingContext(pingCtx)
			cancel()
		}
		if err == nil {
			return db, nil
		}
		lastErr = err
		if db != nil {
			_ = db.Close()
		}
		if attempt == cfg.DatabaseStartupRetries {
			break
		}
		timer := time.NewTimer(cfg.DatabaseRetryInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	return nil, fmt.Errorf("database primary is not ready after %d attempts: %w", cfg.DatabaseStartupRetries, lastErr)
}
