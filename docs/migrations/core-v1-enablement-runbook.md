# Core API v1 Migration & Enablement Runbook

This runbook governs applying `sql/migrations/2026122301_core_v1_tables.up.sql`
and enabling `CORE_V1_POSTGRES_ENABLED=true` on `web-saas-billing-primary`.

> **Safety boundary**: Do **not** execute ad-hoc SQL mutations from CI or local
> agent sessions. Live schema execution belongs to reviewed Playbooks /
> `migratectl` / controlled database maintenance workflows.

## 1. Verified Schema Divergence (PROD Read-Only Audit)

Verified read-only on `prod-k3s-v6` PostgreSQL 18.7 (`account` database):

| Owner | Migration | Tables | Live PROD State |
| --- | --- | --- | --- |
| `shipyard-kit/billing-service` | `2026122301_core_v1_tables.up.sql` | `core_v1_entitlements`, `core_v1_idempotency_keys`, `core_v1_usage_events`, `core_v1_audit_events` | **0 of 4 exist** |
| `shipyard-kit/accounts` | `2026122302` | `core_entitlement_decisions`, `core_idempotency_keys`, `core_usage_events` (plus `audit_logs` columns) | **3 of 3 exist (0 rows)** |

`web-saas-billing-primary` currently does **not** set `CORE_V1_POSTGRES_ENABLED`
(defaults to `false` in `internal/config/config.go`). While `false`,
`cmd/billing-service/main.go` does not attach `PostgresCoreV1Store`, and Core API v1
endpoints return `503 core_v1_store_unconfigured`.

The `billing-service` `core_v1_*` tables and `accounts` `core_*` tables have
separate namespaces and do not collide in `public`.

## 2. Manifest & `ControlledMigrate` Invariants

Pinned artifact:

- Migration: `sql/migrations/2026122301_core_v1_tables.up.sql`
- Manifest: `sql/core-v1.manifest.json`
- SHA-256: `8eedf5fdb3b3bf776588aae7dfb091529af628965672e901cbcc279569686481`
- Tables (4):
  1. `public.core_v1_entitlements` (PK: `tenant_id, product_id`)
  2. `public.core_v1_idempotency_keys` (PK: `tenant_id, operation, idempotency_key`)
  3. `public.core_v1_usage_events` (PK: `tenant_id, product_id, event_id`)
  4. `public.core_v1_audit_events` (PK: `tenant_id, event_id`)
- Secondary indexes (4):
  1. `idx_core_v1_entitlements_tenant_updated`
  2. `idx_core_v1_usage_events_tenant_product_time`
  3. `idx_core_v1_audit_events_tenant_cursor`
  4. `idx_core_v1_audit_events_tenant_product_time`

**`ControlledMigrate` single-transaction invariant:**
The migration runs inside a single PostgreSQL transaction (`BEGIN ... COMMIT`).
Therefore:

- **No `CONCURRENTLY`** (`CREATE INDEX CONCURRENTLY`, `DROP INDEX CONCURRENTLY`,
  `REINDEX ... CONCURRENTLY` are forbidden because PostgreSQL rejects them
  inside a transaction block).
- **Additive-only**: no `DROP`, `TRUNCATE`, `DELETE`, `UPDATE`, `INSERT`,
  `ALTER`, `GRANT`, `REVOKE`, no business seeds, and no `IF NOT EXISTS`
  (a repeated run must refuse rather than silently accept drifted shape).
- **No destructive down migration** (`down_migration: null` in
  `sql/core-v1.manifest.json`), matching `sql/NATIVE_FINOPS.md`.

## 3. Step 1 — Offline & Read-Only Live Preflight

1. Verify source manifest and SQL invariants offline:

   ```bash
   python3 scripts/verify-core-v1-schema.py --sql-only
   ```

   Expect exit code `0`, `"status": "pass"`, `"additive_only": true`,
   `"single_transaction_safe": true`.

2. Run strictly read-only preflight against the target database (enforces
   `PGOPTIONS="-c default_transaction_read_only=on"` and verifies
   `SHOW transaction_read_only = on` before inspecting catalog tables):

   ```bash
   python3 scripts/verify-core-v1-schema.py --dsn "postgresql://<ro_user>@<host>:5432/account?sslmode=require"
   ```

   Before applying the migration, expect exit code `2`, `"status": "not_ready"`,
   and `"missing_tables"` listing all 4 `core_v1_*` tables. The report also records
   `accounts_core_tables_present` for cross-team awareness.

## 4. Step 2 — Apply `2026122301_core_v1_tables.up.sql`

Apply via Playbooks / controlled migration runner inside a single transaction
as the migration owner role (e.g., `accounts_migration` or DB owner), pinned to
the manifest SHA-256:

```bash
sha256sum sql/migrations/2026122301_core_v1_tables.up.sql
# Must equal 8eedf5fdb3b3bf776588aae7dfb091529af628965672e901cbcc279569686481

psql -X -v ON_ERROR_STOP=1 --single-transaction \
  -f sql/migrations/2026122301_core_v1_tables.up.sql
```

