package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"billing-service/internal/model"
)

type Postgres struct {
	dualBucket bool
	db         interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}
}

func NewPostgres(db *sql.DB, dualBucket bool) *Postgres {
	return &Postgres{db: db, dualBucket: dualBucket}
}

func (p *Postgres) GetCheckpoint(ctx context.Context, nodeID, accountUUID string) (*model.Checkpoint, error) {
	const query = `
		SELECT node_id, account_uuid, last_uplink_total, last_downlink_total, last_seen_at, xray_revision, reset_epoch
		FROM traffic_stat_checkpoints
		WHERE node_id = $1 AND account_uuid = $2`
	var checkpoint model.Checkpoint
	err := p.db.QueryRowContext(ctx, query, nodeID, accountUUID).Scan(
		&checkpoint.NodeID,
		&checkpoint.AccountUUID,
		&checkpoint.LastUplinkTotal,
		&checkpoint.LastDownlinkTotal,
		&checkpoint.LastSeenAt,
		&checkpoint.XrayRevision,
		&checkpoint.ResetEpoch,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &checkpoint, nil
}

func (p *Postgres) UpsertCheckpoint(ctx context.Context, checkpoint model.Checkpoint) error {
	const query = `
		INSERT INTO traffic_stat_checkpoints (
			node_id, account_uuid, last_uplink_total, last_downlink_total, last_seen_at, xray_revision, reset_epoch
		) VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (node_id, account_uuid) DO UPDATE SET
			last_uplink_total = EXCLUDED.last_uplink_total,
			last_downlink_total = EXCLUDED.last_downlink_total,
			last_seen_at = EXCLUDED.last_seen_at,
			xray_revision = EXCLUDED.xray_revision,
			reset_epoch = EXCLUDED.reset_epoch,
			updated_at = now()`
	_, err := p.db.ExecContext(ctx, query,
		checkpoint.NodeID,
		checkpoint.AccountUUID,
		checkpoint.LastUplinkTotal,
		checkpoint.LastDownlinkTotal,
		checkpoint.LastSeenAt.UTC(),
		checkpoint.XrayRevision,
		checkpoint.ResetEpoch,
	)
	return err
}

func (p *Postgres) UpsertMinuteBucket(ctx context.Context, bucket model.MinuteBucket) (bool, error) {
	const query = `
		INSERT INTO traffic_minute_buckets (
			bucket_start, node_id, account_uuid, region, line_code, routing_pool, uplink_bytes, downlink_bytes, total_bytes, multiplier, rating_status, source_revision
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		ON CONFLICT (bucket_start, node_id, account_uuid, region, line_code) DO UPDATE SET
			routing_pool = EXCLUDED.routing_pool,
			uplink_bytes = EXCLUDED.uplink_bytes,
			downlink_bytes = EXCLUDED.downlink_bytes,
			total_bytes = EXCLUDED.total_bytes,
			multiplier = EXCLUDED.multiplier,
			rating_status = EXCLUDED.rating_status,
			source_revision = EXCLUDED.source_revision,
			updated_at = now()
		RETURNING (xmax = 0)`
	var inserted bool
	err := p.db.QueryRowContext(ctx, query,
		bucket.BucketStart.UTC(),
		bucket.NodeID,
		bucket.AccountUUID,
		bucket.Region,
		bucket.LineCode,
		bucket.RoutingPool,
		bucket.UplinkBytes,
		bucket.DownlinkBytes,
		bucket.TotalBytes,
		bucket.Multiplier,
		bucket.RatingStatus,
		bucket.SourceRevision,
	).Scan(&inserted)
	if err != nil {
		return false, err
	}
	return !inserted, nil
}

func (p *Postgres) UpsertLedger(ctx context.Context, entry model.LedgerEntry) (bool, error) {
	const query = `
		INSERT INTO billing_ledger (
			id, account_uuid, bucket_start, bucket_end, entry_type, rated_bytes, amount_delta, balance_after, pricing_rule_version
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (id) DO UPDATE SET
			rated_bytes = EXCLUDED.rated_bytes,
			amount_delta = EXCLUDED.amount_delta,
			balance_after = EXCLUDED.balance_after,
			pricing_rule_version = EXCLUDED.pricing_rule_version
		RETURNING (xmax = 0)`
	var inserted bool
	err := p.db.QueryRowContext(ctx, query,
		entry.ID,
		entry.AccountUUID,
		entry.BucketStart.UTC(),
		entry.BucketEnd.UTC(),
		entry.EntryType,
		entry.RatedBytes,
		entry.AmountDelta,
		entry.BalanceAfter,
		entry.PricingRuleVersion,
	).Scan(&inserted)
	if err != nil {
		return false, err
	}
	return !inserted, nil
}

func (p *Postgres) GetQuotaState(ctx context.Context, accountUUID string) (*model.QuotaState, error) {
	if _, err := p.db.ExecContext(ctx, "SELECT public.expire_account_monthly_usage_reset($1, $2)", accountUUID, p.dualBucket); err != nil {
		return nil, err
	}

	const query = `
		SELECT account_uuid, remaining_included_quota, remaining_high_speed_quota, current_balance, arrears, arrears_since, throttle_state, suspend_state, COALESCE(NULLIF(trim(proxy_access_state), ''), 'active'), last_rated_bucket_at, effective_at, period_start, period_end, quota_exhausted_pause, operator_paused
		FROM account_quota_states
		WHERE account_uuid = $1`
	var state model.QuotaState
	var lastRated, periodStart, periodEnd sql.NullTime
	var arrearsSince sql.NullTime
	err := p.db.QueryRowContext(ctx, query, accountUUID).Scan(
		&state.AccountUUID,
		&state.RemainingIncludedQuota,
		&state.RemainingHighSpeedQuota,
		&state.CurrentBalance,
		&state.Arrears,
		&arrearsSince,
		&state.ThrottleState,
		&state.SuspendState,
		&state.ProxyAccessState,
		&lastRated,
		&state.EffectiveAt, &periodStart, &periodEnd, &state.QuotaExhaustedPause, &state.OperatorPaused,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	if periodStart.Valid {
		state.PeriodStart = &periodStart.Time
	}
	if periodEnd.Valid {
		state.PeriodEnd = &periodEnd.Time
	}
	if lastRated.Valid {
		value := lastRated.Time
		state.LastRatedBucketAt = &value
	}
	if arrearsSince.Valid {
		value := arrearsSince.Time
		state.ArrearsSince = &value
	}
	return &state, nil
}

func (p *Postgres) UpsertQuotaState(ctx context.Context, state model.QuotaState) error {
	proxyAccessState := strings.TrimSpace(state.ProxyAccessState)
	if proxyAccessState == "" {
		proxyAccessState = "active"
	}
	const query = `
		INSERT INTO account_quota_states (
			account_uuid, remaining_included_quota, remaining_high_speed_quota, current_balance, arrears, arrears_since, throttle_state, suspend_state, proxy_access_state, last_rated_bucket_at, effective_at, quota_exhausted_pause
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		ON CONFLICT (account_uuid) DO UPDATE SET
			remaining_included_quota = EXCLUDED.remaining_included_quota,
			remaining_high_speed_quota = EXCLUDED.remaining_high_speed_quota,
			current_balance = EXCLUDED.current_balance,
			arrears = EXCLUDED.arrears,
			arrears_since = EXCLUDED.arrears_since,
			throttle_state = EXCLUDED.throttle_state,
			suspend_state = EXCLUDED.suspend_state,
			proxy_access_state = EXCLUDED.proxy_access_state,
 quota_exhausted_pause = EXCLUDED.quota_exhausted_pause,
			last_rated_bucket_at = EXCLUDED.last_rated_bucket_at,
			effective_at = EXCLUDED.effective_at,
			updated_at = now()`

	var lastRated interface{}
	if state.LastRatedBucketAt != nil {
		lastRated = state.LastRatedBucketAt.UTC()
	}
	var arrearsSince interface{}
	if state.ArrearsSince != nil {
		arrearsSince = state.ArrearsSince.UTC()
	}
	_, err := p.db.ExecContext(ctx, query,
		state.AccountUUID,
		state.RemainingIncludedQuota,
		state.RemainingHighSpeedQuota,
		state.CurrentBalance,
		state.Arrears,
		arrearsSince,
		state.ThrottleState,
		state.SuspendState,
		proxyAccessState,
		lastRated,
		state.EffectiveAt.UTC(),
		state.QuotaExhaustedPause,
	)
	return err
}

// ListArrearsAccounts returns every account currently flagged in arrears
// that has not yet been suspended, for the dunning sweep (SuspendSyncer) to
// evaluate against the configured grace threshold.
// SuspendForArrears updates only the dunning gate and rechecks the selected episode.
func (p *Postgres) SuspendForArrears(ctx context.Context, accountUUID string, arrearsSince time.Time) error {
	_, err := p.db.ExecContext(ctx, `UPDATE account_quota_states SET suspend_state='suspended', updated_at=now()
		WHERE account_uuid=$1 AND arrears AND arrears_since=$2 AND suspend_state<>'suspended'`, accountUUID, arrearsSince)
	return err
}

// ConsumeSandboxTrialQuota atomically records traffic delta against the
// account-level sandbox_trials record and transitions status to 'expired' as
// soon as either the 7-day window or 5,000,000,000 byte cap is reached.
func (p *Postgres) ConsumeSandboxTrialQuota(ctx context.Context, accountUUID string, deltaBytes int64, now time.Time) (*model.SandboxTrialUsageResult, error) {
	if deltaBytes < 0 {
		deltaBytes = 0
	}
	nowUTC := now.UTC()
	const query = `
		UPDATE public.sandbox_trials
		SET
			used_bytes = CASE
				WHEN status <> 'active' THEN used_bytes
				WHEN $3 >= expires_at OR $3 >= (started_at + interval '7 days') THEN used_bytes
				ELSE LEAST(quota_bytes, used_bytes + $2)
			END,
			status = CASE
				WHEN status <> 'active' THEN status
				WHEN $3 >= expires_at OR $3 >= (started_at + interval '7 days') THEN 'expired'
				WHEN used_bytes + $2 >= quota_bytes THEN 'expired'
				ELSE status
			END,
			end_reason = CASE
				WHEN status <> 'active' THEN end_reason
				WHEN $3 >= expires_at OR $3 >= (started_at + interval '7 days') THEN 'time_limit'
				WHEN used_bytes + $2 >= quota_bytes THEN 'quota_exceeded'
				ELSE end_reason
			END,
			ended_at = CASE
				WHEN status <> 'active' THEN ended_at
				WHEN $3 >= expires_at OR $3 >= (started_at + interval '7 days') OR used_bytes + $2 >= quota_bytes THEN COALESCE(ended_at, $3)
				ELSE ended_at
			END,
			updated_at = $3
		WHERE user_id = $1
		RETURNING user_id, status, end_reason, quota_bytes, used_bytes, expires_at`

	var res model.SandboxTrialUsageResult
	err := p.db.QueryRowContext(ctx, query, accountUUID, deltaBytes, nowUTC).Scan(
		&res.UserID,
		&res.Status,
		&res.EndReason,
		&res.QuotaBytes,
		&res.UsedBytes,
		&res.ExpiresAt,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	res.ExpiresAt = res.ExpiresAt.UTC()
	res.Expired = res.Status != "active"
	return &res, nil
}

func (p *Postgres) ListArrearsAccounts(ctx context.Context) ([]model.QuotaState, error) {
	const query = `
		SELECT account_uuid, remaining_included_quota, remaining_high_speed_quota, current_balance, arrears, arrears_since, throttle_state, suspend_state, COALESCE(NULLIF(trim(proxy_access_state), ''), 'active'), last_rated_bucket_at, effective_at
		FROM account_quota_states
		WHERE arrears = true AND suspend_state <> 'suspended'`
	rows, err := p.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var states []model.QuotaState
	for rows.Next() {
		var state model.QuotaState
		var lastRated sql.NullTime
		var arrearsSince sql.NullTime
		if err := rows.Scan(
			&state.AccountUUID,
			&state.RemainingIncludedQuota,
			&state.RemainingHighSpeedQuota,
			&state.CurrentBalance,
			&state.Arrears,
			&arrearsSince,
			&state.ThrottleState,
			&state.SuspendState,
			&state.ProxyAccessState,
			&lastRated,
			&state.EffectiveAt,
		); err != nil {
			return nil, err
		}
		if lastRated.Valid {
			value := lastRated.Time
			state.LastRatedBucketAt = &value
		}
		if arrearsSince.Valid {
			value := arrearsSince.Time
			state.ArrearsSince = &value
		}
		states = append(states, state)
	}
	return states, rows.Err()
}

func (p *Postgres) GetBillingProfile(ctx context.Context, accountUUID string) (*model.BillingProfile, error) {
	const query = `
		SELECT account_uuid, package_name, included_quota_bytes, high_speed_quota_bytes, base_price_per_byte, region_multiplier, line_multiplier, peak_multiplier, offpeak_multiplier, pricing_rule_version
		FROM account_billing_profiles
		WHERE account_uuid = $1`
	var profile model.BillingProfile
	err := p.db.QueryRowContext(ctx, query, accountUUID).Scan(
		&profile.AccountUUID,
		&profile.PackageName,
		&profile.IncludedQuotaBytes,
		&profile.HighSpeedQuotaBytes,
		&profile.BasePricePerByte,
		&profile.RegionMultiplier,
		&profile.LineMultiplier,
		&profile.PeakMultiplier,
		&profile.OffPeakMultiplier,
		&profile.PricingRuleVersion,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &profile, nil
}

func (p *Postgres) GetNodePoolMetadata(ctx context.Context, nodeID string) (*model.NodePoolMetadata, error) {
	const query = `
		SELECT
			(a.id IS NOT NULL OR n.node_id IS NOT NULL) AS found,
			COALESCE(a.groups, '[]'::jsonb),
			COALESCE(n.pricing_group, '')
		FROM (SELECT $1::text AS id) req
		LEFT JOIN public.agents a ON a.id = req.id
		LEFT JOIN public.node_health_snapshots n ON n.node_id = req.id`
	var found bool
	var groupsJSON []byte
	var pricingGroup string
	if err := p.db.QueryRowContext(ctx, query, nodeID).Scan(&found, &groupsJSON, &pricingGroup); err != nil {
		return nil, err
	}
	if !found {
		return nil, nil
	}
	var groups []string
	if len(groupsJSON) > 0 {
		if err := json.Unmarshal(groupsJSON, &groups); err != nil {
			return nil, fmt.Errorf("unmarshal agent groups for %s: %w", nodeID, err)
		}
	}
	return &model.NodePoolMetadata{
		NodeID:       nodeID,
		Groups:       groups,
		PricingGroup: pricingGroup,
	}, nil
}

func (p *Postgres) GetSourceSyncState(ctx context.Context, sourceID string) (*model.SourceSyncState, error) {
	const query = `
		SELECT source_id, last_completed_until, last_attempted_at, last_succeeded_at, last_error
		FROM billing_source_sync_state
		WHERE source_id = $1`

	var state model.SourceSyncState
	var lastCompleted sql.NullTime
	var lastAttempted sql.NullTime
	var lastSucceeded sql.NullTime

	err := p.db.QueryRowContext(ctx, query, sourceID).Scan(
		&state.SourceID,
		&lastCompleted,
		&lastAttempted,
		&lastSucceeded,
		&state.LastError,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	if lastCompleted.Valid {
		value := lastCompleted.Time
		state.LastCompletedUntil = &value
	}
	if lastAttempted.Valid {
		value := lastAttempted.Time
		state.LastAttemptedAt = &value
	}
	if lastSucceeded.Valid {
		value := lastSucceeded.Time
		state.LastSucceededAt = &value
	}
	return &state, nil
}

func (p *Postgres) UpsertSourceSyncState(ctx context.Context, state model.SourceSyncState) error {
	const query = `
		INSERT INTO billing_source_sync_state (
			source_id, last_completed_until, last_attempted_at, last_succeeded_at, last_error
		) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (source_id) DO UPDATE SET
			last_completed_until = EXCLUDED.last_completed_until,
			last_attempted_at = EXCLUDED.last_attempted_at,
			last_succeeded_at = EXCLUDED.last_succeeded_at,
			last_error = EXCLUDED.last_error,
			updated_at = now()
	`

	var lastCompleted any
	if state.LastCompletedUntil != nil {
		lastCompleted = state.LastCompletedUntil.UTC()
	}
	var lastAttempted any
	if state.LastAttemptedAt != nil {
		lastAttempted = state.LastAttemptedAt.UTC()
	}
	var lastSucceeded any
	if state.LastSucceededAt != nil {
		lastSucceeded = state.LastSucceededAt.UTC()
	}

	_, err := p.db.ExecContext(ctx, query,
		state.SourceID,
		lastCompleted,
		lastAttempted,
		lastSucceeded,
		state.LastError,
	)
	return err
}

func (p *Postgres) UpsertCloudVendorCost(ctx context.Context, cost model.CloudVendorCost) error {
	const query = `
		INSERT INTO cloud_vendor_costs (
			id, provider, account_id, service_name, region, usage_start_time, usage_end_time, cost_amount, currency, usage_quantity, usage_unit, created_at
		) VALUES (COALESCE($1, gen_random_uuid()), $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, now())
		ON CONFLICT (provider, account_id, service_name, region, usage_start_time) DO UPDATE SET
			usage_end_time = EXCLUDED.usage_end_time,
			cost_amount = EXCLUDED.cost_amount,
			currency = EXCLUDED.currency,
			usage_quantity = EXCLUDED.usage_quantity,
			usage_unit = EXCLUDED.usage_unit
	`

	// Handle nil pointer for UUID
	var id interface{}
	if cost.ID.String() != "00000000-0000-0000-0000-000000000000" {
		id = cost.ID
	}

	_, err := p.db.ExecContext(ctx, query,
		id,
		cost.Provider,
		cost.AccountID,
		cost.ServiceName,
		cost.Region,
		cost.UsageStartTime.UTC(),
		cost.UsageEndTime.UTC(),
		cost.CostAmount,
		cost.Currency,
		cost.UsageQuantity,
		cost.UsageUnit,
	)
	return err
}

var (
	_ Repository             = (*Postgres)(nil)
	_ NodePoolMetadataReader = (*Postgres)(nil)
)

// WithAccountTransaction serializes reset and rating for the same account.
func (p *Postgres) WithAccountTransaction(ctx context.Context, id string, fn func(Repository) error) error {
	db, ok := p.db.(*sql.DB)
	if !ok {
		return fn(p)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", id); err != nil {
		return err
	}
	if err = fn(&Postgres{db: tx, dualBucket: p.dualBucket}); err != nil {
		return err
	}
	return tx.Commit()
}
