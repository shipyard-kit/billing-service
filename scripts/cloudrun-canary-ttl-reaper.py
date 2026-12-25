#!/usr/bin/env python3
"""Fail-safe TTL reaper for ephemeral Cloud Run canary services (pure stdlib).

Scans Cloud Run services in the target region (default: asia-northeast1) and
deletes ONLY services that satisfy ALL safety guards:
  1. metadata.labels["managed-by"] == "canary-offloader"
  2. metadata.name starts with "canary-"
  3. If metadata.labels["cloud.googleapis.com/location"] is present, it matches --region
  4. Either:
       - labels["ttl-expires-at"] is a valid positive Unix epoch integer and
         now_epoch >= ttl-expires-at
       - OR labels["ttl-expires-at"] is missing/invalid AND creation timestamp
         + hard ceiling (default 90m) < now_epoch

Defaults strictly to --dry-run. Explicit --apply is required to invoke
`gcloud run services delete`.
"""
from __future__ import annotations

import argparse
from dataclasses import asdict, dataclass
from datetime import datetime, timezone
import json
from pathlib import Path
import re
import subprocess
import sys
import time
from typing import Any, Callable, Optional, Sequence

DEFAULT_PROJECT = "xworktech"
DEFAULT_REGION = "asia-northeast1"
DEFAULT_HARD_CEILING_MINUTES = 90

# Hard non-overridable safety invariants.
REQUIRED_MANAGED_BY_KEY = "managed-by"
REQUIRED_MANAGED_BY_VALUE = "canary-offloader"
REQUIRED_SERVICE_PREFIX = "canary-"
LOCATION_LABEL_KEY = "cloud.googleapis.com/location"
TTL_EXPIRES_AT_LABEL_KEY = "ttl-expires-at"

_DIGITS_RE = re.compile(r"^[0-9]+$")
_ISO_FRAC_RE = re.compile(r"(\.[0-9]+)")


@dataclass(frozen=True)
class ServiceDecision:
    name: str
    action: str  # "skip" | "keep" | "would-delete" | "deleted" | "error"
    reason: str
    managed_by: Optional[str] = None
    ttl_expires_at: Optional[str] = None
    create_time_epoch: Optional[int] = None
    error: Optional[str] = None


def parse_rfc3339_epoch(raw: Any) -> Optional[int]:
    """Parse an RFC3339/ISO-8601 timestamp into Unix epoch seconds (Python 3.9+ safe)."""
    if not isinstance(raw, str):
        return None
    text = raw.strip()
    if not text:
        return None
    if text.endswith(("Z", "z")):
        text = text[:-1] + "+00:00"
    # Python < 3.11 datetime.fromisoformat rejects nanosecond precision (>6 digits).
    match = _ISO_FRAC_RE.search(text)
    if match:
        frac = match.group(1)
        if len(frac) > 7:
            text = text[: match.start(1)] + frac[:7] + text[match.end(1) :]
    try:
        dt = datetime.fromisoformat(text)
    except ValueError:
        return None
    if dt.tzinfo is None:
        dt = dt.replace(tzinfo=timezone.utc)
    return int(dt.astimezone(timezone.utc).timestamp())


def parse_ttl_epoch(raw: Any) -> Optional[int]:
    """Parse ttl-expires-at label strictly as a positive Unix epoch integer string."""
    if raw is None:
        return None
    if isinstance(raw, bool):
        return None
    text = str(raw).strip()
    if not _DIGITS_RE.match(text):
        return None
    value = int(text)
    if value <= 0:
        return None
    return value


