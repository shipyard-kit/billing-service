package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"billing-service/internal/model"

	"github.com/google/uuid"
)

const (
	headerRequestID          = "X-Request-Id"
	headerIdempotencyKey     = "Idempotency-Key"
	headerIdempotencyReplay  = "Idempotency-Replayed"
	maxCoreV1BodyBytes       = 4 << 20
	maxCoreV1RequestIDLen    = 128
	minCoreV1IdempotencyLen  = 8
	maxCoreV1IdempotencyLen  = 128
	maxCoreV1UsageBatchSize  = 500
	defaultCoreV1AuditLimit  = 50
	maxCoreV1AuditLimit      = 200
	maxCoreV1CursorLen       = 512
)

var (
	coreV1ProductIDRegexp = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

	validEntitlementSources = map[string]struct{}{
		"subscription": {},
		"trial":        {},
		"whitelist":    {},
		"admin_grant":  {},
		"self_hosted":  {},
		"system":       {},
	}
	validGrantStatuses = map[string]struct{}{
		"active":   {},
		"trialing": {},
		"grace":    {},
	}
	validRevocationStatuses = map[string]struct{}{
		"revoked":   {},
		"suspended": {},
		"paused":    {},
	}

	ErrCoreV1NotFound            = errors.New("core_v1_not_found")
	ErrCoreV1StaleDecision       = errors.New("stale_decision_version")
	ErrCoreV1IdempotencyConflict = errors.New("idempotency_payload_mismatch")
)

// CoreV1IdempotencyRecord stores a persisted idempotent execution outcome.
type CoreV1IdempotencyRecord struct {
	PayloadDigest string
	StatusCode    int
	ResponseBody  []byte
}

// CoreV1AuditQuery specifies cursor-paginated filtering for tenant audit events.
type CoreV1AuditQuery struct {
	TenantID  string
	ProductID string
	ActorID   string
	Action    string
	From      *time.Time
	To        *time.Time
	Cursor    *CoreV1AuditCursor
	Limit     int
}

// CoreV1AuditCursor represents the opaque cursor position for (occurred_at DESC, event_id DESC).
type CoreV1AuditCursor struct {
	OccurredAt time.Time `json:"occurred_at"`
	EventID    string    `json:"event_id"`
}

// CoreV1Store abstracts durable persistence for Core API v1 endpoints.
type CoreV1Store interface {
	GetEntitlement(ctx context.Context, tenantID, productID string) (*model.CoreV1EntitlementMutationResponse, error)
	GrantEntitlement(ctx context.Context, req model.CoreV1EntitlementGrantRequest, now time.Time) (model.CoreV1EntitlementMutationResponse, error)
	RevokeEntitlement(ctx context.Context, req model.CoreV1EntitlementRevocationRequest, now time.Time) (model.CoreV1EntitlementMutationResponse, error)
	RecordUsageEvent(ctx context.Context, ev model.CoreV1UsageEvent, now time.Time) (duplicate bool, err error)
	RecordAuditEvent(ctx context.Context, req model.CoreV1AuditEventCreateRequest, now time.Time) (duplicate bool, recordedAt time.Time, err error)
	ListAuditEvents(ctx context.Context, q CoreV1AuditQuery) (items []model.CoreV1AuditEvent, nextCursor *CoreV1AuditCursor, hasMore bool, err error)
	GetIdempotency(ctx context.Context, tenantID, operation, key string) (*CoreV1IdempotencyRecord, error)
	PutIdempotency(ctx context.Context, tenantID, operation, key string, rec CoreV1IdempotencyRecord) error
}

// MemoryCoreV1Store is a concurrency-safe in-memory CoreV1Store for unit and contract tests.
type MemoryCoreV1Store struct {
	mu           sync.Mutex
	entitlements map[string]model.CoreV1EntitlementMutationResponse
	idempotency  map[string]CoreV1IdempotencyRecord
	usageEvents  map[string]model.CoreV1UsageEvent
	auditByKey   map[string]model.CoreV1AuditEvent
	auditByTen   map[string][]model.CoreV1AuditEvent
}

// NewMemoryCoreV1Store returns an empty in-memory Core API v1 store.
func NewMemoryCoreV1Store() *MemoryCoreV1Store {
	return &MemoryCoreV1Store{
		entitlements: make(map[string]model.CoreV1EntitlementMutationResponse),
		idempotency:  make(map[string]CoreV1IdempotencyRecord),
		usageEvents:  make(map[string]model.CoreV1UsageEvent),
		auditByKey:   make(map[string]model.CoreV1AuditEvent),
		auditByTen:   make(map[string][]model.CoreV1AuditEvent),
	}
}

func entitlementKey(tenantID, productID string) string {
	return tenantID + "\x00" + productID
}

func idempotencyMapKey(tenantID, operation, key string) string {
	return tenantID + "\x00" + operation + "\x00" + key
}

func usageEventKey(tenantID, productID, eventID string) string {
	return tenantID + "\x00" + productID + "\x00" + eventID
}

