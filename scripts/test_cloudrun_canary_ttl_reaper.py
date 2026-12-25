#!/usr/bin/env python3
"""Unit tests for scripts/cloudrun-canary-ttl-reaper.py and cloudrun-canary-deploy.sh."""
from __future__ import annotations

import importlib.util
import io
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest import mock

SCRIPTS_DIR = Path(__file__).resolve().parent
REAPER_PATH = SCRIPTS_DIR / "cloudrun-canary-ttl-reaper.py"
DEPLOY_SCRIPT_PATH = SCRIPTS_DIR / "cloudrun-canary-deploy.sh"

SPEC = importlib.util.spec_from_file_location("cloudrun_canary_ttl_reaper", REAPER_PATH)
assert SPEC is not None and SPEC.loader is not None
REAPER = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(REAPER)

CANONICAL_IMAGE_DIGEST = (
    "asia-northeast1-docker.pkg.dev/xworktech/serverless/billing-service"
    "@sha256:" + "a" * 64
)


def _make_service(
    name: str,
    *,
    labels: dict[str, str] | None = None,
    creation_timestamp: str | None = "2026-12-25T00:00:00Z",
) -> dict:
    metadata: dict = {"name": name}
    if labels is not None:
        metadata["labels"] = labels
    if creation_timestamp is not None:
        metadata["creationTimestamp"] = creation_timestamp
    return {"apiVersion": "serving.knative.dev/v1", "kind": "Service", "metadata": metadata}