def extract_service_fields(service: dict[str, Any]) -> tuple[str, dict[str, Any], Optional[str]]:
    """Extract (name, labels, raw_create_time) from a Cloud Run service object."""
    metadata = service.get("metadata")
    if not isinstance(metadata, dict):
        metadata = {}
    name = metadata.get("name")
    if not isinstance(name, str) or not name.strip():
        raw_name = service.get("name")
        if isinstance(raw_name, str) and raw_name.strip():
            # Handle v2 resource name form projects/.../locations/.../services/<id>.
            name = raw_name.strip().rsplit("/", 1)[-1]
        else:
            name = ""
    else:
        name = name.strip()

    labels = metadata.get("labels")
    if not isinstance(labels, dict):
        alt_labels = service.get("labels")
        labels = alt_labels if isinstance(alt_labels, dict) else {}

    raw_create_time = metadata.get("creationTimestamp") or service.get("createTime")
    if raw_create_time is not None and not isinstance(raw_create_time, str):
        raw_create_time = None
    return name, labels, raw_create_time


def is_safe_to_delete_target(name: str, labels: dict[str, Any], region: str) -> tuple[bool, str]:
    """Verify hard non-overridable safety guards before any deletion."""
    managed_by = labels.get(REQUIRED_MANAGED_BY_KEY)
    if managed_by != REQUIRED_MANAGED_BY_VALUE:
        return False, "missing-or-mismatched-managed-by-label"
    if not name.startswith(REQUIRED_SERVICE_PREFIX):
        return False, "missing-canary-prefix"
    location = labels.get(LOCATION_LABEL_KEY)
    if isinstance(location, str) and location.strip() and location.strip() != region:
        return False, "region-mismatch"
    return True, "ok"


def evaluate_service(
    service: dict[str, Any],
    *,
    now_epoch: int,
    region: str,
    hard_ceiling_minutes: int,
) -> ServiceDecision:
    """Evaluate one Cloud Run service object and return its reaping decision."""
    if not isinstance(service, dict):
        return ServiceDecision(name="", action="skip", reason="invalid-service-object")

    name, labels, raw_create_time = extract_service_fields(service)
    managed_by_raw = labels.get(REQUIRED_MANAGED_BY_KEY)
    managed_by = str(managed_by_raw) if managed_by_raw is not None else None
    ttl_raw = labels.get(TTL_EXPIRES_AT_LABEL_KEY)
    ttl_str = str(ttl_raw) if ttl_raw is not None else None
    create_epoch = parse_rfc3339_epoch(raw_create_time)

    safe, guard_reason = is_safe_to_delete_target(name, labels, region)
    if not safe:
        return ServiceDecision(
            name=name,
            action="skip",
            reason=guard_reason,
            managed_by=managed_by,
            ttl_expires_at=ttl_str,
            create_time_epoch=create_epoch,
        )

    ttl_epoch = parse_ttl_epoch(ttl_raw)
    if ttl_epoch is not None:
        if now_epoch >= ttl_epoch:
            return ServiceDecision(
                name=name,
                action="would-delete",
                reason="ttl-expired",
                managed_by=managed_by,
                ttl_expires_at=ttl_str,
                create_time_epoch=create_epoch,
            )
        return ServiceDecision(
            name=name,
            action="keep",
            reason="ttl-active",
            managed_by=managed_by,
            ttl_expires_at=ttl_str,
            create_time_epoch=create_epoch,
        )

    # Missing or invalid ttl-expires-at: fall back to createTime + hard ceiling.
    if create_epoch is None:
        return ServiceDecision(
            name=name,
            action="keep",
            reason="missing-or-invalid-ttl-and-create-time",
            managed_by=managed_by,
            ttl_expires_at=ttl_str,
            create_time_epoch=None,
        )

    ceiling_seconds = hard_ceiling_minutes * 60
    if create_epoch + ceiling_seconds < now_epoch:
        return ServiceDecision(
            name=name,
            action="would-delete",
            reason="missing-or-invalid-ttl-exceeded-hard-ceiling",
            managed_by=managed_by,
            ttl_expires_at=ttl_str,
            create_time_epoch=create_epoch,
        )
    return ServiceDecision(
        name=name,
        action="keep",
        reason="missing-or-invalid-ttl-within-hard-ceiling",
        managed_by=managed_by,
        ttl_expires_at=ttl_str,
        create_time_epoch=create_epoch,
    )


