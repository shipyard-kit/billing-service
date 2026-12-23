package httpapi

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"billing-service/internal/model"

	"gopkg.in/yaml.v3"
)

//go:embed testdata/core-v1.yaml
var embeddedCoreV1YAML []byte

const testCoreV1Token = "test-core-v1-service-token"

type coreV1Spec struct {
	Components struct {
		Schemas map[string]map[string]any `yaml:"schemas"`
	} `yaml:"components"`
}

func loadCoreV1Spec(t *testing.T) coreV1Spec {
	t.Helper()
	var spec coreV1Spec
	if err := yaml.Unmarshal(embeddedCoreV1YAML, &spec); err != nil {
		t.Fatalf("parse embedded core-v1.yaml: %v", err)
	}
	if len(spec.Components.Schemas) == 0 {
		t.Fatal("embedded core-v1.yaml contains no component schemas")
	}
	return spec
}

func assertValidSchema(t *testing.T, spec coreV1Spec, schemaName string, raw []byte) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		t.Fatalf("decode JSON for schema %s: %v (raw=%s)", schemaName, err, string(raw))
	}
	schema, ok := spec.Components.Schemas[schemaName]
	if !ok {
		t.Fatalf("schema %q not found in embedded core-v1.yaml", schemaName)
	}
	if err := validateValue(spec, schema, value, schemaName); err != nil {
		t.Fatalf("schema %s validation failed: %v\nraw=%s", schemaName, err, string(raw))
	}
}

func resolveSchemaRef(spec coreV1Spec, schema map[string]any) (map[string]any, error) {
	ref, ok := schema["$ref"].(string)
	if !ok {
		return schema, nil
	}
	const prefix = "#/components/schemas/"
	if !strings.HasPrefix(ref, prefix) {
		return nil, fmt.Errorf("unsupported $ref %q", ref)
	}
	name := strings.TrimPrefix(ref, prefix)
	target, ok := spec.Components.Schemas[name]
	if !ok {
		return nil, fmt.Errorf("unknown schema $ref %q", ref)
	}
	return target, nil
}