func cloneQuotas(src map[string]model.CoreV1QuotaAllowance) map[string]model.CoreV1QuotaAllowance {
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

func cloneEntitlement(in model.CoreV1EntitlementMutationResponse) model.CoreV1EntitlementMutationResponse {
	out := in
	out.AllowedActions = slices.Clone(in.AllowedActions)
	if out.AllowedActions == nil {
		out.AllowedActions = []string{}
	}
	out.Quotas = cloneQuotas(in.Quotas)
	if in.ValidUntil != nil {
		t := in.ValidUntil.UTC()
		out.ValidUntil = &t
	}
	out.UpdatedAt = in.UpdatedAt.UTC()
	return out
}

func (s *MemoryCoreV1Store) GetEntitlement(_ context.Context, tenantID, productID string) (*model.CoreV1EntitlementMutationResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if productID != "" {
		rec, ok := s.entitlements[entitlementKey(tenantID, productID)]
		if !ok {
			return nil, ErrCoreV1NotFound
		}
		cloned := cloneEntitlement(rec)
		return &cloned, nil
	}

	var (
		best  model.CoreV1EntitlementMutationResponse
		found bool
	)
	for _, rec := range s.entitlements {
		if rec.TenantID != tenantID {
			continue
		}
		if !found || rec.UpdatedAt.After(best.UpdatedAt) || (rec.UpdatedAt.Equal(best.UpdatedAt) && rec.DecisionVersion > best.DecisionVersion) {
			best = rec
			found = true
		}
	}
	if !found {
		return nil, ErrCoreV1NotFound
	}
	cloned := cloneEntitlement(best)
	return &cloned, nil
}

// checkDecisionPrecondition rejects stale versioned updates AND un-preconditioned
// overwrites (expectedMin == 0 or omitted) once a decision already exists.
func checkDecisionPrecondition(currentVersion int64, expectedMin *int64) error {
	if currentVersion == 0 {
		return nil
	}
	minVer := int64(0)
	if expectedMin != nil {
		minVer = *expectedMin
	}
	if minVer == 0 || minVer < currentVersion {
		return fmt.Errorf("%w: current=%d expected_min=%d", ErrCoreV1StaleDecision, currentVersion, minVer)
	}
	return nil
}

func (s *MemoryCoreV1Store) GrantEntitlement(_ context.Context, req model.CoreV1EntitlementGrantRequest, now time.Time) (model.CoreV1EntitlementMutationResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	key := entitlementKey(req.TenantID, req.ProductID)
	cur := s.entitlements[key]
	if err := checkDecisionPrecondition(cur.DecisionVersion, req.ExpectedMinDecisionVersion); err != nil {
		return model.CoreV1EntitlementMutationResponse{}, err
	}

	status := req.Status
	if status == "" {
		status = "active"
	}
	actions := slices.Clone(req.AllowedActions)
	if actions == nil {
		actions = []string{}
	}
	var validUntil *time.Time
	if req.ValidUntil != nil {
		t := req.ValidUntil.UTC()
		validUntil = &t
	}
	next := model.CoreV1EntitlementMutationResponse{
		TenantID:        req.TenantID,
		ProductID:       req.ProductID,
		Status:          status,
		AllowedActions:  actions,
		Quotas:          cloneQuotas(req.Quotas),
		ValidUntil:      validUntil,
		Source:          req.Source,
		DecisionVersion: cur.DecisionVersion + 1,
		UpdatedAt:       now.UTC(),
	}
	s.entitlements[key] = cloneEntitlement(next)
	return next, nil
}

func (s *MemoryCoreV1Store) RevokeEntitlement(_ context.Context, req model.CoreV1EntitlementRevocationRequest, now time.Time) (model.CoreV1EntitlementMutationResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	key := entitlementKey(req.TenantID, req.ProductID)
	cur := s.entitlements[key]
	if err := checkDecisionPrecondition(cur.DecisionVersion, req.ExpectedMinDecisionVersion); err != nil {
		return model.CoreV1EntitlementMutationResponse{}, err
	}

	targetStatus := req.TargetStatus
	if targetStatus == "" {
		targetStatus = "revoked"
	}
	updatedAt := now.UTC()
	if req.EffectiveAt != nil {
		updatedAt = req.EffectiveAt.UTC()
	}
	next := model.CoreV1EntitlementMutationResponse{
		TenantID:        req.TenantID,
		ProductID:       req.ProductID,
		Status:          targetStatus,
		AllowedActions:  []string{},
		Quotas:          cloneQuotas(cur.Quotas),
		ValidUntil:      nil,
		Source:          req.Source,
		DecisionVersion: cur.DecisionVersion + 1,
		UpdatedAt:       updatedAt,
	}
	s.entitlements[key] = cloneEntitlement(next)
	return next, nil
}

func (s *MemoryCoreV1Store) RecordUsageEvent(_ context.Context, ev model.CoreV1UsageEvent, _ time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	key := usageEventKey(ev.TenantID, ev.ProductID, ev.EventID)
	if _, exists := s.usageEvents[key]; exists {
		return true, nil
	}
	cloned := ev
	cloned.OccurredAt = ev.OccurredAt.UTC()
	cloned.Dimensions = maps.Clone(ev.Dimensions)
	s.usageEvents[key] = cloned
	return false, nil
}

func (s *MemoryCoreV1Store) RecordAuditEvent(_ context.Context, req model.CoreV1AuditEventCreateRequest, now time.Time) (bool, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	key := req.TenantID + "\x00" + req.EventID
	if prev, exists := s.auditByKey[key]; exists {
		if prev.RecordedAt != nil {
			return true, prev.RecordedAt.UTC(), nil
		}
		return true, now.UTC(), nil
	}

	recordedAt := now.UTC()
	ev := model.CoreV1AuditEvent{
		EventID:    req.EventID,
		TenantID:   req.TenantID,
		ProductID:  req.ProductID,
		ActorID:    req.ActorID,
		Source:     req.Source,
		Action:     req.Action,
		TargetID:   req.TargetID,
		Reason:     req.Reason,
		OccurredAt: req.OccurredAt.UTC(),
		RecordedAt: &recordedAt,
		RequestID:  req.RequestID,
		Before:     maps.Clone(req.Before),
		After:      maps.Clone(req.After),
		Metadata:   maps.Clone(req.Metadata),
	}
	s.auditByKey[key] = ev
	s.auditByTen[req.TenantID] = append(s.auditByTen[req.TenantID], ev)
	return false, recordedAt, nil
}

func (s *MemoryCoreV1Store) ListAuditEvents(_ context.Context, q CoreV1AuditQuery) ([]model.CoreV1AuditEvent, *CoreV1AuditCursor, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	all := slices.Clone(s.auditByTen[q.TenantID])
	sort.Slice(all, func(i, j int) bool {
		if !all[i].OccurredAt.Equal(all[j].OccurredAt) {
			return all[i].OccurredAt.After(all[j].OccurredAt)
		}
		return all[i].EventID > all[j].EventID
	})

	filtered := make([]model.CoreV1AuditEvent, 0, len(all))
	for _, ev := range all {
		if !matchesAuditFilter(ev, q) {
			continue
		}
		filtered = append(filtered, ev)
	}

	limit := q.Limit
	if limit <= 0 {
		limit = defaultCoreV1AuditLimit
	}
	hasMore := len(filtered) > limit
	if hasMore {
		filtered = filtered[:limit]
	}
	var next *CoreV1AuditCursor
	if hasMore && len(filtered) > 0 {
		last := filtered[len(filtered)-1]
		next = &CoreV1AuditCursor{OccurredAt: last.OccurredAt.UTC(), EventID: last.EventID}
	}
	return filtered, next, hasMore, nil
}

func matchesAuditFilter(ev model.CoreV1AuditEvent, q CoreV1AuditQuery) bool {
	if q.ProductID != "" && ev.ProductID != q.ProductID {
		return false
	}
	if q.ActorID != "" && ev.ActorID != q.ActorID {
		return false
	}
	if q.Action != "" && ev.Action != q.Action && !strings.HasPrefix(ev.Action, q.Action) {
		return false
	}
	if q.From != nil && ev.OccurredAt.Before(q.From.UTC()) {
		return false
	}
	if q.To != nil && !ev.OccurredAt.Before(q.To.UTC()) {
		return false
	}
	if q.Cursor != nil {
		if ev.OccurredAt.After(q.Cursor.OccurredAt) {
			return false
		}
		if ev.OccurredAt.Equal(q.Cursor.OccurredAt) && ev.EventID >= q.Cursor.EventID {
			return false
		}
	}
	return true
}

func (s *MemoryCoreV1Store) GetIdempotency(_ context.Context, tenantID, operation, key string) (*CoreV1IdempotencyRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rec, ok := s.idempotency[idempotencyMapKey(tenantID, operation, key)]
	if !ok {
		return nil, nil
	}
	return &CoreV1IdempotencyRecord{
		PayloadDigest: rec.PayloadDigest,
		StatusCode:    rec.StatusCode,
		ResponseBody:  slices.Clone(rec.ResponseBody),
	}, nil
}

func (s *MemoryCoreV1Store) PutIdempotency(_ context.Context, tenantID, operation, key string, rec CoreV1IdempotencyRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	k := idempotencyMapKey(tenantID, operation, key)
	if prev, exists := s.idempotency[k]; exists {
		if prev.PayloadDigest != rec.PayloadDigest {
			return ErrCoreV1IdempotencyConflict
		}
		return nil
	}
	s.idempotency[k] = CoreV1IdempotencyRecord{
		PayloadDigest: rec.PayloadDigest,
		StatusCode:    rec.StatusCode,
		ResponseBody:  slices.Clone(rec.ResponseBody),
	}
	return nil
}

// WithCoreV1Store attaches a CoreV1Store implementation to the Handler.
func (h *Handler) WithCoreV1Store(store CoreV1Store) *Handler {
	h.coreStore = store
	return h
}

func (h *Handler) coreV1Now() time.Time {
	if h.now != nil {
		return h.now().UTC()
	}
	return time.Now().UTC()
}

func (h *Handler) prepareCoreV1(w http.ResponseWriter, r *http.Request) (string, bool) {
	reqID := strings.TrimSpace(r.Header.Get(headerRequestID))
	if reqID == "" || len(reqID) > maxCoreV1RequestIDLen {
		reqID = uuid.NewString()
	}
	w.Header().Set(headerRequestID, reqID)

	if !h.authorizeCoreV1Bearer(r) {
		writeCoreV1Error(w, reqID, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer credential", false, nil)
		return reqID, false
	}
	if h.coreStore == nil {
		writeCoreV1Error(w, reqID, http.StatusServiceUnavailable, "core_v1_store_unconfigured", "Core API v1 store is not configured", false, nil)
		return reqID, false
	}
	return reqID, true
}

func (h *Handler) authorizeCoreV1Bearer(r *http.Request) bool {
	if h.token == "" {
		return false
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	want := "Bearer " + h.token
	if len(auth) != len(want) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(auth), []byte(want)) == 1
}

func writeCoreV1Error(w http.ResponseWriter, reqID string, status int, code, message string, retryable bool, details map[string]any) {
	if details == nil {
		details = map[string]any{}
	}
	w.Header().Set(headerRequestID, reqID)
	writeJSON(w, status, model.CoreV1ErrorEnvelope{
		Error: model.CoreV1ErrorDetail{
			Code:      code,
			Message:   message,
			Retryable: retryable,
			RequestID: reqID,
			Details:   details,
		},
	})
}

func writeCoreV1RawJSON(w http.ResponseWriter, reqID string, status int, body []byte, replayed bool) {
	w.Header().Set(headerRequestID, reqID)
	if replayed {
		w.Header().Set(headerIdempotencyReplay, "true")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func decodeStrictJSON(r *http.Request, dst any) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxCoreV1BodyBytes))
	if err != nil {
		return err
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return errors.New("empty request body")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing JSON content")
	}
	return nil
}

func readIdempotencyKey(r *http.Request) (string, error) {
	key := strings.TrimSpace(r.Header.Get(headerIdempotencyKey))
	if len(key) < minCoreV1IdempotencyLen || len(key) > maxCoreV1IdempotencyLen {
		return "", fmt.Errorf("%s header must be between %d and %d characters", headerIdempotencyKey, minCoreV1IdempotencyLen, maxCoreV1IdempotencyLen)
	}
	return key, nil
}

func digestPayload(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func (h *Handler) checkIdempotencyReplay(w http.ResponseWriter, r *http.Request, reqID, tenantID, op, key, digest string) bool {
	prev, err := h.coreStore.GetIdempotency(r.Context(), tenantID, op, key)
	if err != nil {
		writeCoreV1Error(w, reqID, http.StatusInternalServerError, "internal_error", "failed to read idempotency state", true, nil)
		return true
	}
	if prev == nil {
		return false
	}
	if prev.PayloadDigest != digest {
		writeCoreV1Error(w, reqID, http.StatusConflict, "idempotency_conflict", "Idempotency-Key already used with a different payload", false, nil)
		return true
	}
	writeCoreV1RawJSON(w, reqID, prev.StatusCode, prev.ResponseBody, true)
	return true
}

func (h *Handler) respondWithIdempotency(w http.ResponseWriter, r *http.Request, reqID, tenantID, op, key, digest string, status int, payload any) {
	body, err := json.Marshal(payload)
	if err != nil {
		writeCoreV1Error(w, reqID, http.StatusInternalServerError, "internal_error", "failed to encode response", true, nil)
		return
	}
	if err := h.coreStore.PutIdempotency(r.Context(), tenantID, op, key, CoreV1IdempotencyRecord{
		PayloadDigest: digest,
		StatusCode:    status,
		ResponseBody:  body,
	}); err != nil {
		if errors.Is(err, ErrCoreV1IdempotencyConflict) {
			writeCoreV1Error(w, reqID, http.StatusConflict, "idempotency_conflict", "Idempotency-Key already used with a different payload", false, nil)
			return
		}
		writeCoreV1Error(w, reqID, http.StatusInternalServerError, "internal_error", "failed to persist idempotency state", true, nil)
		return
	}
	writeCoreV1RawJSON(w, reqID, status, body, false)
}

func (h *Handler) handleGetTenantEntitlements(w http.ResponseWriter, r *http.Request) {
	reqID, ok := h.prepareCoreV1(w, r)
	if !ok {
		return
	}
	tid := strings.TrimSpace(r.PathValue("tid"))
	if tid == "" || len(tid) > 128 {
		writeCoreV1Error(w, reqID, http.StatusBadRequest, "invalid_request", "invalid tenant_id path parameter", false, nil)
		return
	}
	productID := strings.TrimSpace(r.URL.Query().Get("product_id"))
	if productID != "" && !coreV1ProductIDRegexp.MatchString(productID) {
		writeCoreV1Error(w, reqID, http.StatusBadRequest, "invalid_request", "invalid product_id query parameter", false, nil)
		return
	}
	ent, err := h.coreStore.GetEntitlement(r.Context(), tid, productID)
	if err != nil {
		if errors.Is(err, ErrCoreV1NotFound) {
			writeCoreV1Error(w, reqID, http.StatusNotFound, "not_found", "entitlement not found", false, nil)
			return
		}
		writeCoreV1Error(w, reqID, http.StatusInternalServerError, "internal_error", "failed to read entitlement", true, nil)
		return
	}
	evaluatedAt := h.coreV1Now()
	pid := ent.ProductID
	writeJSON(w, http.StatusOK, model.CoreV1TenantEntitlementResponse{
		TenantID:        ent.TenantID,
		ProductID:       &pid,
		Status:          ent.Status,
		AllowedActions:  ent.AllowedActions,
		Quotas:          ent.Quotas,
		ValidUntil:      ent.ValidUntil,
		Source:          ent.Source,
		DecisionVersion: ent.DecisionVersion,
		EvaluatedAt:     &evaluatedAt,
	})
}

func evaluateEntitlementCheck(ent *model.CoreV1EntitlementMutationResponse, req model.CoreV1EntitlementCheckRequest, now time.Time) (bool, string) {
	if ent.Status == "revoked" {
		return false, "entitlement_revoked"
	}
	if ent.Status != "active" && ent.Status != "trialing" && ent.Status != "grace" {
		return false, "entitlement_inactive"
	}
	if ent.ValidUntil != nil && !now.Before(ent.ValidUntil.UTC()) {
		return false, "entitlement_expired"
	}
	if !slices.Contains(ent.AllowedActions, req.Action) {
		return false, "action_not_allowed"
	}
	if req.QuotaKey != "" && req.RequestedQuantity != nil {
		if allowance, exists := ent.Quotas[req.QuotaKey]; exists && allowance.Remaining != nil && *req.RequestedQuantity > *allowance.Remaining {
			return false, "quota_exceeded"
		}
	}
	return true, "allowed"
}

func (h *Handler) handleCheckTenantEntitlement(w http.ResponseWriter, r *http.Request) {
	reqID, ok := h.prepareCoreV1(w, r)
	if !ok {
		return
	}
	tid := strings.TrimSpace(r.PathValue("tid"))
	if tid == "" || len(tid) > 128 {
		writeCoreV1Error(w, reqID, http.StatusBadRequest, "invalid_request", "invalid tenant_id path parameter", false, nil)
		return
	}
	var req model.CoreV1EntitlementCheckRequest
	if err := decodeStrictJSON(r, &req); err != nil {
		writeCoreV1Error(w, reqID, http.StatusBadRequest, "invalid_request", err.Error(), false, nil)
		return
	}
	if err := validateCheckRequest(req); err != nil {
		writeCoreV1Error(w, reqID, http.StatusBadRequest, "invalid_request", err.Error(), false, nil)
		return
	}
	ent, err := h.coreStore.GetEntitlement(r.Context(), tid, req.ProductID)
	if err != nil {
		if errors.Is(err, ErrCoreV1NotFound) {
			writeCoreV1Error(w, reqID, http.StatusNotFound, "not_found", "entitlement not found", false, nil)
			return
		}
		writeCoreV1Error(w, reqID, http.StatusInternalServerError, "internal_error", "failed to read entitlement", true, nil)
		return
	}
	allowed, reasonCode := evaluateEntitlementCheck(ent, req, h.coreV1Now())
	writeJSON(w, http.StatusOK, model.CoreV1EntitlementCheckResponse{
		Allowed:         allowed,
		ReasonCode:      reasonCode,
		TenantID:        ent.TenantID,
		ProductID:       ent.ProductID,
		Action:          req.Action,
		Status:          ent.Status,
		AllowedActions:  ent.AllowedActions,
		Quotas:          ent.Quotas,
		ValidUntil:      ent.ValidUntil,
		Source:          ent.Source,
		DecisionVersion: ent.DecisionVersion,
	})
}

func validateCheckRequest(req model.CoreV1EntitlementCheckRequest) error {
	if !coreV1ProductIDRegexp.MatchString(req.ProductID) {
		return errors.New("invalid product_id")
	}
	if req.Action == "" || len(req.Action) > 128 {
		return errors.New("action must be between 1 and 128 characters")
	}
	if req.RequestedQuantity != nil && *req.RequestedQuantity < 0 {
		return errors.New("requested_quantity must be >= 0")
	}
	if len(req.ResourceID) > 256 || len(req.QuotaKey) > 128 {
		return errors.New("resource_id or quota_key exceeds maximum length")
	}
	return nil
}

func validateQuotas(quotas map[string]model.CoreV1QuotaAllowance) error {
	for k, q := range quotas {
		if q.Unit == "" {
			return fmt.Errorf("quota %q unit is required", k)
		}
		if q.Limit != nil && *q.Limit < 0 {
			return fmt.Errorf("quota %q limit must be >= 0", k)
		}
		if q.Remaining != nil && *q.Remaining < 0 {
			return fmt.Errorf("quota %q remaining must be >= 0", k)
		}
	}
	return nil
}

func validateGrantRequest(req model.CoreV1EntitlementGrantRequest) error {
	if req.TenantID == "" || len(req.TenantID) > 128 {
		return errors.New("tenant_id must be between 1 and 128 characters")
	}
	if !coreV1ProductIDRegexp.MatchString(req.ProductID) {
		return errors.New("invalid product_id")
	}
	if _, ok := validEntitlementSources[req.Source]; !ok {
		return errors.New("invalid source")
	}
	if req.Status != "" {
		if _, ok := validGrantStatuses[req.Status]; !ok {
			return errors.New("invalid status")
		}
	}
	if req.AllowedActions == nil {
		return errors.New("allowed_actions is required")
	}
	if req.ExpectedMinDecisionVersion != nil && *req.ExpectedMinDecisionVersion < 0 {
		return errors.New("expected_min_decision_version must be >= 0")
	}
	if err := validateCommonMutationMeta(req.ActorID, req.Reason, req.RequestID); err != nil {
		return err
	}
	return validateQuotas(req.Quotas)
}

func validateRevocationRequest(req model.CoreV1EntitlementRevocationRequest) error {
	if req.TenantID == "" || len(req.TenantID) > 128 {
		return errors.New("tenant_id must be between 1 and 128 characters")
	}
	if !coreV1ProductIDRegexp.MatchString(req.ProductID) {
		return errors.New("invalid product_id")
	}
	if _, ok := validEntitlementSources[req.Source]; !ok {
		return errors.New("invalid source")
	}
	if req.TargetStatus != "" {
		if _, ok := validRevocationStatuses[req.TargetStatus]; !ok {
			return errors.New("invalid target_status")
		}
	}
	if req.ExpectedMinDecisionVersion != nil && *req.ExpectedMinDecisionVersion < 0 {
		return errors.New("expected_min_decision_version must be >= 0")
	}
	return validateCommonMutationMeta(req.ActorID, req.Reason, req.RequestID)
}

func validateCommonMutationMeta(actorID, reason, requestID string) error {
	if actorID == "" || len(actorID) > 128 {
		return errors.New("actor_id must be between 1 and 128 characters")
	}
	if reason == "" || len(reason) > 500 {
		return errors.New("reason must be between 1 and 500 characters")
	}
	if requestID == "" || len(requestID) > 128 {
		return errors.New("request_id must be between 1 and 128 characters")
	}
	return nil
}

func (h *Handler) handleGrantEntitlement(w http.ResponseWriter, r *http.Request) {
	reqID, ok := h.prepareCoreV1(w, r)
	if !ok {
		return
	}
	idemKey, err := readIdempotencyKey(r)
	if err != nil {
		writeCoreV1Error(w, reqID, http.StatusBadRequest, "invalid_request", err.Error(), false, nil)
		return
	}
	var req model.CoreV1EntitlementGrantRequest
	if err := decodeStrictJSON(r, &req); err != nil {
		writeCoreV1Error(w, reqID, http.StatusBadRequest, "invalid_request", err.Error(), false, nil)
		return
	}
	if err := validateGrantRequest(req); err != nil {
		writeCoreV1Error(w, reqID, http.StatusBadRequest, "invalid_request", err.Error(), false, nil)
		return
	}
	digest, err := digestPayload(req)
	if err != nil {
		writeCoreV1Error(w, reqID, http.StatusInternalServerError, "internal_error", "failed to hash request", true, nil)
		return
	}
	if h.checkIdempotencyReplay(w, r, reqID, req.TenantID, "entitlement_grant", idemKey, digest) {
		return
	}
	res, err := h.coreStore.GrantEntitlement(r.Context(), req, h.coreV1Now())
	if err != nil {
		h.writeMutationError(w, reqID, err)
		return
	}
	h.respondWithIdempotency(w, r, reqID, req.TenantID, "entitlement_grant", idemKey, digest, http.StatusOK, res)
}

func (h *Handler) handleRevokeEntitlement(w http.ResponseWriter, r *http.Request) {
	reqID, ok := h.prepareCoreV1(w, r)
	if !ok {
		return
	}
	idemKey, err := readIdempotencyKey(r)
	if err != nil {
		writeCoreV1Error(w, reqID, http.StatusBadRequest, "invalid_request", err.Error(), false, nil)
		return
	}
	var req model.CoreV1EntitlementRevocationRequest
	if err := decodeStrictJSON(r, &req); err != nil {
		writeCoreV1Error(w, reqID, http.StatusBadRequest, "invalid_request", err.Error(), false, nil)
		return
	}
	if err := validateRevocationRequest(req); err != nil {
		writeCoreV1Error(w, reqID, http.StatusBadRequest, "invalid_request", err.Error(), false, nil)
		return
	}
	digest, err := digestPayload(req)
	if err != nil {
		writeCoreV1Error(w, reqID, http.StatusInternalServerError, "internal_error", "failed to hash request", true, nil)
		return
	}
	if h.checkIdempotencyReplay(w, r, reqID, req.TenantID, "entitlement_revoke", idemKey, digest) {
		return
	}
	res, err := h.coreStore.RevokeEntitlement(r.Context(), req, h.coreV1Now())
	if err != nil {
		h.writeMutationError(w, reqID, err)
		return
	}
	h.respondWithIdempotency(w, r, reqID, req.TenantID, "entitlement_revoke", idemKey, digest, http.StatusOK, res)
}

func (h *Handler) writeMutationError(w http.ResponseWriter, reqID string, err error) {
	if errors.Is(err, ErrCoreV1StaleDecision) {
		writeCoreV1Error(w, reqID, http.StatusConflict, "stale_decision_version", err.Error(), false, nil)
		return
	}
	writeCoreV1Error(w, reqID, http.StatusInternalServerError, "internal_error", "failed to apply entitlement mutation", true, nil)
}

func validateUsageEvent(ev model.CoreV1UsageEvent) error {
	if ev.EventID == "" || len(ev.EventID) > 128 {
		return errors.New("event_id must be between 1 and 128 characters")
	}
	if ev.TenantID == "" || len(ev.TenantID) > 128 {
		return errors.New("tenant_id must be between 1 and 128 characters")
	}
	if !coreV1ProductIDRegexp.MatchString(ev.ProductID) {
		return errors.New("invalid product_id")
	}
	if ev.ActorID == "" || len(ev.ActorID) > 128 {
		return errors.New("actor_id must be between 1 and 128 characters")
	}
	if ev.Source == "" || len(ev.Source) > 128 {
		return errors.New("source must be between 1 and 128 characters")
	}
	if ev.Unit == "" || len(ev.Unit) > 64 {
		return errors.New("unit must be between 1 and 64 characters")
	}
	if math.IsNaN(ev.Quantity) || math.IsInf(ev.Quantity, 0) || ev.Quantity < 0 {
		return errors.New("quantity must be a finite number >= 0")
	}
	if ev.OccurredAt.IsZero() {
		return errors.New("occurred_at is required")
	}
	if ev.RequestID == "" || len(ev.RequestID) > 128 {
		return errors.New("request_id must be between 1 and 128 characters")
	}
	return nil
}

func usageBatchIdempotencyTenant(events []model.CoreV1UsageEvent) string {
	seen := make(map[string]struct{}, len(events))
	for _, ev := range events {
		if ev.TenantID != "" {
			seen[ev.TenantID] = struct{}{}
		}
	}
	if len(seen) == 0 {
		return "_empty"
	}
	tenants := make([]string, 0, len(seen))
	for t := range seen {
		tenants = append(tenants, t)
	}
	if len(tenants) == 1 {
		return tenants[0]
	}
	sort.Strings(tenants)
	sum := sha256.Sum256([]byte(strings.Join(tenants, "\x00")))
	return "multi:" + hex.EncodeToString(sum[:16])
}

func (h *Handler) handleIngestUsageEvents(w http.ResponseWriter, r *http.Request) {
	reqID, ok := h.prepareCoreV1(w, r)
	if !ok {
		return
	}
	idemKey, err := readIdempotencyKey(r)
	if err != nil {
		writeCoreV1Error(w, reqID, http.StatusBadRequest, "invalid_request", err.Error(), false, nil)
		return
	}
	var req model.CoreV1UsageEventBatchRequest
	if err := decodeStrictJSON(r, &req); err != nil {
		writeCoreV1Error(w, reqID, http.StatusBadRequest, "invalid_request", err.Error(), false, nil)
		return
	}
	if len(req.Events) == 0 || len(req.Events) > maxCoreV1UsageBatchSize {
		writeCoreV1Error(w, reqID, http.StatusBadRequest, "invalid_request", "events must contain between 1 and 500 items", false, nil)
		return
	}
	digest, err := digestPayload(req)
	if err != nil {
		writeCoreV1Error(w, reqID, http.StatusInternalServerError, "internal_error", "failed to hash request", true, nil)
		return
	}
	scopeTenant := usageBatchIdempotencyTenant(req.Events)
	if h.checkIdempotencyReplay(w, r, reqID, scopeTenant, "usage_events", idemKey, digest) {
		return
	}

	resp := h.processUsageBatch(r.Context(), req.Events, reqID)
	status := http.StatusOK
	if resp.RejectedCount > 0 {
		status = http.StatusMultiStatus
	}
	h.respondWithIdempotency(w, r, reqID, scopeTenant, "usage_events", idemKey, digest, status, resp)
}

func (h *Handler) processUsageBatch(ctx context.Context, events []model.CoreV1UsageEvent, reqID string) model.CoreV1UsageEventBatchResponse {
	resp := model.CoreV1UsageEventBatchResponse{
		Results: make([]model.CoreV1UsageEventItemResult, 0, len(events)),
	}
	now := h.coreV1Now()
	for _, ev := range events {
		if err := validateUsageEvent(ev); err != nil {
			resp.RejectedCount++
			resp.Results = append(resp.Results, model.CoreV1UsageEventItemResult{
				EventID: ev.EventID,
				Status:  "rejected",
				Error: &model.CoreV1ErrorDetail{
					Code:      "invalid_usage_event",
					Message:   err.Error(),
					Retryable: false,
					RequestID: reqID,
					Details:   map[string]any{},
				},
			})
			continue
		}
		dup, err := h.coreStore.RecordUsageEvent(ctx, ev, now)
		if err != nil {
			resp.RejectedCount++
			resp.Results = append(resp.Results, model.CoreV1UsageEventItemResult{
				EventID: ev.EventID,
				Status:  "rejected",
				Error: &model.CoreV1ErrorDetail{
					Code:      "usage_event_write_failed",
					Message:   "failed to record usage event",
					Retryable: true,
					RequestID: reqID,
					Details:   map[string]any{},
				},
			})
			continue
		}
		if dup {
			resp.DuplicateCount++
			resp.Results = append(resp.Results, model.CoreV1UsageEventItemResult{EventID: ev.EventID, Status: "duplicate"})
		} else {
			resp.AcceptedCount++
			resp.Results = append(resp.Results, model.CoreV1UsageEventItemResult{EventID: ev.EventID, Status: "accepted"})
		}
	}
	return resp
}

func validateAuditEventCreate(req model.CoreV1AuditEventCreateRequest) error {
	if req.EventID == "" || len(req.EventID) > 128 {
		return errors.New("event_id must be between 1 and 128 characters")
	}
	if req.TenantID == "" || len(req.TenantID) > 128 {
		return errors.New("tenant_id must be between 1 and 128 characters")
	}
	if !coreV1ProductIDRegexp.MatchString(req.ProductID) {
		return errors.New("invalid product_id")
	}
	if req.ActorID == "" || len(req.ActorID) > 128 {
		return errors.New("actor_id must be between 1 and 128 characters")
	}
	if req.Source == "" || len(req.Source) > 128 {
		return errors.New("source must be between 1 and 128 characters")
	}
	if len(req.Action) > 128 || len(req.TargetID) > 128 || len(req.Reason) > 500 {
		return errors.New("audit field exceeds maximum length")
	}
	if req.OccurredAt.IsZero() {
		return errors.New("occurred_at is required")
	}
	if req.RequestID == "" || len(req.RequestID) > 128 {
		return errors.New("request_id must be between 1 and 128 characters")
	}
	return nil
}

func (h *Handler) handleRecordAuditEvent(w http.ResponseWriter, r *http.Request) {
	reqID, ok := h.prepareCoreV1(w, r)
	if !ok {
		return
	}
	idemKey, err := readIdempotencyKey(r)
	if err != nil {
		writeCoreV1Error(w, reqID, http.StatusBadRequest, "invalid_request", err.Error(), false, nil)
		return
	}
	var req model.CoreV1AuditEventCreateRequest
	if err := decodeStrictJSON(r, &req); err != nil {
		writeCoreV1Error(w, reqID, http.StatusBadRequest, "invalid_request", err.Error(), false, nil)
		return
	}
	if err := validateAuditEventCreate(req); err != nil {
		writeCoreV1Error(w, reqID, http.StatusBadRequest, "invalid_request", err.Error(), false, nil)
		return
	}
	digest, err := digestPayload(req)
	if err != nil {
		writeCoreV1Error(w, reqID, http.StatusInternalServerError, "internal_error", "failed to hash request", true, nil)
		return
	}
	if h.checkIdempotencyReplay(w, r, reqID, req.TenantID, "audit_event", idemKey, digest) {
		return
	}
	dup, recordedAt, err := h.coreStore.RecordAuditEvent(r.Context(), req, h.coreV1Now())
	if err != nil {
		writeCoreV1Error(w, reqID, http.StatusInternalServerError, "internal_error", "failed to record audit event", true, nil)
		return
	}
	status := "recorded"
	if dup {
		status = "duplicate"
	}
	resp := model.CoreV1AuditEventWriteResponse{
		EventID:    req.EventID,
		TenantID:   req.TenantID,
		Status:     status,
		RecordedAt: recordedAt.UTC(),
	}
	h.respondWithIdempotency(w, r, reqID, req.TenantID, "audit_event", idemKey, digest, http.StatusCreated, resp)
}

func encodeAuditCursor(c *CoreV1AuditCursor) *string {
	if c == nil {
		return nil
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return nil
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	return &encoded
}

func decodeAuditCursor(raw string) (*CoreV1AuditCursor, error) {
	if len(raw) > maxCoreV1CursorLen {
		return nil, errors.New("cursor exceeds maximum length")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, errors.New("invalid cursor encoding")
	}
	var c CoreV1AuditCursor
	if err := json.Unmarshal(decoded, &c); err != nil {
		return nil, errors.New("invalid cursor payload")
	}
	if c.OccurredAt.IsZero() || c.EventID == "" {
		return nil, errors.New("incomplete cursor")
	}
	c.OccurredAt = c.OccurredAt.UTC()
	return &c, nil
}

func parseAuditQuery(r *http.Request, tenantID string) (CoreV1AuditQuery, error) {
	q := CoreV1AuditQuery{
		TenantID:  tenantID,
		ProductID: strings.TrimSpace(r.URL.Query().Get("product_id")),
		ActorID:   strings.TrimSpace(r.URL.Query().Get("actor_id")),
		Action:    strings.TrimSpace(r.URL.Query().Get("action")),
		Limit:     defaultCoreV1AuditLimit,
	}
	if q.ProductID != "" && !coreV1ProductIDRegexp.MatchString(q.ProductID) {
		return q, errors.New("invalid product_id")
	}
	if len(q.ActorID) > 128 || len(q.Action) > 128 {
		return q, errors.New("actor_id or action exceeds maximum length")
	}
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		n, err := strconv.Atoi(rawLimit)
		if err != nil || n < 1 || n > maxCoreV1AuditLimit {
			return q, errors.New("limit must be between 1 and 200")
		}
		q.Limit = n
	}
	if rawCursor := strings.TrimSpace(r.URL.Query().Get("cursor")); rawCursor != "" {
		c, err := decodeAuditCursor(rawCursor)
		if err != nil {
			return q, err
		}
		q.Cursor = c
	}
	if rawFrom := strings.TrimSpace(r.URL.Query().Get("from")); rawFrom != "" {
		t, err := time.Parse(time.RFC3339Nano, rawFrom)
		if err != nil {
			return q, errors.New("invalid from timestamp")
		}
		tu := t.UTC()
		q.From = &tu
	}
	if rawTo := strings.TrimSpace(r.URL.Query().Get("to")); rawTo != "" {
		t, err := time.Parse(time.RFC3339Nano, rawTo)
		if err != nil {
			return q, errors.New("invalid to timestamp")
		}
		tu := t.UTC()
		q.To = &tu
	}
	return q, nil
}

func (h *Handler) handleListTenantAuditEvents(w http.ResponseWriter, r *http.Request) {
	reqID, ok := h.prepareCoreV1(w, r)
	if !ok {
		return
	}
	tid := strings.TrimSpace(r.PathValue("tid"))
	if tid == "" || len(tid) > 128 {
		writeCoreV1Error(w, reqID, http.StatusBadRequest, "invalid_request", "invalid tenant_id path parameter", false, nil)
		return
	}
	q, err := parseAuditQuery(r, tid)
	if err != nil {
		writeCoreV1Error(w, reqID, http.StatusBadRequest, "invalid_request", err.Error(), false, nil)
		return
	}
	items, nextCursor, hasMore, err := h.coreStore.ListAuditEvents(r.Context(), q)
	if err != nil {
		writeCoreV1Error(w, reqID, http.StatusInternalServerError, "internal_error", "failed to list audit events", true, nil)
		return
	}
	if items == nil {
		items = []model.CoreV1AuditEvent{}
	}
	writeJSON(w, http.StatusOK, model.CoreV1AuditEventListResponse{
		Items:      items,
		NextCursor: encodeAuditCursor(nextCursor),
		HasMore:    hasMore,
	})
}
