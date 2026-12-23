package httpapi

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"billing-service/internal/model"
)

// Core API v1 P1 Contract Compatibility & decision_version Shadow Verification
// for `shipyard-kit/billing-service` (target single-writer after reconciliation).
//
// Strictly test-only: does NOT modify production handlers, rating logic, or DB
// schema. Mirrors the exact golden scenario executed in
// `shipyard-kit/accounts/api/core_v1_p1_contract_test.go`.

type coreV1QuotaAllowance struct {
	Limit     *int64     `json:"limit"`
	Remaining *int64     `json:"remaining,omitempty"`
	Unit      string     `json:"unit"`
	ResetAt   *time.Time `json:"reset_at,omitempty"`
}

type coreV1EntitlementDecision struct {
	TenantID        string                          `json:"tenant_id"`
	ProductID       string                          `json:"product_id"`
	Status          string                          `json:"status"`
	AllowedActions  []string                        `json:"allowed_actions"`
	Quotas          map[string]coreV1QuotaAllowance `json:"quotas"`
	ValidUntil      *time.Time                      `json:"valid_until"`
	Source          string                          `json:"source"`
	DecisionVersion int64                           `json:"decision_version"`
	UpdatedAt       time.Time                       `json:"updated_at"`
}

type coreV1UsageEvent struct {
	EventID    string            `json:"event_id"`
	TenantID   string            `json:"tenant_id"`
	ProductID  string            `json:"product_id"`
	ActorID    string            `json:"actor_id"`
	Source     string            `json:"source"`
	Unit       string            `json:"unit"`
	Quantity   float64           `json:"quantity"`
	OccurredAt time.Time         `json:"occurred_at"`
	RequestID  string            `json:"request_id"`
	Dimensions map[string]string `json:"dimensions,omitempty"`
}

type coreV1AuditEvent struct {
	EventID    string         `json:"event_id"`
	TenantID   string         `json:"tenant_id"`
	ProductID  string         `json:"product_id"`
	ActorID    string         `json:"actor_id"`
	Source     string         `json:"source"`
	Action     string         `json:"action,omitempty"`
	TargetID   string         `json:"target_id,omitempty"`
	Reason     string         `json:"reason,omitempty"`
	OccurredAt time.Time      `json:"occurred_at"`
	RequestID  string         `json:"request_id"`
	Before     map[string]any `json:"before,omitempty"`
	After      map[string]any `json:"after,omitempty"`
}

type billingShadowState struct {
	versions map[string]coreV1EntitlementDecision
	idem     map[string]struct {
		payload  string
		response coreV1EntitlementDecision
	}
}

var (
	errBillingStaleDecision = errors.New("stale_decision_version")
	errBillingIdemConflict  = errors.New("idempotency_payload_mismatch")
)

func projectQuotaStateToCoreV1(q model.QuotaState, productID string, decisionVersion int64) coreV1EntitlementDecision {
	status := "active"
	actions := []string{"connect", "download"}
	switch {
	case q.OperatorPaused || q.QuotaExhaustedPause:
		status = "paused"
		actions = []string{}
	case q.SuspendState != "" && q.SuspendState != "active" && q.SuspendState != "none":
		status = "suspended"
		actions = []string{}
	case q.Arrears:
		status = "grace"
	}

	remaining := q.RemainingIncludedQuota
	if remaining < 0 {
		remaining = 0
	}
	return coreV1EntitlementDecision{
		TenantID:       q.AccountUUID,
		ProductID:      productID,
		Status:         status,
		AllowedActions: actions,
		Quotas: map[string]coreV1QuotaAllowance{
			"traffic": {
				Remaining: &remaining,
				Unit:      "bytes",
				ResetAt:   q.PeriodEnd,
			},
		},
		ValidUntil:      q.PeriodEnd,
		Source:          "subscription",
		DecisionVersion: decisionVersion,
		UpdatedAt:       q.EffectiveAt.UTC(),
	}
}

