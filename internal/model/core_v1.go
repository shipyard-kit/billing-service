package model

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// Core API v1 ErrorEnvelope / ErrorDetail schemas.
type CoreV1ErrorDetail struct {
	Code      string         `json:"code"`
	Message   string         `json:"message"`
	Retryable bool           `json:"retryable"`
	RequestID string         `json:"request_id"`
	Details   map[string]any `json:"details"`
}

type CoreV1ErrorEnvelope struct {
	Error CoreV1ErrorDetail `json:"error"`
}

// Core API v1 entitlement and quota schemas.
type CoreV1QuotaAllowance struct {
	Limit     *int64     `json:"limit,omitempty"`
	Remaining *int64     `json:"remaining,omitempty"`
	Unit      string     `json:"unit"`
	ResetAt   *time.Time `json:"reset_at,omitempty"`
}

type CoreV1TenantEntitlementResponse struct {
	TenantID        string                          `json:"tenant_id"`
	ProductID       *string                         `json:"product_id,omitempty"`
	Status          string                          `json:"status"`
	AllowedActions  []string                        `json:"allowed_actions"`
	Quotas          map[string]CoreV1QuotaAllowance `json:"quotas"`
	ValidUntil      *time.Time                      `json:"valid_until"`
	Source          string                          `json:"source"`
	DecisionVersion int64                           `json:"decision_version"`
	EvaluatedAt     *time.Time                      `json:"evaluated_at,omitempty"`
}

type CoreV1EntitlementCheckRequest struct {
	ProductID         string         `json:"product_id"`
	Action            string         `json:"action"`
	ResourceID        string         `json:"resource_id,omitempty"`
	QuotaKey          string         `json:"quota_key,omitempty"`
	RequestedQuantity *int64         `json:"requested_quantity,omitempty"`
	Context           map[string]any `json:"context,omitempty"`
}

type CoreV1EntitlementCheckResponse struct {
	Allowed         bool                            `json:"allowed"`
	ReasonCode      string                          `json:"reason_code"`
	TenantID        string                          `json:"tenant_id"`
	ProductID       string                          `json:"product_id"`
	Action          string                          `json:"action"`
	Status          string                          `json:"status"`
	AllowedActions  []string                        `json:"allowed_actions"`
	Quotas          map[string]CoreV1QuotaAllowance `json:"quotas"`
	ValidUntil      *time.Time                      `json:"valid_until"`
	Source          string                          `json:"source"`
	DecisionVersion int64                           `json:"decision_version"`
}

type CoreV1EntitlementGrantRequest struct {
	TenantID                   string                          `json:"tenant_id"`
	ProductID                  string                          `json:"product_id"`
	Source                     string                          `json:"source"`
	Status                     string                          `json:"status,omitempty"`
	AllowedActions             []string                        `json:"allowed_actions"`
	Quotas                     map[string]CoreV1QuotaAllowance `json:"quotas,omitempty"`
	ValidUntil                 *time.Time                      `json:"valid_until,omitempty"`
	ExpectedMinDecisionVersion *int64                          `json:"expected_min_decision_version,omitempty"`
	ActorID                    string                          `json:"actor_id"`
	Reason                     string                          `json:"reason"`
	RequestID                  string                          `json:"request_id"`
}

type CoreV1EntitlementRevocationRequest struct {
	TenantID                   string     `json:"tenant_id"`
	ProductID                  string     `json:"product_id"`
	Source                     string     `json:"source"`
	TargetStatus               string     `json:"target_status,omitempty"`
	ExpectedMinDecisionVersion *int64     `json:"expected_min_decision_version,omitempty"`
	EffectiveAt                *time.Time `json:"effective_at,omitempty"`
	ActorID                    string     `json:"actor_id"`
	Reason                     string     `json:"reason"`
	RequestID                  string     `json:"request_id"`
}

