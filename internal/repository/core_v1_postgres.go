package repository

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"billing-service/internal/model"
)

type coreV1SQLDB interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// PostgresCoreV1Store persists Core API v1 state in the single-writer
// public.core_v1_* tables defined by sql/migrations/2026122301_core_v1_tables.up.sql.
type PostgresCoreV1Store struct {
	db coreV1SQLDB
}

// NewPostgresCoreV1Store returns a PostgreSQL-backed CoreV1Store.
func NewPostgresCoreV1Store(db *sql.DB) *PostgresCoreV1Store {
	return &PostgresCoreV1Store{db: db}
}

var _ CoreV1Store = (*PostgresCoreV1Store)(nil)

func (s *PostgresCoreV1Store) GetEntitlement(ctx context.Context, tenantID, productID string) (*model.CoreV1EntitlementMutationResponse, error) {
	var (
		query string
		args  []any
	)
	if productID != "" {
		query = `
			SELECT tenant_id, product_id, status, allowed_actions, quotas, valid_until, source, decision_version, updated_at
			FROM public.core_v1_entitlements
			WHERE tenant_id = $1 AND product_id = $2`
		args = []any{tenantID, productID}
	} else {
		query = `
			SELECT tenant_id, product_id, status, allowed_actions, quotas, valid_until, source, decision_version, updated_at
			FROM public.core_v1_entitlements
			WHERE tenant_id = $1
			ORDER BY updated_at DESC, decision_version DESC
			LIMIT 1`
		args = []any{tenantID}
	}

	var (
		ent        model.CoreV1EntitlementMutationResponse
		actionsRaw []byte
		quotasRaw  []byte
		validUntil sql.NullTime
	)
	err := s.db.QueryRowContext(ctx, query, args...).Scan(
		&ent.TenantID,
		&ent.ProductID,
		&ent.Status,
		&actionsRaw,
		&quotasRaw,
		&validUntil,
		&ent.Source,
		&ent.DecisionVersion,
		&ent.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrCoreV1NotFound
		}
		return nil, err
	}

	actions, err := unmarshalActionsJSON(actionsRaw)
	if err != nil {
		return nil, fmt.Errorf("unmarshal allowed_actions for %s/%s: %w", ent.TenantID, ent.ProductID, err)
	}
	quotas, err := unmarshalQuotasJSON(quotasRaw)
	if err != nil {
		return nil, fmt.Errorf("unmarshal quotas for %s/%s: %w", ent.TenantID, ent.ProductID, err)
	}
	ent.AllowedActions = actions
	ent.Quotas = quotas
	if validUntil.Valid {
		t := validUntil.Time.UTC()
		ent.ValidUntil = &t
	}
	ent.UpdatedAt = ent.UpdatedAt.UTC()
	return &ent, nil
}

