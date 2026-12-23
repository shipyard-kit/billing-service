-- Core API v1 target single-writer tables owned by shipyard-kit/billing-service.
-- Additive versioned migration; does not modify existing accounting or FinOps tables.
-- No business seeds and no destructive statements.

CREATE TABLE public.core_v1_entitlements (
  tenant_id TEXT NOT NULL,
  product_id TEXT NOT NULL,
  status TEXT NOT NULL CHECK (status IN ('active', 'trialing', 'grace', 'paused', 'suspended', 'revoked', 'inactive')),
  allowed_actions JSONB NOT NULL DEFAULT '[]'::jsonb,
  quotas JSONB NOT NULL DEFAULT '{}'::jsonb,
  valid_until TIMESTAMPTZ NULL,
  source TEXT NOT NULL CHECK (source IN ('subscription', 'trial', 'whitelist', 'admin_grant', 'self_hosted', 'system')),
  decision_version BIGINT NOT NULL CHECK (decision_version >= 1),
  actor_id TEXT NOT NULL DEFAULT '',
  reason TEXT NOT NULL DEFAULT '',
  request_id TEXT NOT NULL DEFAULT '',
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, product_id)
);

CREATE INDEX idx_core_v1_entitlements_tenant_updated
  ON public.core_v1_entitlements (tenant_id, updated_at DESC);

CREATE TABLE public.core_v1_idempotency_keys (
  tenant_id TEXT NOT NULL,
  operation TEXT NOT NULL,
  idempotency_key TEXT NOT NULL,
  payload_digest TEXT NOT NULL,
  status_code INTEGER NOT NULL,
  response_body JSONB NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, operation, idempotency_key)
);

CREATE TABLE public.core_v1_usage_events (
  tenant_id TEXT NOT NULL,
  product_id TEXT NOT NULL,
  event_id TEXT NOT NULL,
  actor_id TEXT NOT NULL,
  source TEXT NOT NULL,
  unit TEXT NOT NULL,
  quantity DOUBLE PRECISION NOT NULL CHECK (quantity >= 0),
  occurred_at TIMESTAMPTZ NOT NULL,
  request_id TEXT NOT NULL,
  dimensions JSONB NOT NULL DEFAULT '{}'::jsonb,
  recorded_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, product_id, event_id)
);

CREATE INDEX idx_core_v1_usage_events_tenant_product_time
  ON public.core_v1_usage_events (tenant_id, product_id, occurred_at DESC);

CREATE TABLE public.core_v1_audit_events (
  tenant_id TEXT NOT NULL,
  event_id TEXT NOT NULL,
  product_id TEXT NOT NULL,
  actor_id TEXT NOT NULL,
  source TEXT NOT NULL,
  action TEXT NOT NULL DEFAULT '',
  target_id TEXT NOT NULL DEFAULT '',
  reason TEXT NOT NULL DEFAULT '',
  occurred_at TIMESTAMPTZ NOT NULL,
  recorded_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  request_id TEXT NOT NULL,
  before_state JSONB NULL,
  after_state JSONB NULL,
  metadata JSONB NOT NULL DEFAULT '{}'::jsonb,
  PRIMARY KEY (tenant_id, event_id)
);

CREATE INDEX idx_core_v1_audit_events_tenant_cursor
  ON public.core_v1_audit_events (tenant_id, occurred_at DESC, event_id DESC);

CREATE INDEX idx_core_v1_audit_events_tenant_product_time
  ON public.core_v1_audit_events (tenant_id, product_id, occurred_at DESC);
