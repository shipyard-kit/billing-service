package main

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

func nativeCheckpointRelations(version, count int, dirty bool) (int, error) {
	if count != 1 || dirty {
		return 0, errors.New("Billing native runtime requires the exact clean checkpoint")
	}
	// Reviewed Accounts catalogs plus Billing's owned cloud_vendor_costs table.
	// Admit exact checkpoints only: a newer version is not automatically safe.
	switch version {
	case 2026100701:
		return 53, nil
	case 2026101502:
		return 64, nil
	case 2026101703, 2026101901, 2026101902:
		// Accounts' reviewed email preferences/campaign catalog adds nine
		// business relations to 2026101502. Migration receipts are metadata.
		return 73, nil
	case 2026102002:
		// Accounts' pinned native artifact adds subscription_lifecycle_states
		// and team_agent_enrollments. Billing's owned table contract is unchanged.
		return 75, nil
	case 2026112401, 2026120901:
		// Accounts native 2026112401 has 80 business tables; Billing owns one.
		return 81, nil
	default:
		return 0, errors.New("Billing native runtime requires a reviewed clean checkpoint")
	}
}

func verifyNativeRuntimeCheckpoint(ctx context.Context, db *sql.DB) (uint, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return 0, errors.New("Billing native runtime schema unavailable")
	}
	defer tx.Rollback()
	var database string
	var pgVersion, count, version int
	var dirty bool
	if tx.QueryRowContext(ctx, `SELECT current_database(),current_setting('server_version_num')::int`).Scan(&database, &pgVersion) != nil || database != "account" || pgVersion < 170000 || pgVersion >= 180000 {
		return 0, errors.New("Billing native runtime requires PostgreSQL17 account database")
	}
	if tx.QueryRowContext(ctx, `SELECT count(*),coalesce(min(version),0),coalesce(bool_or(dirty),true) FROM public.schema_migrations`).Scan(&count, &version, &dirty) != nil {
		return 0, errors.New("Billing native runtime requires the exact clean checkpoint")
	}
	expectedRelations, err := nativeCheckpointRelations(version, count, dirty)
	if err != nil {
		return 0, err
	}
	if version == 2026101901 || version == 2026101902 {
		for _, step := range []struct {
			from, to int
			hash     string
		}{
			{2026101703, 2026101901, "b9fee298512e7d888fe619917c8238120f0e227f4ea348e59397d074c41f878d"},
			{2026101901, 2026101902, "53f9aaf7c56a14fd7c132c6649b79582cd2063f8903b94efb4e23cbf4895437c"},
		} {
			if step.to > version {
				continue
			}
			var from int
			var hash string
			if err := tx.QueryRowContext(ctx, `SELECT from_version,sql_sha256 FROM public.accounts_controlled_migration_history WHERE to_version=$1`, step.to).Scan(&from, &hash); err != nil || from != step.from || hash != step.hash {
				return 0, errors.New("Billing catalog migration receipt differs")
			}
		}
	}
	if tx.QueryRowContext(ctx, `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND c.relkind IN ('r','p','v','m','f') AND c.relname NOT IN ('schema_migrations','system_release_checkpoints','accounts_controlled_migration_history')`).Scan(&count) != nil || count != expectedRelations {
		return 0, errors.New("Billing native runtime shared table scope differs")
	}
	expected := map[string]string{"id": "uuid:false", "provider": "character varying(50):false", "account_id": "character varying(100):false",
		"service_name": "character varying(100):false", "region": "character varying(100):false", "usage_start_time": "timestamp with time zone:false",
		"usage_end_time": "timestamp with time zone:false", "cost_amount": "double precision:false", "currency": "character varying(10):false",
		"usage_quantity": "double precision:true", "usage_unit": "character varying(50):true", "created_at": "timestamp with time zone:false"}
	rows, err := tx.QueryContext(ctx, `SELECT attname,format_type(atttypid,atttypmod)||':'||(NOT attnotnull)::text FROM pg_attribute WHERE attrelid=to_regclass('public.cloud_vendor_costs') AND attnum>0 AND NOT attisdropped`)
	if err != nil {
		return 0, errors.New("Billing owned native catalog unavailable")
	}
	for rows.Next() {
		var name, definition string
		if rows.Scan(&name, &definition) != nil || expected[name] != definition {
			rows.Close()
			return 0, errors.New("Billing owned native column differs")
		}
		delete(expected, name)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(expected) != 0 {
		return 0, errors.New("Billing owned native scope incomplete")
	}
	var primaryKey string
	if tx.QueryRowContext(ctx, `SELECT string_agg(a.attname,',' ORDER BY k.ord) FROM pg_constraint c CROSS JOIN LATERAL unnest(c.conkey) WITH ORDINALITY k(num,ord) JOIN pg_attribute a ON a.attrelid=c.conrelid AND a.attnum=k.num WHERE c.conrelid=to_regclass('public.cloud_vendor_costs') AND c.contype='p'`).Scan(&primaryKey) != nil || primaryKey != "id" {
		return 0, errors.New("Billing owned native key differs")
	}
	var uniqueKey string
	if tx.QueryRowContext(ctx, `SELECT string_agg(a.attname,',' ORDER BY k.ord) FROM pg_constraint c CROSS JOIN LATERAL unnest(c.conkey) WITH ORDINALITY k(num,ord) JOIN pg_attribute a ON a.attrelid=c.conrelid AND a.attnum=k.num WHERE c.conrelid=to_regclass('public.cloud_vendor_costs') AND c.contype='u' AND c.conname='uq_cloud_vendor_cost_period' AND c.convalidated`).Scan(&uniqueKey) != nil || uniqueKey != "provider,account_id,service_name,region,usage_start_time" {
		return 0, errors.New("Billing owned native upsert key differs")
	}
	var visible bool
	if tx.QueryRowContext(ctx, `SELECT has_table_privilege(current_user,'public.cloud_vendor_costs','SELECT') AND NOT row_security_active('public.cloud_vendor_costs')`).Scan(&visible) != nil || !visible {
		return 0, errors.New("Billing owned native visibility unproven")
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return uint(version), nil
}