func (s *PostgresCoreV1Store) GrantEntitlement(ctx context.Context, req model.CoreV1EntitlementGrantRequest, now time.Time) (model.CoreV1EntitlementMutationResponse, error) {
	minVer := int64(0)
	if req.ExpectedMinDecisionVersion != nil {
		if *req.ExpectedMinDecisionVersion < 0 {
			return model.CoreV1EntitlementMutationResponse{}, errors.New("expected_min_decision_version must be >= 0")
		}
		minVer = *req.ExpectedMinDecisionVersion
	}

	status := req.Status
	if status == "" {
		status = "active"
	}
	actions := slices.Clone(req.AllowedActions)
	if actions == nil {
		actions = []string{}
	}
	actionsRaw, err := json.Marshal(actions)
	if err != nil {
		return model.CoreV1EntitlementMutationResponse{}, fmt.Errorf("marshal allowed_actions: %w", err)
	}
	quotas := normalizeQuotas(req.Quotas)
	quotasRaw, err := json.Marshal(quotas)
	if err != nil {
		return model.CoreV1EntitlementMutationResponse{}, fmt.Errorf("marshal quotas: %w", err)
	}

	var validUntilArg any
	var validUntilCopy *time.Time
	if req.ValidUntil != nil {
		t := req.ValidUntil.UTC()
		validUntilArg = t
		validUntilCopy = &t
	}
	nowUTC := now.UTC()

	const query = `
		INSERT INTO public.core_v1_entitlements (
			tenant_id, product_id, status, allowed_actions, quotas, valid_until,
			source, decision_version, actor_id, reason, request_id, created_at, updated_at
		) VALUES ($1, $2, $3, $4::jsonb, $5::jsonb, $6, $7, 1, $8, $9, $10, $11, $11)
		ON CONFLICT (tenant_id, product_id) DO UPDATE SET
			status = EXCLUDED.status,
			allowed_actions = EXCLUDED.allowed_actions,
			quotas = EXCLUDED.quotas,
			valid_until = EXCLUDED.valid_until,
			source = EXCLUDED.source,
			decision_version = public.core_v1_entitlements.decision_version + 1,
			actor_id = EXCLUDED.actor_id,
			reason = EXCLUDED.reason,
			request_id = EXCLUDED.request_id,
			updated_at = EXCLUDED.updated_at
		WHERE $12::bigint > 0 AND $12::bigint >= public.core_v1_entitlements.decision_version
		RETURNING decision_version, updated_at`

	var (
		version   int64
		updatedAt time.Time
	)
	err = s.db.QueryRowContext(ctx, query,
		req.TenantID,
		req.ProductID,
		status,
		actionsRaw,
		quotasRaw,
		validUntilArg,
		req.Source,
		req.ActorID,
		req.Reason,
		req.RequestID,
		nowUTC,
		minVer,
	).Scan(&version, &updatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.CoreV1EntitlementMutationResponse{}, s.staleDecisionError(ctx, req.TenantID, req.ProductID, minVer)
		}
		return model.CoreV1EntitlementMutationResponse{}, err
	}

	return model.CoreV1EntitlementMutationResponse{
		TenantID:        req.TenantID,
		ProductID:       req.ProductID,
		Status:          status,
		AllowedActions:  actions,
		Quotas:          quotas,
		ValidUntil:      validUntilCopy,
		Source:          req.Source,
		DecisionVersion: version,
		UpdatedAt:       updatedAt.UTC(),
	}, nil
}

func (s *PostgresCoreV1Store) RevokeEntitlement(ctx context.Context, req model.CoreV1EntitlementRevocationRequest, now time.Time) (model.CoreV1EntitlementMutationResponse, error) {
	minVer := int64(0)
	if req.ExpectedMinDecisionVersion != nil {
		if *req.ExpectedMinDecisionVersion < 0 {
			return model.CoreV1EntitlementMutationResponse{}, errors.New("expected_min_decision_version must be >= 0")
		}
		minVer = *req.ExpectedMinDecisionVersion
	}

	targetStatus := req.TargetStatus
	if targetStatus == "" {
		targetStatus = "revoked"
	}
	updatedAtArg := now.UTC()
	if req.EffectiveAt != nil {
		updatedAtArg = req.EffectiveAt.UTC()
	}

	// Preserve existing quotas on conflict update to match MemoryCoreV1Store semantics.
	const query = `
		INSERT INTO public.core_v1_entitlements (
			tenant_id, product_id, status, allowed_actions, quotas, valid_until,
			source, decision_version, actor_id, reason, request_id, created_at, updated_at
		) VALUES ($1, $2, $3, '[]'::jsonb, '{}'::jsonb, NULL, $4, 1, $5, $6, $7, $8, $8)
		ON CONFLICT (tenant_id, product_id) DO UPDATE SET
			status = EXCLUDED.status,
			allowed_actions = '[]'::jsonb,
			valid_until = NULL,
			source = EXCLUDED.source,
			decision_version = public.core_v1_entitlements.decision_version + 1,
			actor_id = EXCLUDED.actor_id,
			reason = EXCLUDED.reason,
			request_id = EXCLUDED.request_id,
			updated_at = EXCLUDED.updated_at
		WHERE $9::bigint > 0 AND $9::bigint >= public.core_v1_entitlements.decision_version
		RETURNING quotas, decision_version, updated_at`

	var (
		quotasRaw []byte
		version   int64
		updatedAt time.Time
	)
	err := s.db.QueryRowContext(ctx, query,
		req.TenantID,
		req.ProductID,
		targetStatus,
		req.Source,
		req.ActorID,
		req.Reason,
		req.RequestID,
		updatedAtArg,
		minVer,
	).Scan(&quotasRaw, &version, &updatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.CoreV1EntitlementMutationResponse{}, s.staleDecisionError(ctx, req.TenantID, req.ProductID, minVer)
		}
		return model.CoreV1EntitlementMutationResponse{}, err
	}

	quotas, err := unmarshalQuotasJSON(quotasRaw)
	if err != nil {
		return model.CoreV1EntitlementMutationResponse{}, fmt.Errorf("unmarshal quotas for %s/%s: %w", req.TenantID, req.ProductID, err)
	}
	return model.CoreV1EntitlementMutationResponse{
		TenantID:        req.TenantID,
		ProductID:       req.ProductID,
		Status:          targetStatus,
		AllowedActions:  []string{},
		Quotas:          quotas,
		ValidUntil:      nil,
		Source:          req.Source,
		DecisionVersion: version,
		UpdatedAt:       updatedAt.UTC(),
	}, nil
}