def load_services_from_payload(payload: Any) -> list[dict[str, Any]]:
    """Accept either a JSON list (gcloud --format=json) or {'items': [...]} envelope."""
    if isinstance(payload, list):
        return payload
    if isinstance(payload, dict) and isinstance(payload.get("items"), list):
        return payload["items"]
    raise ValueError("Cloud Run service list JSON must be a list or an object containing an 'items' list")


def list_services(project: str, region: str, fixture_json: Optional[Path]) -> list[dict[str, Any]]:
    if fixture_json is not None:
        data = json.loads(fixture_json.read_text(encoding="utf-8"))
        return load_services_from_payload(data)

    cmd = [
        "gcloud",
        "run",
        "services",
        "list",
        "--project",
        project,
        "--region",
        region,
        "--format=json",
    ]
    proc = subprocess.run(cmd, check=True, capture_output=True, text=True)
    data = json.loads(proc.stdout or "[]")
    return load_services_from_payload(data)


def delete_service(
    name: str,
    labels: dict[str, Any],
    *,
    project: str,
    region: str,
    runner: Callable[..., subprocess.CompletedProcess[str]] = subprocess.run,
) -> None:
    """Delete one Cloud Run service after re-checking non-overridable safety guards."""
    safe, reason = is_safe_to_delete_target(name, labels, region)
    if not safe:
        raise ValueError(f"Refusing to delete unsafe target {name!r}: {reason}")
    cmd = [
        "gcloud",
        "run",
        "services",
        "delete",
        name,
        "--project",
        project,
        "--region",
        region,
        "--quiet",
    ]
    runner(cmd, check=True, capture_output=True, text=True)


def run_reaper(
    *,
    services: list[dict[str, Any]],
    project: str,
    region: str,
    now_epoch: int,
    hard_ceiling_minutes: int,
    apply: bool,
    deleter: Callable[..., None] = delete_service,
) -> dict[str, Any]:
    """Evaluate all services and optionally delete expired canary instances."""
    decisions: list[ServiceDecision] = []
    errors = 0
    deleted = 0
    candidates = 0
    skipped = 0
    kept = 0

    for svc in services:
        decision = evaluate_service(
            svc,
            now_epoch=now_epoch,
            region=region,
            hard_ceiling_minutes=hard_ceiling_minutes,
        )
        if decision.action == "would-delete":
            candidates += 1
            if apply:
                name, labels, _ = extract_service_fields(svc)
                try:
                    deleter(name, labels, project=project, region=region)
                except (subprocess.CalledProcessError, ValueError, OSError) as exc:
                    errors += 1
                    err_msg = str(exc)
                    if isinstance(exc, subprocess.CalledProcessError) and exc.stderr:
                        err_msg = exc.stderr.strip() or err_msg
                    decision = ServiceDecision(
                        name=decision.name,
                        action="error",
                        reason=decision.reason,
                        managed_by=decision.managed_by,
                        ttl_expires_at=decision.ttl_expires_at,
                        create_time_epoch=decision.create_time_epoch,
                        error=err_msg,
                    )
                else:
                    deleted += 1
                    decision = ServiceDecision(
                        name=decision.name,
                        action="deleted",
                        reason=decision.reason,
                        managed_by=decision.managed_by,
                        ttl_expires_at=decision.ttl_expires_at,
                        create_time_epoch=decision.create_time_epoch,
                    )
        elif decision.action == "skip":
            skipped += 1
        elif decision.action == "keep":
            kept += 1
        decisions.append(decision)

    return {
        "mode": "apply" if apply else "dry-run",
        "project": project,
        "region": region,
        "now_epoch": now_epoch,
        "hard_ceiling_minutes": hard_ceiling_minutes,
        "counts": {
            "scanned": len(services),
            "candidates": candidates,
            "deleted": deleted,
            "kept": kept,
            "skipped": skipped,
            "errors": errors,
        },
        "decisions": [asdict(d) for d in decisions],
    }


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description="Fail-safe TTL reaper for ephemeral Cloud Run canary services (default: --dry-run).",
    )
    parser.add_argument("--project", default=DEFAULT_PROJECT, help=f"GCP project (default: {DEFAULT_PROJECT})")
    parser.add_argument("--region", default=DEFAULT_REGION, help=f"Cloud Run region (default: {DEFAULT_REGION})")
    parser.add_argument(
        "--hard-ceiling-minutes",
        type=int,
        default=DEFAULT_HARD_CEILING_MINUTES,
        help=f"Fallback max age when ttl-expires-at is missing/invalid (default: {DEFAULT_HARD_CEILING_MINUTES})",
    )
    parser.add_argument(
        "--fixture-json",
        type=Path,
        default=None,
        help="Read Cloud Run service list JSON from a local file instead of calling gcloud.",
    )
    parser.add_argument(
        "--now-epoch",
        type=int,
        default=None,
        help="Override current Unix epoch seconds (for deterministic testing).",
    )
    mode_group = parser.add_mutually_exclusive_group()
    mode_group.add_argument(
        "--dry-run",
        action="store_true",
        default=True,
        help="Report what would be deleted without deleting anything (default).",
    )
    mode_group.add_argument(
        "--apply",
        action="store_true",
        default=False,
        help="Actually execute `gcloud run services delete` for eligible canary services.",
    )
    parser.add_argument(
        "--output-json",
        action="store_true",
        default=False,
        help="Print structured JSON summary to stdout.",
    )
    return parser


