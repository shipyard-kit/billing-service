package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"billing-service/internal/model"
)

const DefaultCoreV1AuditLimit = 50

var (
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

// CheckCoreV1DecisionPrecondition rejects stale versioned updates AND
// un-preconditioned overwrites (expectedMin == 0 or omitted) once a decision
// already exists.
func CheckCoreV1DecisionPrecondition(currentVersion int64, expectedMin *int64) error {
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