func (s *PostgresCoreV1Store) staleDecisionError(ctx context.Context, tenantID, productID string, minVer int64) error {
	var current int64
	if err := s.db.QueryRowContext(
		ctx,
		`SELECT decision_version FROM public.core_v1_entitlements WHERE tenant_id = $1 AND product_id = $2`,
		tenantID,
		productID,
	).Scan(&current); err != nil {
		return fmt.Errorf("%w: expected_min=%d", ErrCoreV1StaleDecision, minVer)
	}
	return fmt.Errorf("%w: current=%d expected_min=%d", ErrCoreV1StaleDecision, current, minVer)
}

func (s *PostgresCoreV1Store) RecordUsageEvent(ctx context.Context, ev model.CoreV1UsageEvent, now time.Time) (bool, error) {
	dimsRaw := []byte("{}")
	if ev.Dimensions != nil {
		var err error
		dimsRaw, err = json.Marshal(ev.Dimensions)
		if err != nil {
			return false, fmt.Errorf("marshal usage dimensions: %w", err)
		}
	}

	const query = `
		INSERT INTO public.core_v1_usage_events (
			tenant_id, product_id, event_id, actor_id, source, unit,
			quantity, occurred_at, request_id, dimensions, recorded_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::jsonb, $11)
		ON CONFLICT (tenant_id, product_id, event_id) DO NOTHING`

	res, err := s.db.ExecContext(ctx, query,
		ev.TenantID,
		ev.ProductID,
		ev.EventID,
		ev.ActorID,
		ev.Source,
		ev.Unit,
		ev.Quantity,
		ev.OccurredAt.UTC(),
		ev.RequestID,
		dimsRaw,
		now.UTC(),
	)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected == 0, nil
}

func (s *PostgresCoreV1Store) RecordAuditEvent(ctx context.Context, req model.CoreV1AuditEventCreateRequest, now time.Time) (bool, time.Time, error) {
	beforeArg, err := marshalNullableJSON(req.Before)
	if err != nil {
		return false, time.Time{}, fmt.Errorf("marshal audit before_state: %w", err)
	}
	afterArg, err := marshalNullableJSON(req.After)
	if err != nil {
		return false, time.Time{}, fmt.Errorf("marshal audit after_state: %w", err)
	}
	metadataRaw := []byte("{}")
	if req.Metadata != nil {
		metadataRaw, err = json.Marshal(req.Metadata)
		if err != nil {
			return false, time.Time{}, fmt.Errorf("marshal audit metadata: %w", err)
		}
	}

	const query = `
		INSERT INTO public.core_v1_audit_events (
			tenant_id, event_id, product_id, actor_id, source, action, target_id,
			reason, occurred_at, recorded_at, request_id, before_state, after_state, metadata
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12::jsonb, $13::jsonb, $14::jsonb)
		ON CONFLICT (tenant_id, event_id) DO NOTHING
		RETURNING recorded_at`

	var recordedAt time.Time
	err = s.db.QueryRowContext(ctx, query,
		req.TenantID,
		req.EventID,
		req.ProductID,
		req.ActorID,
		req.Source,
		req.Action,
		req.TargetID,
		req.Reason,
		req.OccurredAt.UTC(),
		now.UTC(),
		req.RequestID,
		beforeArg,
		afterArg,
		metadataRaw,
	).Scan(&recordedAt)
	if err == nil {
		return false, recordedAt.UTC(), nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, time.Time{}, err
	}

	err = s.db.QueryRowContext(
		ctx,
		`SELECT recorded_at FROM public.core_v1_audit_events WHERE tenant_id = $1 AND event_id = $2`,
		req.TenantID,
		req.EventID,
	).Scan(&recordedAt)
	if err != nil {
		return true, time.Time{}, err
	}
	return true, recordedAt.UTC(), nil
}