class CloudRunCanaryTtlReaperTest(unittest.TestCase):
    def setUp(self) -> None:
        # 2026-12-25T02:00:00Z
        self.now_epoch = REAPER.parse_rfc3339_epoch("2026-12-25T02:00:00Z")
        assert self.now_epoch is not None

    def test_parse_rfc3339_handles_z_and_nanoseconds(self) -> None:
        ts = REAPER.parse_rfc3339_epoch("2026-12-25T01:00:00.123456789Z")
        self.assertEqual(ts, self.now_epoch - 3600)
        self.assertIsNone(REAPER.parse_rfc3339_epoch("not-a-timestamp"))
        self.assertIsNone(REAPER.parse_rfc3339_epoch(None))

    def test_parse_ttl_epoch_rejects_invalid_values(self) -> None:
        self.assertEqual(REAPER.parse_ttl_epoch("1766628000"), 1766628000)
        self.assertIsNone(REAPER.parse_ttl_epoch("2026-12-25T02:00:00Z"))
        self.assertIsNone(REAPER.parse_ttl_epoch("-1"))
        self.assertIsNone(REAPER.parse_ttl_epoch("0"))
        self.assertIsNone(REAPER.parse_ttl_epoch(""))
        self.assertIsNone(REAPER.parse_ttl_epoch(True))

    def test_expired_canary_is_candidate_in_dry_run_and_deleted_in_apply(self) -> None:
        svc = _make_service(
            "canary-billing-abcd1234",
            labels={
                "cloud.googleapis.com/location": "asia-northeast1",
                "managed-by": "canary-offloader",
                "ttl-expires-at": str(self.now_epoch),
            },
        )
        dry_deleter = mock.Mock()
        dry_report = REAPER.run_reaper(
            services=[svc],
            project="xworktech",
            region="asia-northeast1",
            now_epoch=self.now_epoch,
            hard_ceiling_minutes=90,
            apply=False,
            deleter=dry_deleter,
        )
        dry_deleter.assert_not_called()
        self.assertEqual(dry_report["mode"], "dry-run")
        self.assertEqual(dry_report["counts"]["candidates"], 1)
        self.assertEqual(dry_report["counts"]["deleted"], 0)
        self.assertEqual(dry_report["decisions"][0]["action"], "would-delete")
        self.assertEqual(dry_report["decisions"][0]["reason"], "ttl-expired")

        apply_deleter = mock.Mock()
        apply_report = REAPER.run_reaper(
            services=[svc],
            project="xworktech",
            region="asia-northeast1",
            now_epoch=self.now_epoch,
            hard_ceiling_minutes=90,
            apply=True,
            deleter=apply_deleter,
        )
        apply_deleter.assert_called_once()
        self.assertEqual(apply_report["mode"], "apply")
        self.assertEqual(apply_report["counts"]["deleted"], 1)
        self.assertEqual(apply_report["decisions"][0]["action"], "deleted")

    def test_active_ttl_is_kept(self) -> None:
        svc = _make_service(
            "canary-billing-active01",
            labels={
                "cloud.googleapis.com/location": "asia-northeast1",
                "managed-by": "canary-offloader",
                "ttl-expires-at": str(self.now_epoch + 60),
            },
        )
        decision = REAPER.evaluate_service(
            svc, now_epoch=self.now_epoch, region="asia-northeast1", hard_ceiling_minutes=90
        )
        self.assertEqual(decision.action, "keep")
        self.assertEqual(decision.reason, "ttl-active")

    def test_missing_or_invalid_ttl_uses_90m_hard_ceiling(self) -> None:
        old_svc = _make_service(
            "canary-billing-old00001",
            labels={
                "managed-by": "canary-offloader",
                "ttl-expires-at": "invalid-epoch",
            },
            # 91 minutes before now_epoch (02:00:00Z -> 00:29:00Z)
            creation_timestamp="2026-12-25T00:29:00Z",
        )
        d_old = REAPER.evaluate_service(
            old_svc, now_epoch=self.now_epoch, region="asia-northeast1", hard_ceiling_minutes=90
        )
        self.assertEqual(d_old.action, "would-delete")
        self.assertEqual(d_old.reason, "missing-or-invalid-ttl-exceeded-hard-ceiling")

        exact_svc = _make_service(
            "canary-billing-exact001",
            labels={"managed-by": "canary-offloader"},
            # Exactly 90 minutes before now_epoch -> NOT strictly past ceiling (< now).
            creation_timestamp="2026-12-25T00:30:00Z",
        )
        d_exact = REAPER.evaluate_service(
            exact_svc, now_epoch=self.now_epoch, region="asia-northeast1", hard_ceiling_minutes=90
        )
        self.assertEqual(d_exact.action, "keep")
        self.assertEqual(d_exact.reason, "missing-or-invalid-ttl-within-hard-ceiling")

        no_time_svc = _make_service(
            "canary-billing-notime01",
            labels={"managed-by": "canary-offloader"},
            creation_timestamp=None,
        )
        d_notime = REAPER.evaluate_service(
            no_time_svc, now_epoch=self.now_epoch, region="asia-northeast1", hard_ceiling_minutes=90
        )
        self.assertEqual(d_notime.action, "keep")
        self.assertEqual(d_notime.reason, "missing-or-invalid-ttl-and-create-time")

    def test_refuses_unlabeled_non_canary_prefix_and_wrong_region(self) -> None:
        cases = [
            (
                _make_service(
                    "canary-billing-nolabel",
                    labels={"ttl-expires-at": str(self.now_epoch - 600)},
                    creation_timestamp="2026-01-01T00:00:00Z",
                ),
                "missing-or-mismatched-managed-by-label",
            ),
            (
                _make_service(
                    "billing-svc-plus",
                    labels={
                        "managed-by": "canary-offloader",
                        "ttl-expires-at": str(self.now_epoch - 600),
                    },
                    creation_timestamp="2026-01-01T00:00:00Z",
                ),
                "missing-canary-prefix",
            ),
            (
                _make_service(
                    "canary-billing-otherreg",
                    labels={
                        "cloud.googleapis.com/location": "us-central1",
                        "managed-by": "canary-offloader",
                        "ttl-expires-at": str(self.now_epoch - 600),
                    },
                ),
                "region-mismatch",
            ),
        ]
        for svc, expected_reason in cases:
            decision = REAPER.evaluate_service(
                svc, now_epoch=self.now_epoch, region="asia-northeast1", hard_ceiling_minutes=90
            )
            self.assertEqual(decision.action, "skip")
            self.assertEqual(decision.reason, expected_reason)

    def test_delete_service_enforces_hard_safety_guard(self) -> None:
        runner = mock.Mock()
        with self.assertRaises(ValueError):
            REAPER.delete_service(
                "billing-svc-plus",
                {"managed-by": "canary-offloader"},
                project="xworktech",
                region="asia-northeast1",
                runner=runner,
            )
        with self.assertRaises(ValueError):
            REAPER.delete_service(
                "canary-billing-1234",
                {"managed-by": "someone-else"},
                project="xworktech",
                region="asia-northeast1",
                runner=runner,
            )
        runner.assert_not_called()

        REAPER.delete_service(
            "canary-billing-1234",
            {"managed-by": "canary-offloader", "cloud.googleapis.com/location": "asia-northeast1"},
            project="xworktech",
            region="asia-northeast1",
            runner=runner,
        )
        runner.assert_called_once_with(
            [
                "gcloud",
                "run",
                "services",
                "delete",
                "canary-billing-1234",
                "--project",
                "xworktech",
                "--region",
                "asia-northeast1",
                "--quiet",
            ],
            check=True,
            capture_output=True,
            text=True,
        )

    def test_cli_fixture_json_defaults_to_dry_run(self) -> None:
        fixture_data = [
            _make_service(
                "canary-billing-exp01",
                labels={
                    "cloud.googleapis.com/location": "asia-northeast1",
                    "managed-by": "canary-offloader",
                    "ttl-expires-at": str(self.now_epoch - 10),
                },
            ),
            _make_service(
                "canary-billing-ok01",
                labels={
                    "cloud.googleapis.com/location": "asia-northeast1",
                    "managed-by": "canary-offloader",
                    "ttl-expires-at": str(self.now_epoch + 900),
                },
            ),
            _make_service(
                "billing-svc-plus",
                labels={"cloud.googleapis.com/location": "asia-northeast1"},
            ),
        ]
        with tempfile.TemporaryDirectory() as tmpdir:
            fixture_path = Path(tmpdir) / "services.json"
            fixture_path.write_text(json.dumps(fixture_data), encoding="utf-8")
            stdout = io.StringIO()
            with mock.patch("sys.stdout", stdout):
                rc = REAPER.main(
                    [
                        "--fixture-json",
                        str(fixture_path),
                        "--now-epoch",
                        str(self.now_epoch),
                        "--output-json",
                    ]
                )
            self.assertEqual(rc, 0)
            report = json.loads(stdout.getvalue())
            self.assertEqual(report["mode"], "dry-run")
            self.assertEqual(
                report["counts"],
                {
                    "scanned": 3,
                    "candidates": 1,
                    "deleted": 0,
                    "kept": 1,
                    "skipped": 1,
                    "errors": 0,
                },
            )