type CoreV1EntitlementMutationResponse struct {
	TenantID        string                          `json:"tenant_id"`
	ProductID       string                          `json:"product_id"`
	Status          string                          `json:"status"`
	AllowedActions  []string                        `json:"allowed_actions"`
	Quotas          map[string]CoreV1QuotaAllowance `json:"quotas"`
	ValidUntil      *time.Time                      `json:"valid_until"`
	Source          string                          `json:"source"`
	DecisionVersion int64                           `json:"decision_version"`
	UpdatedAt       time.Time                       `json:"updated_at"`
}

// Core API v1 usage event schemas.
type CoreV1UsageEvent struct {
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

type CoreV1UsageEventBatchRequest struct {
	Events []CoreV1UsageEvent `json:"events"`
}

type CoreV1UsageEventItemResult struct {
	EventID string             `json:"event_id"`
	Status  string             `json:"status"`
	Error   *CoreV1ErrorDetail `json:"error,omitempty"`
}

type CoreV1UsageEventBatchResponse struct {
	AcceptedCount  int                          `json:"accepted_count"`
	DuplicateCount int                          `json:"duplicate_count"`
	RejectedCount  int                          `json:"rejected_count"`
	Results        []CoreV1UsageEventItemResult `json:"results"`
}

// Core API v1 audit event schemas.
type CoreV1AuditEventCreateRequest struct {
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
	Metadata   map[string]any `json:"metadata,omitempty"`
}

type CoreV1AuditEventWriteResponse struct {
	EventID    string    `json:"event_id"`
	TenantID   string    `json:"tenant_id"`
	Status     string    `json:"status"`
	RecordedAt time.Time `json:"recorded_at"`
}

type CoreV1AuditEvent struct {
	EventID    string         `json:"event_id"`
	TenantID   string         `json:"tenant_id"`
	ProductID  string         `json:"product_id"`
	ActorID    string         `json:"actor_id"`
	Source     string         `json:"source"`
	Action     string         `json:"action,omitempty"`
	TargetID   string         `json:"target_id,omitempty"`
	Reason     string         `json:"reason,omitempty"`
	OccurredAt time.Time      `json:"occurred_at"`
	RecordedAt *time.Time     `json:"recorded_at,omitempty"`
	RequestID  string         `json:"request_id"`
	Before     map[string]any `json:"before,omitempty"`
	After      map[string]any `json:"after,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
}

type CoreV1AuditEventListResponse struct {
	Items      []CoreV1AuditEvent `json:"items"`
	NextCursor *string            `json:"next_cursor"`
	HasMore    bool               `json:"has_more"`
}

// ProjectQuotaStateToCoreV1 converts a billing QuotaState into a Core API v1
// entitlement mutation response without fabricating default actions or sources.
func ProjectQuotaStateToCoreV1(q QuotaState) (CoreV1EntitlementMutationResponse, error) {
	tenantID := strings.TrimSpace(q.TenantID)
	if tenantID == "" {
		tenantID = strings.TrimSpace(q.AccountUUID)
	}
	productID := strings.TrimSpace(q.ProductID)
	source := strings.TrimSpace(q.Source)
	if tenantID == "" || productID == "" || source == "" || q.DecisionVersion < 1 {
		return CoreV1EntitlementMutationResponse{}, fmt.Errorf(
			"incomplete Core API v1 projection: tenant_id=%q product_id=%q source=%q decision_version=%d",
			tenantID, productID, source, q.DecisionVersion,
		)
	}

	status := "active"
	actions := slices.Clone(q.AllowedActions)
	if actions == nil {
		actions = []string{}
	}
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

	remaining := max(int64(0), q.RemainingIncludedQuota)
	var validUntil *time.Time
	if q.PeriodEnd != nil {
		t := q.PeriodEnd.UTC()
		validUntil = &t
	}
	return CoreV1EntitlementMutationResponse{
		TenantID:       tenantID,
		ProductID:      productID,
		Status:         status,
		AllowedActions: actions,
		Quotas: map[string]CoreV1QuotaAllowance{
			"traffic": {
				Remaining: &remaining,
				Unit:      "bytes",
				ResetAt:   validUntil,
			},
		},
		ValidUntil:      validUntil,
		Source:          source,
		DecisionVersion: q.DecisionVersion,
		UpdatedAt:       q.EffectiveAt.UTC(),
	}, nil
}