func (s *PostgresCoreV1Store) ListAuditEvents(ctx context.Context, q CoreV1AuditQuery) ([]model.CoreV1AuditEvent, *CoreV1AuditCursor, bool, error) {
	query, args, limit := buildListAuditEventsQuery(q)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, false, err
	}
	defer rows.Close()

	items := make([]model.CoreV1AuditEvent, 0, min(limit+1, DefaultCoreV1AuditLimit))
	for rows.Next() {
		ev, err := scanCoreV1AuditEvent(rows)
		if err != nil {
			return nil, nil, false, err
		}
		items = append(items, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, false, err
	}

	hasMore := len(items) > limit
	if hasMore {
		items = items[:limit]
	}
	var next *CoreV1AuditCursor
	if hasMore && len(items) > 0 {
		last := items[len(items)-1]
		next = &CoreV1AuditCursor{
			OccurredAt: last.OccurredAt.UTC(),
			EventID:    last.EventID,
		}
	}
	return items, next, hasMore, nil
}

func buildListAuditEventsQuery(q CoreV1AuditQuery) (string, []any, int) {
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultCoreV1AuditLimit
	}

	var b strings.Builder
	b.WriteString(`
		SELECT event_id, tenant_id, product_id, actor_id, source, action, target_id,
			reason, occurred_at, recorded_at, request_id, before_state, after_state, metadata
		FROM public.core_v1_audit_events
		WHERE tenant_id = $1`)
	args := []any{q.TenantID}
	nextParam := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}

	if q.ProductID != "" {
		b.WriteString(" AND product_id = ")
		b.WriteString(nextParam(q.ProductID))
	}
	if q.ActorID != "" {
		b.WriteString(" AND actor_id = ")
		b.WriteString(nextParam(q.ActorID))
	}
	if q.Action != "" {
		b.WriteString(" AND action LIKE ")
		b.WriteString(nextParam(escapeLikePrefix(q.Action)))
		b.WriteString(` ESCAPE '\'`)
	}
	if q.From != nil {
		b.WriteString(" AND occurred_at >= ")
		b.WriteString(nextParam(q.From.UTC()))
	}
	if q.To != nil {
		b.WriteString(" AND occurred_at < ")
		b.WriteString(nextParam(q.To.UTC()))
	}
	if q.Cursor != nil {
		tsParam := nextParam(q.Cursor.OccurredAt.UTC())
		idParam := nextParam(q.Cursor.EventID)
		b.WriteString(" AND (occurred_at, event_id) < (")
		b.WriteString(tsParam)
		b.WriteString(", ")
		b.WriteString(idParam)
		b.WriteString(")")
	}
	b.WriteString(" ORDER BY occurred_at DESC, event_id DESC LIMIT ")
	b.WriteString(nextParam(limit + 1))

	return b.String(), args, limit
}

func escapeLikePrefix(prefix string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return replacer.Replace(prefix) + "%"
}

func scanCoreV1AuditEvent(rows *sql.Rows) (model.CoreV1AuditEvent, error) {
	var (
		ev          model.CoreV1AuditEvent
		recordedAt  sql.NullTime
		beforeRaw   []byte
		afterRaw    []byte
		metadataRaw []byte
	)
	if err := rows.Scan(
		&ev.EventID,
		&ev.TenantID,
		&ev.ProductID,
		&ev.ActorID,
		&ev.Source,
		&ev.Action,
		&ev.TargetID,
		&ev.Reason,
		&ev.OccurredAt,
		&recordedAt,
		&ev.RequestID,
		&beforeRaw,
		&afterRaw,
		&metadataRaw,
	); err != nil {
		return model.CoreV1AuditEvent{}, err
	}
	ev.OccurredAt = ev.OccurredAt.UTC()
	if recordedAt.Valid {
		t := recordedAt.Time.UTC()
		ev.RecordedAt = &t
	}
	var err error
	if ev.Before, err = unmarshalMapJSON(beforeRaw); err != nil {
		return model.CoreV1AuditEvent{}, fmt.Errorf("unmarshal audit before_state for %s: %w", ev.EventID, err)
	}
	if ev.After, err = unmarshalMapJSON(afterRaw); err != nil {
		return model.CoreV1AuditEvent{}, fmt.Errorf("unmarshal audit after_state for %s: %w", ev.EventID, err)
	}
	if ev.Metadata, err = unmarshalMapJSON(metadataRaw); err != nil {
		return model.CoreV1AuditEvent{}, fmt.Errorf("unmarshal audit metadata for %s: %w", ev.EventID, err)
	}
	return ev, nil
}