func TestCoreV1P1BillingEntitlementProjectionMatchesCoreV1(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	periodEnd := t0.Add(30 * 24 * time.Hour)

	active := model.QuotaState{
		AccountUUID:            "tenant_01",
		RemainingIncludedQuota: 5 * 1024 * 1024 * 1024,
		PeriodEnd:              &periodEnd,
		EffectiveAt:            t0,
	}
	proj := projectQuotaStateToCoreV1(active, "xconnect", 1)

	raw, err := json.Marshal(proj)
	if err != nil {
		t.Fatalf("marshal projection: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("unmarshal projection: %v", err)
	}
	for _, field := range []string{"tenant_id", "product_id", "status", "allowed_actions", "quotas", "valid_until", "source", "decision_version", "updated_at"} {
		if _, ok := obj[field]; !ok {
			t.Errorf("missing Core API v1 required field %q in billing projection: %s", field, string(raw))
		}
	}
	// Ensure zero channel/protocol leakage into Core API v1 payload.
	for _, forbidden := range []string{"stripe_price_id", "apple_product_id", "wireguard", "wg_key", "llm_model", "model_name"} {
		if _, ok := obj[forbidden]; ok {
			t.Errorf("forbidden field %q leaked into Core API v1 projection", forbidden)
		}
	}

	paused := active
	paused.QuotaExhaustedPause = true
	pausedProj := projectQuotaStateToCoreV1(paused, "xconnect", 2)
	if pausedProj.Status != "paused" || len(pausedProj.AllowedActions) != 0 || pausedProj.DecisionVersion <= proj.DecisionVersion {
		t.Fatalf("paused projection invalid: %+v", pausedProj)
	}
}

func TestCoreV1P1BillingDecisionVersionShadowMonotonicity(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	st := &billingShadowState{
		versions: make(map[string]coreV1EntitlementDecision),
		idem: make(map[string]struct {
			payload  string
			response coreV1EntitlementDecision
		}),
	}

	apply := func(tenantID, productID, op, idemKey, status string, minVer int64, ts time.Time) (coreV1EntitlementDecision, bool, error) {
		payloadBytes, _ := json.Marshal(struct {
			TenantID, ProductID, Op, Status string
			MinVer                          int64
		}{tenantID, productID, op, status, minVer})
		payload := string(payloadBytes)
		k := tenantID + "|" + op + "|" + idemKey
		if prev, ok := st.idem[k]; ok {
			if prev.payload != payload {
				return coreV1EntitlementDecision{}, false, errBillingIdemConflict
			}
			return prev.response, true, nil
		}
		ek := tenantID + "|" + productID
		cur := st.versions[ek]
		if minVer > 0 && cur.DecisionVersion > 0 && minVer < cur.DecisionVersion {
			return coreV1EntitlementDecision{}, false, errBillingStaleDecision
		}
		next := coreV1EntitlementDecision{
			TenantID:        tenantID,
			ProductID:       productID,
			Status:          status,
			AllowedActions:  []string{},
			Quotas:          map[string]coreV1QuotaAllowance{},
			Source:          "subscription",
			DecisionVersion: cur.DecisionVersion + 1,
			UpdatedAt:       ts.UTC(),
		}
		st.versions[ek] = next
		st.idem[k] = struct {
			payload  string
			response coreV1EntitlementDecision
		}{payload: payload, response: next}
		return next, false, nil
	}

	v1, replayed, err := apply("tenant_01", "xconnect", "grant", "idem-1", "active", 0, t0)
	if err != nil || replayed || v1.DecisionVersion != 1 {
		t.Fatalf("v1 unexpected: %+v replayed=%v err=%v", v1, replayed, err)
	}
	v1Dup, replayed, err := apply("tenant_01", "xconnect", "grant", "idem-1", "active", 0, t0.Add(time.Second))
	if err != nil || !replayed || !reflect.DeepEqual(v1, v1Dup) {
		t.Fatalf("v1 replay mismatch: %+v replayed=%v err=%v", v1Dup, replayed, err)
	}
	if _, _, err := apply("tenant_01", "xconnect", "grant", "idem-1", "trialing", 0, t0.Add(2*time.Second)); !errors.Is(err, errBillingIdemConflict) {
		t.Fatalf("expected idempotency conflict, got %v", err)
	}
	v2, _, err := apply("tenant_01", "xconnect", "revoke", "idem-2", "revoked", 1, t0.Add(time.Minute))
	if err != nil || v2.DecisionVersion != 2 {
		t.Fatalf("v2 unexpected: %+v err=%v", v2, err)
	}
	if _, _, err := apply("tenant_01", "xconnect", "grant", "idem-late", "active", 1, t0.Add(2*time.Minute)); !errors.Is(err, errBillingStaleDecision) {
		t.Fatalf("expected stale version rejection, got %v", err)
	}
}

func TestCoreV1P1BillingLedgerAndMinuteBucketToUsageAuditEvents(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 9, 10, 0, 0, time.UTC)
	entry := model.LedgerEntry{
		ID:          "ldg_01",
		AccountUUID: "acct_01",
		BucketStart: t0,
		BucketEnd:   t0.Add(time.Minute),
		EntryType:   "usage_debit",
		RatedBytes:  1048576,
	}

	usage := coreV1UsageEvent{
		EventID:    entry.ID,
		TenantID:   "tenant_01",
		ProductID:  "xconnect",
		ActorID:    entry.AccountUUID,
		Source:     "billing-service",
		Unit:       "bytes",
		Quantity:   float64(entry.RatedBytes),
		OccurredAt: entry.BucketStart,
		RequestID:  "req_" + entry.ID,
	}
	audit := coreV1AuditEvent{
		EventID:    "aud_" + entry.ID,
		TenantID:   "tenant_01",
		ProductID:  "xconnect",
		ActorID:    "billing-service",
		Source:     "billing-service",
		Action:     entry.EntryType,
		OccurredAt: entry.BucketStart,
		RequestID:  "req_" + entry.ID,
	}

	checkRequired := func(label string, v any, required []string) {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal %s: %v", label, err)
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("unmarshal %s: %v", label, err)
		}
		for _, r := range required {
			if _, ok := obj[r]; !ok {
				t.Errorf("%s missing required Core API v1 field %q (json=%s)", label, r, string(raw))
			}
		}
	}

	checkRequired("UsageEvent", usage, []string{"event_id", "tenant_id", "product_id", "actor_id", "source", "unit", "quantity", "occurred_at", "request_id"})
	checkRequired("AuditEvent", audit, []string{"event_id", "tenant_id", "product_id", "actor_id", "source", "occurred_at", "request_id"})
}
