#!/usr/bin/env bash
set -euo pipefail

# Companion Mode A ephemeral Cloud Run canary deployer for billing-service.
# Leaves scripts/cloudrun-deploy.sh and prod/preview manifests untouched.
#
# IMPORTANT: Mode A intentionally emits BILLING_INGEST_MODE=disabled to prevent
# background ingestion side effects. NOTE that internal/config/config.go
# currently accepts only "push" or "pull" (lines 175-182); a follow-up Go
# config PR must add "disabled" support before launching live Mode A traffic.

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "${script_dir}/.."

GCP_PROJECT="${GCP_PROJECT:-xworktech}"
GCP_REGION="${GCP_REGION:-asia-northeast1}"
CLOUD_RUN_IMAGE="${CLOUD_RUN_IMAGE:-}"
SHORT_SHA="${SHORT_SHA:-}"
CANARY_TTL_MINUTES="${CANARY_TTL_MINUTES:-30}"
CANARY_DB_SECRET="${CANARY_DB_SECRET:-canary-ro-database-url}"
CANARY_TOKEN_SECRET="${CANARY_TOKEN_SECRET:-internal-service-token}"
CANARY_SERVICE_ACCOUNT="${CANARY_SERVICE_ACCOUNT:-266500572462-compute@developer.gserviceaccount.com}"
NOW_EPOCH="${NOW_EPOCH:-}"
OUTPUT_MANIFEST=""
DRY_RUN=false

usage() {
  cat <<'EOF'
Usage: scripts/cloudrun-canary-deploy.sh [options]

Deploys an ephemeral Mode A Cloud Run canary service (canary-billing-<shortsha>)
with strict resource, DB pool, and 15-60m TTL labels.

Options:
  --project <id>            GCP project (default: env GCP_PROJECT or xworktech)
  --region <region>         Cloud Run region (default: env GCP_REGION or asia-northeast1)
  --image <ref>             Canonical immutable Artifact Registry image ref (required; no :latest)
  --short-sha <sha>         Lowercase alphanumeric commit short SHA (4-12 chars; default: git HEAD)
  --ttl-minutes <15-60>     TTL in minutes, integer 15..60 (default: 30)
  --db-secret <name>        Secret Manager name for DATABASE_URL (default: canary-ro-database-url)
  --token-secret <name>     Secret Manager name for INTERNAL_SERVICE_TOKEN (default: internal-service-token)
  --service-account <email> Runtime service account email
  --now-epoch <epoch>       Override current Unix epoch seconds (for deterministic testing)
  --output-manifest <path>  Write rendered Knative YAML manifest to this path
  --dry-run                 Validate inputs, print rendered manifest and gcloud command, do not deploy
  -h, --help                Show this help
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --project) GCP_PROJECT="${2:?missing value for --project}"; shift 2 ;;
    --region) GCP_REGION="${2:?missing value for --region}"; shift 2 ;;
    --image) CLOUD_RUN_IMAGE="${2:?missing value for --image}"; shift 2 ;;
    --short-sha) SHORT_SHA="${2:?missing value for --short-sha}"; shift 2 ;;
    --ttl-minutes) CANARY_TTL_MINUTES="${2:?missing value for --ttl-minutes}"; shift 2 ;;
    --db-secret) CANARY_DB_SECRET="${2:?missing value for --db-secret}"; shift 2 ;;
    --token-secret) CANARY_TOKEN_SECRET="${2:?missing value for --token-secret}"; shift 2 ;;
    --service-account) CANARY_SERVICE_ACCOUNT="${2:?missing value for --service-account}"; shift 2 ;;
    --now-epoch) NOW_EPOCH="${2:?missing value for --now-epoch}"; shift 2 ;;
    --output-manifest) OUTPUT_MANIFEST="${2:?missing value for --output-manifest}"; shift 2 ;;
    --dry-run) DRY_RUN=true; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "error: unknown option: $1" >&2; usage >&2; exit 2 ;;
  esac
done

# Validate TTL bounds strictly (15-60 minutes inclusive).
if [[ ! "${CANARY_TTL_MINUTES}" =~ ^[0-9]+$ ]]; then
  echo "error: --ttl-minutes must be an integer between 15 and 60, got '${CANARY_TTL_MINUTES}'" >&2
  exit 2