func allowedTypes(raw any) []string {
	switch v := raw.(type) {
	case string:
		return []string{v}
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func matchesJSONType(val any, t string) bool {
	switch t {
	case "null":
		return val == nil
	case "boolean":
		_, ok := val.(bool)
		return ok
	case "string":
		_, ok := val.(string)
		return ok
	case "array":
		_, ok := val.([]any)
		return ok
	case "object":
		_, ok := val.(map[string]any)
		return ok
	case "integer":
		num, ok := val.(json.Number)
		if !ok {
			return false
		}
		_, err := num.Int64()
		return err == nil
	case "number":
		num, ok := val.(json.Number)
		if !ok {
			return false
		}
		f, err := num.Float64()
		return err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	default:
		return false
	}
}

func toFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint64:
		return float64(n), true
	case float64:
		return n, true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func validateValue(spec coreV1Spec, schema map[string]any, val any, path string) error {
	schema, err := resolveSchemaRef(spec, schema)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if oneOf, ok := schema["oneOf"].([]any); ok {
		for _, candidate := range oneOf {
			cs, ok := candidate.(map[string]any)
			if !ok {
				continue
			}
			if validateValue(spec, cs, val, path) == nil {
				return nil
			}
		}
		return fmt.Errorf("%s: value %v did not match any oneOf branch", path, val)
	}
	if ts := allowedTypes(schema["type"]); len(ts) > 0 {
		matched := false
		for _, t := range ts {
			if matchesJSONType(val, t) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("%s: expected type %v, got %T (%v)", path, ts, val, val)
		}
	}
	if val == nil {
		return nil
	}
	if enumVals, ok := schema["enum"].([]any); ok {
		found := false
		for _, ev := range enumVals {
			if reflect.DeepEqual(fmt.Sprint(ev), fmt.Sprint(val)) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%s: value %v not in enum %v", path, val, enumVals)
		}
	}
	if constVal, hasConst := schema["const"]; hasConst {
		if fmt.Sprint(constVal) != fmt.Sprint(val) {
			return fmt.Errorf("%s: expected const %v, got %v", path, constVal, val)
		}
	}
	switch typed := val.(type) {
	case string:
		return validateString(schema, typed, path)
	case json.Number:
		return validateNumber(schema, typed, path)
	case []any:
		return validateArray(spec, schema, typed, path)
	case map[string]any:
		return validateObject(spec, schema, typed, path)
	default:
		return nil
	}
}

func validateString(schema map[string]any, s, path string) error {
	if pat, ok := schema["pattern"].(string); ok {
		re, err := regexp.Compile(pat)
		if err != nil {
			return fmt.Errorf("%s: invalid pattern %q: %w", path, pat, err)
		}
		if !re.MatchString(s) {
			return fmt.Errorf("%s: %q does not match pattern %q", path, s, pat)
		}
	}
	if minLen, ok := toFloat64(schema["minLength"]); ok && float64(len(s)) < minLen {
		return fmt.Errorf("%s: len(%q)=%d < minLength %v", path, s, len(s), minLen)
	}
	if maxLen, ok := toFloat64(schema["maxLength"]); ok && float64(len(s)) > maxLen {
		return fmt.Errorf("%s: len(%q)=%d > maxLength %v", path, s, len(s), maxLen)
	}
	if format, ok := schema["format"].(string); ok && format == "date-time" {
		if _, err := time.Parse(time.RFC3339Nano, s); err != nil {
			return fmt.Errorf("%s: invalid RFC3339 date-time %q", path, s)
		}
	}
	return nil
}

func validateNumber(schema map[string]any, n json.Number, path string) error {
	f, err := n.Float64()
	if err != nil {
		return fmt.Errorf("%s: invalid number %q", path, n.String())
	}
	if minVal, ok := toFloat64(schema["minimum"]); ok && f < minVal {
		return fmt.Errorf("%s: %v < minimum %v", path, f, minVal)
	}
	if maxVal, ok := toFloat64(schema["maximum"]); ok && f > maxVal {
		return fmt.Errorf("%s: %v > maximum %v", path, f, maxVal)
	}
	return nil
}

func validateArray(spec coreV1Spec, schema map[string]any, arr []any, path string) error {
	if minItems, ok := toFloat64(schema["minItems"]); ok && float64(len(arr)) < minItems {
		return fmt.Errorf("%s: array len %d < minItems %v", path, len(arr), minItems)
	}
	if maxItems, ok := toFloat64(schema["maxItems"]); ok && float64(len(arr)) > maxItems {
		return fmt.Errorf("%s: array len %d > maxItems %v", path, len(arr), maxItems)
	}
	if itemSchema, ok := schema["items"].(map[string]any); ok {
		for i, elem := range arr {
			if err := validateValue(spec, itemSchema, elem, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateObject(spec coreV1Spec, schema map[string]any, obj map[string]any, path string) error {
	if reqRaw, ok := schema["required"].([]any); ok {
		for _, r := range reqRaw {
			key, _ := r.(string)
			if _, exists := obj[key]; !exists {
				return fmt.Errorf("%s: missing required property %q", path, key)
			}
		}
	}
	props, _ := schema["properties"].(map[string]any)
	for key, propVal := range obj {
		if propSchemaRaw, ok := props[key]; ok {
			propSchema, _ := propSchemaRaw.(map[string]any)
			if err := validateValue(spec, propSchema, propVal, path+"."+key); err != nil {
				return err
			}
			continue
		}
		switch addl := schema["additionalProperties"].(type) {
		case bool:
			if !addl {
				return fmt.Errorf("%s: unexpected additional property %q", path, key)
			}
		case map[string]any:
			if err := validateValue(spec, addl, propVal, path+"."+key); err != nil {
				return err
			}
		}
	}
	return nil
}

func newTestCoreV1Handler(t *testing.T, now time.Time) http.Handler {
	t.Helper()
	h := New(nil, testCoreV1Token).WithCoreV1Store(NewMemoryCoreV1Store())
	h.now = func() time.Time { return now }
	return h.Routes()
}

func doCoreV1Request(h http.Handler, method, target string, body any, headers map[string]string) *httptest.ResponseRecorder {
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			panic(err)
		}
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, target, reader)
	req.Header.Set("Authorization", "Bearer "+testCoreV1Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func assertErrorEnvelope(t *testing.T, spec coreV1Spec, rec *httptest.ResponseRecorder, wantStatus int, wantRetryable bool) model.CoreV1ErrorEnvelope {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("expected status %d, got %d body=%s", wantStatus, rec.Code, rec.Body.String())
	}
	reqID := rec.Header().Get(headerRequestID)
	if reqID == "" {
		t.Fatal("missing X-Request-Id header on error response")
	}
	assertValidSchema(t, spec, "ErrorEnvelope", rec.Body.Bytes())
	var env model.CoreV1ErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal ErrorEnvelope: %v", err)
	}
	if env.Error.RequestID != reqID {
		t.Fatalf("error.request_id=%q != X-Request-Id=%q", env.Error.RequestID, reqID)
	}
	if env.Error.Retryable != wantRetryable {
		t.Fatalf("expected retryable=%v, got %v (code=%s)", wantRetryable, env.Error.Retryable, env.Error.Code)
	}
	return env
}

func TestCoreV1P1BillingEntitlementProjectionMatchesCoreV1(t *testing.T) {
	spec := loadCoreV1Spec(t)
	t0 := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	periodEnd := t0.Add(30 * 24 * time.Hour)

	active := model.QuotaState{
		AccountUUID:            "acct_01",
		TenantID:               "tenant_01",
		ProductID:              "xconnect",
		Source:                 "subscription",
		AllowedActions:         []string{"session.open", "relay.use"},
		DecisionVersion:        1,
		RemainingIncludedQuota: 5 * 1024 * 1024 * 1024,
		PeriodEnd:              &periodEnd,
		EffectiveAt:            t0,
	}
	proj, err := model.ProjectQuotaStateToCoreV1(active)
	if err != nil {
		t.Fatalf("project active: %v", err)
	}
	raw, err := json.Marshal(proj)
	if err != nil {
		t.Fatalf("marshal projection: %v", err)
	}
	assertValidSchema(t, spec, "EntitlementMutationResponse", raw)
	if slices.Contains(proj.AllowedActions, "connect") || slices.Contains(proj.AllowedActions, "download") {
		t.Fatalf("unexpected hardcoded actions in projection: %v", proj.AllowedActions)
	}

	paused := active
	paused.QuotaExhaustedPause = true
	paused.DecisionVersion = 2
	pausedProj, err := model.ProjectQuotaStateToCoreV1(paused)
	if err != nil {
		t.Fatalf("project paused: %v", err)
	}
	if pausedProj.Status != "paused" || len(pausedProj.AllowedActions) != 0 || pausedProj.DecisionVersion <= proj.DecisionVersion {
		t.Fatalf("paused projection invalid: %+v", pausedProj)
	}

	// Missing explicit source/product_id/decision_version must refuse instead of inventing defaults.
	missing := model.QuotaState{AccountUUID: "acct_01", EffectiveAt: t0}
	if _, err := model.ProjectQuotaStateToCoreV1(missing); err == nil {
		t.Fatal("expected incomplete QuotaState projection to fail without fabricating source/product/version")
	}
}

func TestCoreV1P2EntitlementLifecycleIdempotencyAndMonotonicity(t *testing.T) {
	spec := loadCoreV1Spec(t)
	t0 := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	validUntil := t0.Add(24 * time.Hour)
	h := newTestCoreV1Handler(t, t0)

	limit := int64(100)
	remaining := int64(60)
	grantReq := model.CoreV1EntitlementGrantRequest{
		TenantID:       "tenant_01",
		ProductID:      "xworkmate",
		Source:         "admin_grant",
		Status:         "active",
		AllowedActions: []string{"workspace.sync"},
		Quotas: map[string]model.CoreV1QuotaAllowance{
			"requests": {Limit: &limit, Remaining: &remaining, Unit: "requests", ResetAt: &validUntil},
		},
		ValidUntil: &validUntil,
		ActorID:    "svc_provisioner",
		Reason:     "initial entitlement",
		RequestID:  "req-grant-1",
	}
	grantRaw, _ := json.Marshal(grantReq)
	assertValidSchema(t, spec, "EntitlementGrantRequest", grantRaw)

	// 1. Grant v1
	rec := doCoreV1Request(h, http.MethodPost, "/v1/internal/entitlements/grants", grantReq, map[string]string{
		headerIdempotencyKey: "idem-grant-0001",
		headerRequestID:      "trace-grant-1",
	})
	if rec.Code != http.StatusOK || rec.Header().Get(headerRequestID) != "trace-grant-1" {
		t.Fatalf("grant v1 failed: code=%d hdr=%q body=%s", rec.Code, rec.Header().Get(headerRequestID), rec.Body.String())
	}
	assertValidSchema(t, spec, "EntitlementMutationResponse", rec.Body.Bytes())
	var v1 model.CoreV1EntitlementMutationResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &v1)
	if v1.DecisionVersion != 1 || v1.Source != "admin_grant" || !slices.Equal(v1.AllowedActions, []string{"workspace.sync"}) {
		t.Fatalf("unexpected v1: %+v", v1)
	}

	// 2. Exact replay emits Idempotency-Replayed: true
	replay := doCoreV1Request(h, http.MethodPost, "/v1/internal/entitlements/grants", grantReq, map[string]string{
		headerIdempotencyKey: "idem-grant-0001",
	})
	if replay.Code != http.StatusOK || replay.Header().Get(headerIdempotencyReplay) != "true" {
		t.Fatalf("expected idempotency replay, got code=%d replay=%q body=%s", replay.Code, replay.Header().Get(headerIdempotencyReplay), replay.Body.String())
	}
	assertValidSchema(t, spec, "EntitlementMutationResponse", replay.Body.Bytes())

	// 3. Reusing key with mutated payload returns 409 retryable:false
	conflictReq := grantReq
	conflictReq.Status = "trialing"
	conflict := doCoreV1Request(h, http.MethodPost, "/v1/internal/entitlements/grants", conflictReq, map[string]string{
		headerIdempotencyKey: "idem-grant-0001",
	})
	assertErrorEnvelope(t, spec, conflict, http.StatusConflict, false)

	// 4. GET /v1/tenants/{tid}/entitlements
	getRec := doCoreV1Request(h, http.MethodGet, "/v1/tenants/tenant_01/entitlements?product_id=xworkmate", nil, nil)
	if getRec.Code != http.StatusOK || getRec.Header().Get(headerRequestID) == "" {
		t.Fatalf("get entitlements failed: code=%d body=%s", getRec.Code, getRec.Body.String())
	}
	assertValidSchema(t, spec, "TenantEntitlementResponse", getRec.Body.Bytes())

	// 5. POST /v1/tenants/{tid}/entitlements:check (allowed + action_not_allowed + quota_exceeded)
	wantQty := int64(20)
	checkOK := model.CoreV1EntitlementCheckRequest{ProductID: "xworkmate", Action: "workspace.sync", QuotaKey: "requests", RequestedQuantity: &wantQty}
	checkOKRaw, _ := json.Marshal(checkOK)
	assertValidSchema(t, spec, "EntitlementCheckRequest", checkOKRaw)
	chkRec := doCoreV1Request(h, http.MethodPost, "/v1/tenants/tenant_01/entitlements:check", checkOK, nil)
	if chkRec.Code != http.StatusOK {
		t.Fatalf("check allowed failed: %d %s", chkRec.Code, chkRec.Body.String())
	}
	assertValidSchema(t, spec, "EntitlementCheckResponse", chkRec.Body.Bytes())
	var chkResp model.CoreV1EntitlementCheckResponse
	_ = json.Unmarshal(chkRec.Body.Bytes(), &chkResp)
	if !chkResp.Allowed || chkResp.ReasonCode != "allowed" {
		t.Fatalf("expected allowed, got %+v", chkResp)
	}

	chkAction := model.CoreV1EntitlementCheckRequest{ProductID: "xworkmate", Action: "connect"}
	chkActionRec := doCoreV1Request(h, http.MethodPost, "/v1/tenants/tenant_01/entitlements:check", chkAction, nil)
	assertValidSchema(t, spec, "EntitlementCheckResponse", chkActionRec.Body.Bytes())
	_ = json.Unmarshal(chkActionRec.Body.Bytes(), &chkResp)
	if chkResp.Allowed || chkResp.ReasonCode != "action_not_allowed" {
		t.Fatalf("expected unconfigured 'connect' action to be denied, got %+v", chkResp)
	}

	overQty := int64(999)
	chkQuota := model.CoreV1EntitlementCheckRequest{ProductID: "xworkmate", Action: "workspace.sync", QuotaKey: "requests", RequestedQuantity: &overQty}
	chkQuotaRec := doCoreV1Request(h, http.MethodPost, "/v1/tenants/tenant_01/entitlements:check", chkQuota, nil)
	assertValidSchema(t, spec, "EntitlementCheckResponse", chkQuotaRec.Body.Bytes())
	_ = json.Unmarshal(chkQuotaRec.Body.Bytes(), &chkResp)
	if chkResp.Allowed || chkResp.ReasonCode != "quota_exceeded" {
		t.Fatalf("expected quota_exceeded, got %+v", chkResp)
	}

	// 6. Revoke v2 with expected_min_decision_version=1
	minV1 := int64(1)
	revokeReq := model.CoreV1EntitlementRevocationRequest{
		TenantID:                   "tenant_01",
		ProductID:                  "xworkmate",
		Source:                     "admin_grant",
		TargetStatus:               "revoked",
		ExpectedMinDecisionVersion: &minV1,
		ActorID:                    "svc_risk",
		Reason:                     "chargeback",
		RequestID:                  "req-revoke-2",
	}
	revokeRaw, _ := json.Marshal(revokeReq)
	assertValidSchema(t, spec, "EntitlementRevocationRequest", revokeRaw)
	revRec := doCoreV1Request(h, http.MethodPost, "/v1/internal/entitlements/revocations", revokeReq, map[string]string{
		headerIdempotencyKey: "idem-revoke-0002",
	})
	if revRec.Code != http.StatusOK {
		t.Fatalf("revoke failed: %d %s", revRec.Code, revRec.Body.String())
	}
	assertValidSchema(t, spec, "EntitlementMutationResponse", revRec.Body.Bytes())
	var v2 model.CoreV1EntitlementMutationResponse
	_ = json.Unmarshal(revRec.Body.Bytes(), &v2)
	if v2.DecisionVersion != 2 || v2.Status != "revoked" || len(v2.AllowedActions) != 0 {
		t.Fatalf("unexpected v2: %+v", v2)
	}

	// 7. Regression: late grant with ExpectedMinDecisionVersion == 1 rejected (409).
	staleV1 := grantReq
	staleV1.ExpectedMinDecisionVersion = &minV1
	staleV1.RequestID = "req-stale-1"
	staleRec := doCoreV1Request(h, http.MethodPost, "/v1/internal/entitlements/grants", staleV1, map[string]string{
		headerIdempotencyKey: "idem-late-min1",
	})
	assertErrorEnvelope(t, spec, staleRec, http.StatusConflict, false)

	// 8. Regression: late un-preconditioned grant (ExpectedMinVersion == 0 AND omitted)
	// MUST NOT overwrite newer revocation when cur.DecisionVersion > 0!
	zero := int64(0)
	unpreZero := grantReq
	unpreZero.ExpectedMinDecisionVersion = &zero
	unpreZero.RequestID = "req-late-zero"
	unpreZeroRec := doCoreV1Request(h, http.MethodPost, "/v1/internal/entitlements/grants", unpreZero, map[string]string{
		headerIdempotencyKey: "idem-late-zero",
	})
	assertErrorEnvelope(t, spec, unpreZeroRec, http.StatusConflict, false)

	unpreNil := grantReq
	unpreNil.ExpectedMinDecisionVersion = nil
	unpreNil.RequestID = "req-late-nil"
	unpreNilRec := doCoreV1Request(h, http.MethodPost, "/v1/internal/entitlements/grants", unpreNil, map[string]string{
		headerIdempotencyKey: "idem-late-nil",
	})
	assertErrorEnvelope(t, spec, unpreNilRec, http.StatusConflict, false)

	// Verify revocation is still intact at decision_version=2.
	chkRevRec := doCoreV1Request(h, http.MethodPost, "/v1/tenants/tenant_01/entitlements:check",
		model.CoreV1EntitlementCheckRequest{ProductID: "xworkmate", Action: "workspace.sync"}, nil)
	assertValidSchema(t, spec, "EntitlementCheckResponse", chkRevRec.Body.Bytes())
	_ = json.Unmarshal(chkRevRec.Body.Bytes(), &chkResp)
	if chkResp.Allowed || chkResp.ReasonCode != "entitlement_revoked" || chkResp.DecisionVersion != 2 {
		t.Fatalf("revocation was overwritten: %+v", chkResp)
	}
}

func TestCoreV1P2UsageEventsPartialFailureAndAuditCursorPagination(t *testing.T) {
	spec := loadCoreV1Spec(t)
	t0 := time.Date(2026, 12, 23, 9, 10, 0, 0, time.UTC)
	h := newTestCoreV1Handler(t, t0)

	entry := model.LedgerEntry{
		ID:              "ldg_01",
		AccountUUID:     "acct_01",
		TenantID:        "tenant_01",
		ProductID:       "xconnect",
		BucketStart:     t0,
		BucketEnd:       t0.Add(time.Minute),
		EntryType:       "usage_debit",
		RatedBytes:      1048576,
		DecisionVersion: 1,
	}

	// Valid usage event -> 200 accepted.
	good := model.CoreV1UsageEvent{
		EventID:    entry.ID,
		TenantID:   entry.TenantID,
		ProductID:  entry.ProductID,
		ActorID:    entry.AccountUUID,
		Source:     "billing-service",
		Unit:       "bytes",
		Quantity:   float64(entry.RatedBytes),
		OccurredAt: entry.BucketStart,
		RequestID:  "req_" + entry.ID,
	}
	batch1 := model.CoreV1UsageEventBatchRequest{Events: []model.CoreV1UsageEvent{good}}
	b1Raw, _ := json.Marshal(batch1)
	assertValidSchema(t, spec, "UsageEventBatchRequest", b1Raw)
	rec1 := doCoreV1Request(h, http.MethodPost, "/v1/internal/usage/events", batch1, map[string]string{
		headerIdempotencyKey: "idem-usage-0001",
	})
	if rec1.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid usage batch, got %d %s", rec1.Code, rec1.Body.String())
	}
	assertValidSchema(t, spec, "UsageEventBatchResponse", rec1.Body.Bytes())

	// Partial failure batch (1 duplicate + 1 invalid negative quantity) -> 207 Multi-Status.
	bad := good
	bad.EventID = "ldg_bad"
	bad.Quantity = -5
	batch2 := model.CoreV1UsageEventBatchRequest{Events: []model.CoreV1UsageEvent{good, bad}}
	rec2 := doCoreV1Request(h, http.MethodPost, "/v1/internal/usage/events", batch2, map[string]string{
		headerIdempotencyKey: "idem-usage-0002",
	})
	if rec2.Code != http.StatusMultiStatus {
		t.Fatalf("expected 207 for partial failure batch, got %d %s", rec2.Code, rec2.Body.String())
	}
	assertValidSchema(t, spec, "UsageEventBatchResponse", rec2.Body.Bytes())
	var b2Resp model.CoreV1UsageEventBatchResponse
	_ = json.Unmarshal(rec2.Body.Bytes(), &b2Resp)
	if b2Resp.AcceptedCount != 0 || b2Resp.DuplicateCount != 1 || b2Resp.RejectedCount != 1 {
		t.Fatalf("unexpected 207 counts: %+v", b2Resp)
	}

	// Exact replay of 207 preserves status code and sets Idempotency-Replayed: true.
	rec2Replay := doCoreV1Request(h, http.MethodPost, "/v1/internal/usage/events", batch2, map[string]string{
		headerIdempotencyKey: "idem-usage-0002",
	})
	if rec2Replay.Code != http.StatusMultiStatus || rec2Replay.Header().Get(headerIdempotencyReplay) != "true" {
		t.Fatalf("expected replayed 207, got code=%d replay=%q", rec2Replay.Code, rec2Replay.Header().Get(headerIdempotencyReplay))
	}

	// Record 3 audit events and verify cursor pagination.
	for i := range 3 {
		ev := model.CoreV1AuditEventCreateRequest{
			EventID:    "aud_" + strconv.Itoa(i+1),
			TenantID:   "tenant_01",
			ProductID:  "xconnect",
			ActorID:    "billing-service",
			Source:     "billing-service",
			Action:     entry.EntryType,
			OccurredAt: t0.Add(time.Duration(i) * time.Minute),
			RequestID:  "req_aud_" + strconv.Itoa(i+1),
		}
		evRaw, _ := json.Marshal(ev)
		assertValidSchema(t, spec, "AuditEventCreateRequest", evRaw)
		ar := doCoreV1Request(h, http.MethodPost, "/v1/internal/audit/events", ev, map[string]string{
			headerIdempotencyKey: "idem-audit-000" + strconv.Itoa(i+1),
		})
		if ar.Code != http.StatusCreated {
			t.Fatalf("expected 201 for audit %d, got %d %s", i, ar.Code, ar.Body.String())
		}
		assertValidSchema(t, spec, "AuditEventWriteResponse", ar.Body.Bytes())
	}

	// Page 1 (limit=2) -> aud_3, aud_2, has_more=true, next_cursor!=nil.
	p1 := doCoreV1Request(h, http.MethodGet, "/v1/tenants/tenant_01/audit-events?limit=2", nil, nil)
	if p1.Code != http.StatusOK {
		t.Fatalf("list audit page 1 failed: %d %s", p1.Code, p1.Body.String())
	}
	assertValidSchema(t, spec, "AuditEventListResponse", p1.Body.Bytes())
	var page1 model.CoreV1AuditEventListResponse
	_ = json.Unmarshal(p1.Body.Bytes(), &page1)
	if !page1.HasMore || page1.NextCursor == nil || len(page1.Items) != 2 || page1.Items[0].EventID != "aud_3" || page1.Items[1].EventID != "aud_2" {
		t.Fatalf("unexpected page1: %+v", page1)
	}

	// Page 2 -> aud_1, has_more=false, next_cursor==nil.
	p2 := doCoreV1Request(h, http.MethodGet, "/v1/tenants/tenant_01/audit-events?limit=2&cursor="+*page1.NextCursor, nil, nil)
	if p2.Code != http.StatusOK {
		t.Fatalf("list audit page 2 failed: %d %s", p2.Code, p2.Body.String())
	}
	assertValidSchema(t, spec, "AuditEventListResponse", p2.Body.Bytes())
	var page2 model.CoreV1AuditEventListResponse
	_ = json.Unmarshal(p2.Body.Bytes(), &page2)
	if page2.HasMore || page2.NextCursor != nil || len(page2.Items) != 1 || page2.Items[0].EventID != "aud_1" {
		t.Fatalf("unexpected page2: %+v", page2)
	}

	// Unauthenticated request returns 401 ErrorEnvelope.
	unauthReq := httptest.NewRequest(http.MethodGet, "/v1/tenants/tenant_01/audit-events", nil)
	unauthRec := httptest.NewRecorder()
	h.ServeHTTP(unauthRec, unauthReq)
	assertErrorEnvelope(t, spec, unauthRec, http.StatusUnauthorized, false)

	// Forbidden field smuggling on grant request rejected with 400 ErrorEnvelope.
	badRaw := `{"tenant_id":"t","product_id":"xconnect","source":"subscription","allowed_actions":[],"actor_id":"a","reason":"r","request_id":"req","stripe_price_id":"price_123"}`
	smuggleReq := httptest.NewRequest(http.MethodPost, "/v1/internal/entitlements/grants", strings.NewReader(badRaw))
	smuggleReq.Header.Set("Authorization", "Bearer "+testCoreV1Token)
	smuggleReq.Header.Set(headerIdempotencyKey, "idem-smuggle-01")
	smuggleRec := httptest.NewRecorder()
	h.ServeHTTP(smuggleRec, smuggleReq)
	assertErrorEnvelope(t, spec, smuggleRec, http.StatusBadRequest, false)
}