def format_human_report(report: dict[str, Any]) -> str:
    mode_tag = "APPLY" if report["mode"] == "apply" else "DRY-RUN"
    lines = [
        f"[{mode_tag}] project={report['project']} region={report['region']} "
        f"now_epoch={report['now_epoch']} hard_ceiling_minutes={report['hard_ceiling_minutes']}",
    ]
    for item in report["decisions"]:
        name = item["name"] or "<unnamed>"
        line = f"  - {item['action']}: {name} (reason={item['reason']}"
        if item.get("ttl_expires_at") is not None:
            line += f", ttl-expires-at={item['ttl_expires_at']}"
        if item.get("error"):
            line += f", error={item['error']}"
        line += ")"
        lines.append(line)
    counts = report["counts"]
    lines.append(
        f"[{mode_tag}] summary: scanned={counts['scanned']} candidates={counts['candidates']} "
        f"deleted={counts['deleted']} kept={counts['kept']} skipped={counts['skipped']} errors={counts['errors']}"
    )
    return "\n".join(lines)


def main(argv: Optional[Sequence[str]] = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)

    if args.hard_ceiling_minutes <= 0:
        print("error: --hard-ceiling-minutes must be a positive integer", file=sys.stderr)
        return 2

    now_epoch = int(time.time()) if args.now_epoch is None else args.now_epoch
    apply = bool(args.apply)

    try:
        services = list_services(args.project, args.region, args.fixture_json)
    except (OSError, json.JSONDecodeError, ValueError, subprocess.CalledProcessError) as exc:
        print(f"error: failed to list Cloud Run services: {exc}", file=sys.stderr)
        return 1

    report = run_reaper(
        services=services,
        project=args.project,
        region=args.region,
        now_epoch=now_epoch,
        hard_ceiling_minutes=args.hard_ceiling_minutes,
        apply=apply,
    )

    if args.output_json:
        print(json.dumps(report, indent=2))
    else:
        print(format_human_report(report))

    return 1 if report["counts"]["errors"] > 0 else 0


if __name__ == "__main__":
    raise SystemExit(main())