fi
ttl_int=$((10#${CANARY_TTL_MINUTES}))
if (( ttl_int < 15 || ttl_int > 60 )); then
  echo "error: --ttl-minutes must be between 15 and 60, got '${CANARY_TTL_MINUTES}'" >&2
  exit 2
fi

# Resolve and validate short SHA (DNS-1035 safe lowercase alphanumeric).
if [[ -z "${SHORT_SHA}" ]]; then
  SHORT_SHA="$(git rev-parse --short=8 HEAD 2>/dev/null || true)"
fi
SHORT_SHA="$(printf '%s' "${SHORT_SHA}" | tr '[:upper:]' '[:lower:]')"
if [[ ! "${SHORT_SHA}" =~ ^[a-z0-9]{4,12}$ ]]; then
  echo "error: --short-sha must be 4-12 lowercase alphanumeric chars, got '${SHORT_SHA}'" >&2
  exit 2
fi

# Validate canonical Artifact Registry path and forbid :latest or untagged refs.
if [[ -z "${CLOUD_RUN_IMAGE}" ]]; then
  echo "error: --image (or CLOUD_RUN_IMAGE) is required" >&2
  exit 2
fi
if [[ "${CLOUD_RUN_IMAGE}" == *"cloud-run-source-deploy"* ]]; then
  echo "error: legacy Artifact Registry path 'cloud-run-source-deploy' is forbidden; use '${GCP_REGION}-docker.pkg.dev/${GCP_PROJECT}/serverless/billing-service'" >&2
  exit 2
fi
canonical_repo="${GCP_REGION}-docker.pkg.dev/${GCP_PROJECT}/serverless/billing-service"
if [[ "${CLOUD_RUN_IMAGE}" != "${canonical_repo}@"* && "${CLOUD_RUN_IMAGE}" != "${canonical_repo}:"* ]]; then
  echo "error: image must reside under canonical repo '${canonical_repo}', got '${CLOUD_RUN_IMAGE}'" >&2
  exit 2
fi
if [[ "${CLOUD_RUN_IMAGE}" == *":latest" ]]; then
  echo "error: ':latest' image tag is forbidden for Mode A canary deploys; pass an immutable sha-* tag or @sha256: digest" >&2
  exit 2
fi
if [[ "${CLOUD_RUN_IMAGE}" == "${canonical_repo}@"* ]]; then
  digest_part="${CLOUD_RUN_IMAGE#${canonical_repo}@}"
  if [[ ! "${digest_part}" =~ ^sha256:[0-9a-f]{64}$ ]]; then
    echo "error: invalid sha256 digest in image '${CLOUD_RUN_IMAGE}'" >&2
    exit 2
  fi
elif [[ "${CLOUD_RUN_IMAGE}" == "${canonical_repo}:"* ]]; then
  tag_part="${CLOUD_RUN_IMAGE#${canonical_repo}:}"
  if [[ -z "${tag_part}" || "${tag_part}" == "latest" ]]; then
    echo "error: immutable non-latest image tag is required, got '${CLOUD_RUN_IMAGE}'" >&2
    exit 2
  fi
fi

# Compute Unix epoch TTL timestamp (GCP labels disallow ':').
if [[ -z "${NOW_EPOCH}" ]]; then
  NOW_EPOCH="$(date -u +%s)"
fi
if [[ ! "${NOW_EPOCH}" =~ ^[0-9]+$ ]]; then
  echo "error: --now-epoch must be a Unix epoch integer, got '${NOW_EPOCH}'" >&2
  exit 2
fi
ttl_expires_at=$(( NOW_EPOCH + ttl_int * 60 ))

service_name="canary-billing-${SHORT_SHA}"

rendered_manifest="$(mktemp)"
trap 'rm -f "${rendered_manifest}"' EXIT

cat > "${rendered_manifest}" <<EOF
apiVersion: serving.knative.dev/v1
kind: Service
metadata:
  name: ${service_name}
  labels:
    cloud.googleapis.com/location: ${GCP_REGION}
    managed-by: canary-offloader
    service-name: billing
    release-sha: ${SHORT_SHA}
    canary-mode: mode-a
    ttl-minutes: '${ttl_int}'
    ttl-expires-at: '${ttl_expires_at}'
  annotations:
    run.googleapis.com/launch-stage: BETA
    run.googleapis.com/ingress: all
spec:
  template:
    metadata:
      annotations:
        run.googleapis.com/startup-cpu-boost: 'true'
        autoscaling.knative.dev/minScale: '0'
        autoscaling.knative.dev/maxScale: '1'
    spec:
      containerConcurrency: 80
      timeoutSeconds: 300
      serviceAccountName: ${CANARY_SERVICE_ACCOUNT}
      containers:
      - name: billing-api
        image: ${CLOUD_RUN_IMAGE}
        ports:
        - name: http1
          containerPort: 8080
        env:
        # NOTE: internal/config/config.go currently rejects values other than push|pull;
        # follow-up Go PR required before live Mode A startup.
        - name: BILLING_INGEST_MODE
          value: disabled
        - name: DB_MAX_OPEN_CONNS
          value: '2'
        - name: DB_MAX_IDLE_CONNS
          value: '1'
        - name: IMAGE
          value: ${CLOUD_RUN_IMAGE}
        - name: DATABASE_URL
          valueFrom:
            secretKeyRef:
              name: ${CANARY_DB_SECRET}
              key: latest
        - name: INTERNAL_SERVICE_TOKEN
          valueFrom:
            secretKeyRef:
              name: ${CANARY_TOKEN_SECRET}
              key: latest
        resources:
          limits:
            cpu: 1000m
            memory: 512Mi
        startupProbe:
          timeoutSeconds: 10
          periodSeconds: 10
          failureThreshold: 30
          tcpSocket:
            port: 8080
EOF

if [[ -n "${OUTPUT_MANIFEST}" ]]; then
  cp "${rendered_manifest}" "${OUTPUT_MANIFEST}"
fi

if [[ "${DRY_RUN}" == "true" ]]; then
  echo "# [DRY-RUN] service=${service_name} project=${GCP_PROJECT} region=${GCP_REGION} ttl-minutes=${ttl_int} ttl-expires-at=${ttl_expires_at}"
  cat "${rendered_manifest}"
  echo "# [DRY-RUN] would run: gcloud run services replace ${OUTPUT_MANIFEST:-<rendered-manifest>} --project ${GCP_PROJECT} --region ${GCP_REGION}"
  exit 0
fi

command -v gcloud >/dev/null 2>&1 || {
  echo "error: gcloud is required for Cloud Run deployments" >&2
  exit 1
}

gcloud run services replace "${rendered_manifest}" \
  --project "${GCP_PROJECT}" \
  --region "${GCP_REGION}"