func (s *PostgresCoreV1Store) GetIdempotency(ctx context.Context, tenantID, operation, key string) (*CoreV1IdempotencyRecord, error) {
	const query = `
		SELECT payload_digest, status_code, response_body
		FROM public.core_v1_idempotency_keys
		WHERE tenant_id = $1 AND operation = $2 AND idempotency_key = $3`

	var rec CoreV1IdempotencyRecord
	err := s.db.QueryRowContext(ctx, query, tenantID, operation, key).Scan(
		&rec.PayloadDigest,
		&rec.StatusCode,
		&rec.ResponseBody,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	rec.ResponseBody = slices.Clone(rec.ResponseBody)
	return &rec, nil
}

func (s *PostgresCoreV1Store) PutIdempotency(ctx context.Context, tenantID, operation, key string, rec CoreV1IdempotencyRecord) error {
	const query = `
		INSERT INTO public.core_v1_idempotency_keys (
			tenant_id, operation, idempotency_key, payload_digest, status_code, response_body
		) VALUES ($1, $2, $3, $4, $5, $6::jsonb)
		ON CONFLICT (tenant_id, operation, idempotency_key) DO NOTHING
		RETURNING payload_digest`

	var digest string
	err := s.db.QueryRowContext(ctx, query,
		tenantID,
		operation,
		key,
		rec.PayloadDigest,
		rec.StatusCode,
		rec.ResponseBody,
	).Scan(&digest)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	var existingDigest string
	if err := s.db.QueryRowContext(
		ctx,
		`SELECT payload_digest FROM public.core_v1_idempotency_keys WHERE tenant_id = $1 AND operation = $2 AND idempotency_key = $3`,
		tenantID,
		operation,
		key,
	).Scan(&existingDigest); err != nil {
		return err
	}
	if existingDigest != rec.PayloadDigest {
		return ErrCoreV1IdempotencyConflict
	}
	return nil
}

func normalizeQuotas(src map[string]model.CoreV1QuotaAllowance) map[string]model.CoreV1QuotaAllowance {
	out := make(map[string]model.CoreV1QuotaAllowance, len(src))
	for k, v := range src {
		q := model.CoreV1QuotaAllowance{Unit: v.Unit}
		if v.Limit != nil {
			l := *v.Limit
			q.Limit = &l
		}
		if v.Remaining != nil {
			r := *v.Remaining
			q.Remaining = &r
		}
		if v.ResetAt != nil {
			t := v.ResetAt.UTC()
			q.ResetAt = &t
		}
		out[k] = q
	}
	return out
}

func unmarshalActionsJSON(raw []byte) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return []string{}, nil
	}
	var actions []string
	if err := json.Unmarshal(trimmed, &actions); err != nil {
		return nil, err
	}
	if actions == nil {
		return []string{}, nil
	}
	return actions, nil
}

func unmarshalQuotasJSON(raw []byte) (map[string]model.CoreV1QuotaAllowance, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return map[string]model.CoreV1QuotaAllowance{}, nil
	}
	var quotas map[string]model.CoreV1QuotaAllowance
	if err := json.Unmarshal(trimmed, &quotas); err != nil {
		return nil, err
	}
	return normalizeQuotas(quotas), nil
}

func marshalNullableJSON(m map[string]any) (any, error) {
	if m == nil {
		return nil, nil
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

func unmarshalMapJSON(raw []byte) (map[string]any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var out map[string]any
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return nil, err
	}
	return out, nil
}
