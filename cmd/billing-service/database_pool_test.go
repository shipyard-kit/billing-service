package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"testing"
	"time"

	"billing-service/internal/config"
)

type stubPoolConnector struct{}

func (stubPoolConnector) Connect(context.Context) (driver.Conn, error) { return stubPoolConn{}, nil }
func (stubPoolConnector) Driver() driver.Driver                        { return stubPoolDriver{} }

type stubPoolDriver struct{}

func (stubPoolDriver) Open(string) (driver.Conn, error) { return stubPoolConn{}, nil }

type stubPoolConn struct{}

func (stubPoolConn) Prepare(string) (driver.Stmt, error) { return nil, nil }
func (stubPoolConn) Close() error                        { return nil }
func (stubPoolConn) Begin() (driver.Tx, error)           { return nil, nil }
func (stubPoolConn) Ping(context.Context) error          { return nil }

func TestResolveDatabasePoolLimitsDefaultsAndOverrides(t *testing.T) {
	t.Parallel()

	gotDefault := resolveDatabasePoolLimits(config.Config{
		DatabaseMaxOpenConns: 5,
		DatabaseMaxIdleConns: 2,
	})
	if gotDefault.maxOpen != 5 || gotDefault.maxIdle != 2 {
		t.Fatalf("default pool counts = (%d, %d), want (5, 2)", gotDefault.maxOpen, gotDefault.maxIdle)
	}
	if gotDefault.connMaxIdleTime != config.DefaultDBConnMaxIdleTime || gotDefault.connMaxLifetime != config.DefaultDBConnMaxLifetime {
		t.Fatalf("default lifecycle = (%v, %v), want (%v, %v)", gotDefault.connMaxIdleTime, gotDefault.connMaxLifetime, config.DefaultDBConnMaxIdleTime, config.DefaultDBConnMaxLifetime)
	}

	gotCustom := resolveDatabasePoolLimits(config.Config{
		DatabaseMaxOpenConns:    4,
		DatabaseMaxIdleConns:    1,
		DatabaseConnMaxIdleTime: 2 * time.Minute,
		DatabaseConnMaxLifetime: 15 * time.Minute,
	})
	if gotCustom.connMaxIdleTime != 2*time.Minute || gotCustom.connMaxLifetime != 15*time.Minute {
		t.Fatalf("custom lifecycle = (%v, %v), want (2m, 15m)", gotCustom.connMaxIdleTime, gotCustom.connMaxLifetime)
	}
}

func TestConfigureDatabasePoolEnforcesLimitsAndLifecycle(t *testing.T) {
	t.Parallel()

	t.Run("idle time closes idle connection", func(t *testing.T) {
		db := sql.OpenDB(stubPoolConnector{})
		defer db.Close()

		configureDatabasePool(db, config.Config{
			DatabaseMaxOpenConns:    4,
			DatabaseMaxIdleConns:    1,
			DatabaseConnMaxIdleTime: 25 * time.Millisecond,
			DatabaseConnMaxLifetime: time.Minute,
		})
		if got := db.Stats().MaxOpenConnections; got != 4 {
			t.Fatalf("MaxOpenConnections = %d, want 4", got)
		}
		if err := db.PingContext(context.Background()); err != nil {
			t.Fatalf("ping: %v", err)
		}

		// database/sql's background connectionCleaner enforces a 1s minimum tick.
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if db.Stats().MaxIdleTimeClosed >= 1 {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("expected MaxIdleTimeClosed >= 1, got stats %+v", db.Stats())
	})

	t.Run("max lifetime closes aged connection", func(t *testing.T) {
		db := sql.OpenDB(stubPoolConnector{})
		defer db.Close()

		configureDatabasePool(db, config.Config{
			DatabaseMaxOpenConns:    4,
			DatabaseMaxIdleConns:    1,
			DatabaseConnMaxIdleTime: time.Minute,
			DatabaseConnMaxLifetime: 25 * time.Millisecond,
		})
		if err := db.PingContext(context.Background()); err != nil {
			t.Fatalf("ping: %v", err)
		}
		time.Sleep(40 * time.Millisecond)
		if err := db.PingContext(context.Background()); err != nil {
			t.Fatalf("second ping after lifetime expiry: %v", err)
		}
		if got := db.Stats().MaxLifetimeClosed; got < 1 {
			t.Fatalf("expected MaxLifetimeClosed >= 1, got stats %+v", db.Stats())
		}
	})
}