class CloudRunCanaryDeployScriptTest(unittest.TestCase):
    def _run_deploy(self, *args: str) -> subprocess.CompletedProcess[str]:
        return subprocess.run(
            ["bash", str(DEPLOY_SCRIPT_PATH), *args],
            capture_output=True,
            text=True,
        )

    def test_dry_run_renders_mode_a_manifest_and_ttl_labels(self) -> None:
        now = 1766628000
        with tempfile.TemporaryDirectory() as tmpdir:
            out_path = Path(tmpdir) / "canary.yaml"
            proc = self._run_deploy(
                "--dry-run",
                "--short-sha",
                "7D00CDFB",
                "--image",
                CANONICAL_IMAGE_DIGEST,
                "--ttl-minutes",
                "30",
                "--now-epoch",
                str(now),
                "--output-manifest",
                str(out_path),
            )
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)
            manifest = out_path.read_text(encoding="utf-8")
            self.assertIn("name: canary-billing-7d00cdfb", manifest)
            self.assertIn("managed-by: canary-offloader", manifest)
            self.assertIn("canary-mode: mode-a", manifest)
            self.assertIn("ttl-minutes: '30'", manifest)
            self.assertIn(f"ttl-expires-at: '{now + 1800}'", manifest)
            self.assertIn("autoscaling.knative.dev/minScale: '0'", manifest)
            self.assertIn("autoscaling.knative.dev/maxScale: '1'", manifest)
            self.assertIn("name: BILLING_INGEST_MODE\n          value: disabled", manifest)
            self.assertIn("name: DB_MAX_OPEN_CONNS\n          value: '2'", manifest)
            self.assertIn("name: DB_MAX_IDLE_CONNS\n          value: '1'", manifest)
            self.assertIn(CANONICAL_IMAGE_DIGEST, manifest)
            self.assertIn("name: canary-ro-database-url", manifest)

    def test_rejects_invalid_ttl_bounds(self) -> None:
        for bad_ttl in ("14", "61", "0", "-5", "30m"):
            proc = self._run_deploy(
                "--dry-run",
                "--short-sha",
                "abcd1234",
                "--image",
                CANONICAL_IMAGE_DIGEST,
                "--ttl-minutes",
                bad_ttl,
            )
            self.assertNotEqual(proc.returncode, 0, msg=f"expected failure for ttl={bad_ttl}")

    def test_rejects_latest_and_legacy_ar_path(self) -> None:
        bad_images = (
            "asia-northeast1-docker.pkg.dev/xworktech/serverless/billing-service:latest",
            "asia-northeast1-docker.pkg.dev/xworktech/cloud-run-source-deploy/billing-service/preview-billing-svc-plus:sha-12345678",
            "ghcr.io/shipyard-kit/billing-service:sha-12345678",
        )
        for image in bad_images:
            proc = self._run_deploy(
                "--dry-run",
                "--short-sha",
                "abcd1234",
                "--image",
                image,
            )
            self.assertNotEqual(proc.returncode, 0, msg=f"expected failure for image={image}")


if __name__ == "__main__":
    unittest.main()
