package repository

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"billing-service/internal/model"
)

type coreV1StubFixture struct {
	execs        []recordedQuery
	queries      []recordedQuery
	execHandler  func(query string, args []driver.Value) (driver.Result, error)
	queryHandler func(query string, args []driver.Value) ([]string, [][]driver.Value, error)
}

type coreV1StubConnector struct{ f *coreV1StubFixture }

func (c coreV1StubConnector) Connect(context.Context) (driver.Conn, error) {
	return coreV1StubConn{c.f}, nil
}
func (c coreV1StubConnector) Driver() driver.Driver { return coreV1StubDriver{} }

type coreV1StubDriver struct{}

func (coreV1StubDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("use coreV1StubConnector")
}

type coreV1StubConn struct{ f *coreV1StubFixture }

func (coreV1StubConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not implemented") }
func (coreV1StubConn) Close() error                        { return nil }
func (coreV1StubConn) Begin() (driver.Tx, error)           { return nil, errors.New("not implemented") }

func (c coreV1StubConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	vals := make([]driver.Value, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	c.f.execs = append(c.f.execs, recordedQuery{query: query, args: vals})
	if c.f.execHandler != nil {
		return c.f.execHandler(query, vals)
	}
	return driver.RowsAffected(1), nil
}

func (c coreV1StubConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	vals := make([]driver.Value, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	c.f.queries = append(c.f.queries, recordedQuery{query: query, args: vals})
	if c.f.queryHandler == nil {
		return &stubRows{}, nil
	}
	cols, rows, err := c.f.queryHandler(query, vals)
	if err != nil {
		return nil, err
	}
	return &stubRows{columns: cols, rows: rows}, nil
}

func openStubCoreV1Store(t *testing.T, fixture *coreV1StubFixture) *PostgresCoreV1Store {
	t.Helper()
	db := sql.OpenDB(coreV1StubConnector{f: fixture})
	t.Cleanup(func() { _ = db.Close() })
	return NewPostgresCoreV1Store(db)
}

func TestPostgresCoreV1StoreGetEntitlement(t *testing.T) {
	now := time.Date(2026, 12, 25, 3, 0, 0, 0, time.UTC)
	resetAt := now.Add(24 * time.Hour)
	fixture := &coreV1StubFixture{
		queryHandler: func(query string, args []driver.Value) ([]string, [][]driver.Value, error) {
			cols := []string{"tenant_id", "product_id", "status", "allowed_actions", "quotas", "valid_until", "source", "decision_version", "updated_at"}
			switch {
			case strings.Contains(query, "product_id = $2") && args[1] == "missing":
				return cols, nil, nil
			case strings.Contains(query, "product_id = $2"):
				return cols, [][]driver.Value{{
					"tenant_01", "xworkmate", "active",
					[]byte("null"),
					[]byte(`{"requests":{"limit":100,"remaining":60,"unit":"requests","reset_at":"` + resetAt.Format(time.RFC3339) + `"}}`),
					nil, "admin_grant", int64(3), now,
				}}, nil
			case strings.Contains(query, "ORDER BY updated_at DESC, decision_version DESC"):
				return cols, [][]driver.Value{{
					"tenant_01", "xconnect", "trialing",
					[]byte(`["session.open"]`),
					[]byte(`{}`),
					resetAt, "trial", int64(1), now,
				}}, nil
			default:
				return nil, nil, io.EOF
			}
		},
	}
	store := openStubCoreV1Store(t, fixture)
	ctx := context.Background()

	// Exact product lookup normalizes null allowed_actions to []string{} and preserves quotas.
	ent, err := store.GetEntitlement(ctx, "tenant_01", "xworkmate")
	if err != nil {
		t.Fatalf("GetEntitlement exact: %v", err)
	}
	if ent.AllowedActions == nil || len(ent.AllowedActions) != 0 {
		t.Fatalf("expected non-nil empty allowed_actions, got %#v", ent.AllowedActions)
	}
	if ent.DecisionVersion != 3 || ent.ValidUntil != nil || ent.Quotas["requests"].Remaining == nil || *ent.Quotas["requests"].Remaining != 60 {
		t.Fatalf("unexpected entitlement: %+v", ent)
	}

	// Missing row maps to ErrCoreV1NotFound.
	if _, err := store.GetEntitlement(ctx, "tenant_01", "missing"); !errors.Is(err, ErrCoreV1NotFound) {
		t.Fatalf("expected ErrCoreV1NotFound, got %v", err)
	}

	// Empty product_id queries latest by updated_at DESC, decision_version DESC.
	latest, err := store.GetEntitlement(ctx, "tenant_01", "")
	if err != nil {
		t.Fatalf("GetEntitlement latest: %v", err)
	}
	if latest.ProductID != "xconnect" || !slices.Equal(latest.AllowedActions, []string{"session.open"}) || latest.ValidUntil == nil {
		t.Fatalf("unexpected latest entitlement: %+v", latest)
	}
}

func TestPostgresCoreV1StoreGrantAndRevokeMonotonicity(t *testing.T) {
	now := time.Date(2026, 12, 25, 4, 0, 0, 0, time.UTC)
	effective := now.Add(10 * time.Minute)
	currentVersion := int64(0)
	storedQuotas := []byte(`{"requests":{"limit":100,"remaining":80,"unit":"requests"}}`)

	fixture := &coreV1StubFixture{
		queryHandler: func(query string, args []driver.Value) ([]string, [][]driver.Value, error) {
			switch {
			case strings.Contains(query, "INSERT INTO public.core_v1_entitlements") && strings.Contains(query, "RETURNING decision_version, updated_at"):
				minVer := args[11].(int64)
				if currentVersion == 0 {
					currentVersion = 1
					return []string{"decision_version", "updated_at"}, [][]driver.Value{{currentVersion, args[10]}}, nil
				}
				if minVer == 0 || minVer < currentVersion {
					return []string{"decision_version", "updated_at"}, nil, nil
				}
				currentVersion++
				return []string{"decision_version", "updated_at"}, [][]driver.Value{{currentVersion, args[10]}}, nil
			case strings.Contains(query, "INSERT INTO public.core_v1_entitlements") && strings.Contains(query, "RETURNING quotas, decision_version, updated_at"):
				minVer := args[8].(int64)
				if currentVersion == 0 {
					currentVersion = 1
					return []string{"quotas", "decision_version", "updated_at"}, [][]driver.Value{{[]byte(`{}`), currentVersion, args[7]}}, nil
				}
				if minVer == 0 || minVer < currentVersion {
					return []string{"quotas", "decision_version", "updated_at"}, nil, nil
				}
				currentVersion++
				return []string{"quotas", "decision_version", "updated_at"}, [][]driver.Value{{storedQuotas, currentVersion, args[7]}}, nil
			case strings.Contains(query, "SELECT decision_version FROM public.core_v1_entitlements"):
				return []string{"decision_version"}, [][]driver.Value{{currentVersion}}, nil
			default:
				return nil, nil, nil
			}
		},
	}
	store := openStubCoreV1Store(t, fixture)
	ctx := context.Background()

	limit, rem := int64(100), int64(80)
	v1, err := store.GrantEntitlement(ctx, model.CoreV1EntitlementGrantRequest{
		TenantID:       "tenant_01",
		ProductID:      "xworkmate",
		Source:         "admin_grant",
		AllowedActions: []string{"workspace.sync"},
		Quotas:         map[string]model.CoreV1QuotaAllowance{"requests": {Limit: &limit, Remaining: &rem, Unit: "requests"}},
		ActorID:        "svc_provisioner",
		Reason:         "initial",
		RequestID:      "req-1",
	}, now)
	if err != nil {
		t.Fatalf("GrantEntitlement v1: %v", err)
	}
	if v1.DecisionVersion != 1 || v1.Status != "active" {
		t.Fatalf("unexpected v1: %+v", v1)
	}

	// Un-preconditioned overwrite (nil and explicit 0) MUST reject with ErrCoreV1StaleDecision.
	if _, err := store.GrantEntitlement(ctx, model.CoreV1EntitlementGrantRequest{
		TenantID: "tenant_01", ProductID: "xworkmate", Source: "admin_grant", AllowedActions: []string{}, ActorID: "a", Reason: "r", RequestID: "req-nil",
	}, now); !errors.Is(err, ErrCoreV1StaleDecision) || !strings.Contains(err.Error(), "current=1 expected_min=0") {
		t.Fatalf("expected stale error for nil expected_min, got %v", err)
	}
	zero := int64(0)
	if _, err := store.GrantEntitlement(ctx, model.CoreV1EntitlementGrantRequest{
		TenantID: "tenant_01", ProductID: "xworkmate", Source: "admin_grant", AllowedActions: []string{}, ExpectedMinDecisionVersion: &zero, ActorID: "a", Reason: "r", RequestID: "req-zero",
	}, now); !errors.Is(err, ErrCoreV1StaleDecision) || !strings.Contains(err.Error(), "current=1 expected_min=0") {
		t.Fatalf("expected stale error for zero expected_min, got %v", err)
	}

	// Revoke at expected_min=1 bumps to v2, preserves quotas, clears allowed_actions & valid_until.
	min1 := int64(1)
	v2, err := store.RevokeEntitlement(ctx, model.CoreV1EntitlementRevocationRequest{
		TenantID: "tenant_01", ProductID: "xworkmate", Source: "admin_grant",
		ExpectedMinDecisionVersion: &min1, EffectiveAt: &effective,
		ActorID: "svc_risk", Reason: "chargeback", RequestID: "req-2",
	}, now)
	if err != nil {
		t.Fatalf("RevokeEntitlement v2: %v", err)
	}
	if v2.DecisionVersion != 2 || v2.Status != "revoked" || len(v2.AllowedActions) != 0 || v2.ValidUntil != nil || !v2.UpdatedAt.Equal(effective) {
		t.Fatalf("unexpected v2: %+v", v2)
	}
	if v2.Quotas["requests"].Remaining == nil || *v2.Quotas["requests"].Remaining != 80 {
		t.Fatalf("expected revoke to preserve quotas, got %+v", v2.Quotas)
	}

	// Stale revoke with expected_min=1 against current=2 must fail.
	if _, err := store.RevokeEntitlement(ctx, model.CoreV1EntitlementRevocationRequest{
		TenantID: "tenant_01", ProductID: "xworkmate", Source: "admin_grant",
		ExpectedMinDecisionVersion: &min1, ActorID: "svc_risk", Reason: "late", RequestID: "req-stale",
	}, now); !errors.Is(err, ErrCoreV1StaleDecision) || !strings.Contains(err.Error(), "current=2 expected_min=1") {
		t.Fatalf("expected stale error for expected_min=1 on v2, got %v", err)
	}

	// Ensure revoke UPDATE SQL does not overwrite quotas.
	for _, q := range fixture.queries {
		if strings.Contains(q.query, "RETURNING quotas, decision_version, updated_at") {
			updatePart := q.query[strings.Index(q.query, "DO UPDATE SET"):strings.Index(q.query, "WHERE")]
			if strings.Contains(updatePart, "quotas =") {
				t.Fatalf("revoke UPDATE must preserve quotas, got: %s", updatePart)
			}
		}
	}
}

func TestPostgresCoreV1StoreIdempotency(t *testing.T) {
	records := map[string]CoreV1IdempotencyRecord{}
	fixture := &coreV1StubFixture{
		queryHandler: func(query string, args []driver.Value) ([]string, [][]driver.Value, error) {
			key := args[0].(string) + "\x00" + args[1].(string) + "\x00" + args[2].(string)
			switch {
			case strings.Contains(query, "SELECT payload_digest, status_code, response_body"):
				rec, ok := records[key]
				if !ok {
					return []string{"payload_digest", "status_code", "response_body"}, nil, nil
				}
				return []string{"payload_digest", "status_code", "response_body"}, [][]driver.Value{{rec.PayloadDigest, int64(rec.StatusCode), rec.ResponseBody}}, nil
			case strings.Contains(query, "INSERT INTO public.core_v1_idempotency_keys"):
				if _, exists := records[key]; exists {
					return []string{"payload_digest"}, nil, nil
				}
				rec := CoreV1IdempotencyRecord{
					PayloadDigest: args[3].(string),
					StatusCode:    int(args[4].(int64)),
					ResponseBody:  args[5].([]byte),
				}
				records[key] = rec
				return []string{"payload_digest"}, [][]driver.Value{{rec.PayloadDigest}}, nil
			case strings.Contains(query, "SELECT payload_digest FROM public.core_v1_idempotency_keys"):
				rec, ok := records[key]
				if !ok {
					return []string{"payload_digest"}, nil, nil
				}
				return []string{"payload_digest"}, [][]driver.Value{{rec.PayloadDigest}}, nil
			default:
				return nil, nil, nil
			}
		},
	}
	store := openStubCoreV1Store(t, fixture)
	ctx := context.Background()

	// Miss returns (nil, nil).
	got, err := store.GetIdempotency(ctx, "tenant_01", "entitlement_grant", "idem-0001")
	if err != nil || got != nil {
		t.Fatalf("expected nil,nil on miss, got %+v, %v", got, err)
	}

	orig := CoreV1IdempotencyRecord{
		PayloadDigest: "digest-aaa",
		StatusCode:    200,
		ResponseBody:  []byte(`{"decision_version":1}`),
	}
	if err := store.PutIdempotency(ctx, "tenant_01", "entitlement_grant", "idem-0001", orig); err != nil {
		t.Fatalf("PutIdempotency insert: %v", err)
	}

	// Same digest replay succeeds with no conflict.
	if err := store.PutIdempotency(ctx, "tenant_01", "entitlement_grant", "idem-0001", orig); err != nil {
		t.Fatalf("PutIdempotency identical replay: %v", err)
	}

	// Different digest returns ErrCoreV1IdempotencyConflict.
	conflict := orig
	conflict.PayloadDigest = "digest-bbb"
	if err := store.PutIdempotency(ctx, "tenant_01", "entitlement_grant", "idem-0001", conflict); !errors.Is(err, ErrCoreV1IdempotencyConflict) {
		t.Fatalf("expected ErrCoreV1IdempotencyConflict, got %v", err)
	}

	loaded, err := store.GetIdempotency(ctx, "tenant_01", "entitlement_grant", "idem-0001")
	if err != nil || loaded == nil || loaded.StatusCode != 200 || string(loaded.ResponseBody) != `{"decision_version":1}` {
		t.Fatalf("unexpected GetIdempotency result: %+v, %v", loaded, err)
	}
}

func TestPostgresCoreV1StoreUsageAndAuditEvents(t *testing.T) {
	t0 := time.Date(2026, 12, 25, 5, 0, 0, 0, time.UTC)
	t1 := t0.Add(1 * time.Minute)
	seenUsage := map[string]bool{}
	seenAudit := map[string]time.Time{}
	dbErr := errors.New("simulated constraint failure")

	fixture := &coreV1StubFixture{
		execHandler: func(query string, args []driver.Value) (driver.Result, error) {
			if strings.Contains(query, "INSERT INTO public.core_v1_usage_events") {
				if args[2].(string) == "evt-fail" {
					return nil, dbErr
				}
				k := args[0].(string) + "\x00" + args[1].(string) + "\x00" + args[2].(string)
				if seenUsage[k] {
					return driver.RowsAffected(0), nil
				}
				seenUsage[k] = true
				return driver.RowsAffected(1), nil
			}
			return driver.RowsAffected(1), nil
		},
		queryHandler: func(query string, args []driver.Value) ([]string, [][]driver.Value, error) {
			switch {
			case strings.Contains(query, "INSERT INTO public.core_v1_audit_events"):
				k := args[0].(string) + "\x00" + args[1].(string)
				if _, exists := seenAudit[k]; exists {
					return []string{"recorded_at"}, nil, nil
				}
				ts := args[9].(time.Time)
				seenAudit[k] = ts
				return []string{"recorded_at"}, [][]driver.Value{{ts}}, nil
			case strings.Contains(query, "SELECT recorded_at FROM public.core_v1_audit_events"):
				k := args[0].(string) + "\x00" + args[1].(string)
				return []string{"recorded_at"}, [][]driver.Value{{seenAudit[k]}}, nil
			default:
				return nil, nil, nil
			}
		},
	}
	store := openStubCoreV1Store(t, fixture)
	ctx := context.Background()

	ev := model.CoreV1UsageEvent{
		EventID: "evt-1", TenantID: "tenant_01", ProductID: "xconnect",
		ActorID: "acct_01", Source: "billing-service", Unit: "bytes",
		Quantity: 1024, OccurredAt: t0, RequestID: "req-1",
	}
	dup, err := store.RecordUsageEvent(ctx, ev, t0)
	if err != nil || dup {
		t.Fatalf("expected accepted usage event (false, nil), got (%v, %v)", dup, err)
	}
	if gotDims := string(fixture.execs[0].args[9].([]byte)); gotDims != "{}" {
		t.Fatalf("expected nil dimensions to serialize as {}, got %q", gotDims)
	}
	dup, err = store.RecordUsageEvent(ctx, ev, t1)
	if err != nil || !dup {
		t.Fatalf("expected duplicate usage event (true, nil), got (%v, %v)", dup, err)
	}
	// Failure on one event propagates so handler can emit 207 partial failure.
	badEv := ev
	badEv.EventID = "evt-fail"
	if _, err := store.RecordUsageEvent(ctx, badEv, t1); !errors.Is(err, dbErr) {
		t.Fatalf("expected dbErr, got %v", err)
	}

	// Audit event returns original recorded_at on duplicate.
	auditReq := model.CoreV1AuditEventCreateRequest{
		EventID: "aud-1", TenantID: "tenant_01", ProductID: "xconnect",
		ActorID: "billing-service", Source: "billing-service", Action: "usage_debit",
		OccurredAt: t0, RequestID: "req-a1",
	}
	dup, recAt, err := store.RecordAuditEvent(ctx, auditReq, t0)
	if err != nil || dup || !recAt.Equal(t0) {
		t.Fatalf("expected (false, %v, nil), got (%v, %v, %v)", t0, dup, recAt, err)
	}
	if fixture.queries[0].args[11] != nil || fixture.queries[0].args[12] != nil || string(fixture.queries[0].args[13].([]byte)) != "{}" {
		t.Fatalf("expected nullable before/after and {} metadata, got %#v", fixture.queries[0].args[11:14])
	}
	dup, recAt, err = store.RecordAuditEvent(ctx, auditReq, t1)
	if err != nil || !dup || !recAt.Equal(t0) {
		t.Fatalf("expected original recorded_at %v on duplicate, got (%v, %v, %v)", t0, dup, recAt, err)
	}
}

func TestPostgresCoreV1StoreListAuditEventsCursorAndFilters(t *testing.T) {
	t0 := time.Date(2026, 12, 25, 6, 0, 0, 0, time.UTC)
	from := t0.Add(-10 * time.Minute)
	to := t0.Add(10 * time.Minute)
	cursor := &CoreV1AuditCursor{OccurredAt: t0.Add(-time.Minute), EventID: "aud_2"}

	query, args, limit := buildListAuditEventsQuery(CoreV1AuditQuery{
		TenantID:  "tenant_01",
		ProductID: "xconnect",
		ActorID:   "billing-service",
		Action:    `usage_%_\`,
		From:      &from,
		To:        &to,
		Cursor:    cursor,
		Limit:     2,
	})
	if limit != 2 {
		t.Fatalf("expected limit 2, got %d", limit)
	}
	for _, want := range []string{
		"tenant_id = $1",
		"product_id = $2",
		"actor_id = $3",
		`action LIKE $4 ESCAPE '\'`,
		"occurred_at >= $5",
		"occurred_at < $6",
		"(occurred_at, event_id) < ($7, $8)",
		"ORDER BY occurred_at DESC, event_id DESC LIMIT $9",
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("expected query to contain %q, got:\n%s", want, query)
		}
	}
	if args[3] != `usage\_\%\_\\`+"%" {
		t.Fatalf("expected escaped LIKE prefix, got %q", args[3])
	}
	if args[8] != 3 {
		t.Fatalf("expected LIMIT arg limit+1 = 3, got %v", args[8])
	}

	// Verify pagination result slicing and nextCursor derivation.
	beforeRaw, _ := json.Marshal(map[string]any{"status": "active"})
	cols := []string{"event_id", "tenant_id", "product_id", "actor_id", "source", "action", "target_id", "reason", "occurred_at", "recorded_at", "request_id", "before_state", "after_state", "metadata"}
	fixture := &coreV1StubFixture{
		queryHandler: func(_ string, _ []driver.Value) ([]string, [][]driver.Value, error) {
			return cols, [][]driver.Value{
				{"aud_3", "tenant_01", "xconnect", "billing-service", "billing-service", "usage_debit", "", "", t0.Add(2 * time.Minute), t0, "req_3", beforeRaw, nil, []byte(`{}`)},
				{"aud_2", "tenant_01", "xconnect", "billing-service", "billing-service", "usage_debit", "", "", t0.Add(1 * time.Minute), t0, "req_2", nil, nil, []byte(`{}`)},
				{"aud_1", "tenant_01", "xconnect", "billing-service", "billing-service", "usage_debit", "", "", t0, t0, "req_1", nil, nil, []byte(`{}`)},
			}, nil
		},
	}
	store := openStubCoreV1Store(t, fixture)
	items, next, hasMore, err := store.ListAuditEvents(context.Background(), CoreV1AuditQuery{TenantID: "tenant_01", Limit: 2})
	if err != nil {
		t.Fatalf("ListAuditEvents: %v", err)
	}
	if !hasMore || len(items) != 2 || next == nil || next.EventID != "aud_2" || !next.OccurredAt.Equal(t0.Add(time.Minute)) {
		t.Fatalf("unexpected page: items=%d hasMore=%v next=%+v", len(items), hasMore, next)
	}
	if items[0].Before["status"] != "active" || items[0].After != nil {
		t.Fatalf("unexpected before/after JSON decoding: %+v", items[0])
	}
}

func TestPostgresCoreV1StoreListAuditEventsEmptyReturnsNonNilSlice(t *testing.T) {
	cols := []string{"event_id", "tenant_id", "product_id", "actor_id", "source", "action", "target_id", "reason", "occurred_at", "recorded_at", "request_id", "before_state", "after_state", "metadata"}
	fixture := &coreV1StubFixture{
		queryHandler: func(_ string, _ []driver.Value) ([]string, [][]driver.Value, error) {
			return cols, nil, nil
		},
	}
	store := openStubCoreV1Store(t, fixture)
	items, next, hasMore, err := store.ListAuditEvents(context.Background(), CoreV1AuditQuery{TenantID: "tenant_empty"})
	if err != nil {
		t.Fatalf("ListAuditEvents empty: %v", err)
	}
	if items == nil || len(items) != 0 || hasMore || next != nil {
		t.Fatalf("expected empty non-nil slice and no cursor, got items=%#v hasMore=%v next=%+v", items, hasMore, next)
	}
}