Grant least-privilege table access to whichever runtime role(s) exist in the
target cluster (`operator` and/or `app_rw`) matching `internal/repository/core_v1_postgres.go`:

```sql
-- Execute only for roles present in the target DB (example shown for operator / app_rw).
GRANT SELECT, INSERT, UPDATE ON public.core_v1_entitlements     TO operator;
GRANT SELECT, INSERT         ON public.core_v1_idempotency_keys TO operator;
GRANT SELECT, INSERT         ON public.core_v1_usage_events     TO operator;
GRANT SELECT, INSERT         ON public.core_v1_audit_events     TO operator;

-- Repeat for app_rw if present:
-- GRANT SELECT, INSERT, UPDATE ON public.core_v1_entitlements     TO app_rw;
-- GRANT SELECT, INSERT         ON public.core_v1_idempotency_keys TO app_rw;
-- GRANT SELECT, INSERT         ON public.core_v1_usage_events     TO app_rw;
-- GRANT SELECT, INSERT         ON public.core_v1_audit_events     TO app_rw;
```

## 5. Step 3 — Post-Apply Verification

Re-run the read-only preflight:

```bash
python3 scripts/verify-core-v1-schema.py --dsn "postgresql://<ro_user>@<host>:5432/account?sslmode=require"
```

Required gate before enabling the feature flag:

- Exit code `0`
- `"status": "ready"`
- `"missing_tables": []`
- `"schema_mismatches": []`
- `"runtime_roles_ready"` includes the active runtime role (`operator` or `app_rw`)
- `"ready_to_enable_flag": true`

Confirm row counts start at `0` on all 4 `core_v1_*` tables.

## 6. Step 4 — Enable `CORE_V1_POSTGRES_ENABLED=true` via GitOps Canary

1. Verify the deployed `web-saas-billing-primary` image includes PR `#81`
   (`PostgresCoreV1Store` and `CORE_V1_POSTGRES_ENABLED` wiring).
2. In the GitOps repository, set `CORE_V1_POSTGRES_ENABLED: "true"` for the
   canary target first (keeping non-canary / fallback unchanged until smoke
   verification completes).
3. Roll out via Flagger/Flux canary and monitor error rate, latency, and
   PostgreSQL connection/permission errors.

> Note: `CORE_V1_POSTGRES_ENABLED` does **not** alter legacy billing endpoints
> or `2026100701` (`cloud_vendor_costs`) checkpoint verification.

## 7. Step 5 — Smoke Tests

Use the internal service bearer token (`INTERNAL_SERVICE_TOKEN`) against a
dedicated synthetic smoke tenant (never mutate real customer tenants). All
mutating calls require `Idempotency-Key` (8–128 chars) and `X-Request-Id`.

1. **Grant entitlement** (`POST /v1/internal/entitlements/grants`):
   Verify `200`/`201` with `decision_version: 1`. Replay the exact same request
   with the same `Idempotency-Key` and verify identical response with no version
   bump. Replay with a different body and verify `409` conflict.
2. **Read & check entitlement**:
   - `GET /v1/tenants/{tid}/entitlements?product_id=xworkmate`
   - `POST /v1/tenants/{tid}/entitlements:check`
3. **Revoke entitlement** (`POST /v1/internal/entitlements/revocations`):
   Verify `decision_version` increments to `2` and stale `expected_min_decision_version`
   is rejected.
4. **Usage ingestion** (`POST /v1/internal/usage/events`):
   Verify duplicate `(tenant_id, product_id, event_id)` is deduplicated and
   invalid items return `207` partial failure without dropping valid items.
5. **Audit event write & cursor pagination**:
   - `POST /v1/internal/audit/events`
   - `GET /v1/tenants/{tid}/audit-events?limit=2`
   Verify duplicate `(tenant_id, event_id)` preserves original `recorded_at` and
   cursor pagination returns non-overlapping pages.
6. Confirm rows exist in all 4 `public.core_v1_*` tables and `accounts`'s
   `core_*` tables remain untouched.

## 8. Rollback

Because `2026122301_core_v1_tables.up.sql` is strictly additive and has no
destructive down script:

1. **Immediate application rollback (preferred):** Set
   `CORE_V1_POSTGRES_ENABLED: "false"` in GitOps and roll back / reconcile.
   Core API v1 endpoints immediately return `503 core_v1_store_unconfigured`
   with zero impact to existing billing or `accounts` endpoints.
2. **Preserve table data:** Do **not** run `DROP TABLE public.core_v1_*` in PROD.
   Leave the 4 tables in place so written audit/idempotency/usage records are
   preserved for investigation or forward re-enablement.
3. **Data-bearing rollback:** Any future destructive cleanup or data transfer
   requires a separately reviewed preservation, backup, and catch-up plan.
