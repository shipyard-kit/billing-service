#!/usr/bin/env python3
"""Unit tests for scripts/verify-core-v1-schema.py (pure stdlib unittest)."""
from __future__ import annotations

import hashlib
import importlib.util
import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest import mock

SCRIPT_PATH = Path(__file__).resolve().parent / "verify-core-v1-schema.py"
SPEC = importlib.util.spec_from_file_location("verify_core_v1_schema", SCRIPT_PATH)
assert SPEC is not None and SPEC.loader is not None
MOD = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(MOD)


def _write_fixture(tmpdir: Path, sql_text: str, manifest_override: dict | None = None) -> tuple[Path, Path]:
    mig_path = tmpdir / "2026122301_core_v1_tables.up.sql"
    mig_path.write_text(sql_text, encoding="utf-8")
    manifest = MOD.build_manifest_dict(mig_path)
    if manifest_override:
        manifest.update(manifest_override)
    man_path = tmpdir / "core-v1.manifest.json"
    man_path.write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
    return man_path, mig_path


class VerifyCoreV1SchemaTest(unittest.TestCase):
    def setUp(self) -> None:
        self.repo_sql = MOD.DEFAULT_MIGRATION_PATH.read_text(encoding="utf-8")

    def test_real_repo_manifest_and_sql_only_pass(self) -> None:
        buf = io.StringIO()
        with mock.patch("sys.stdout", buf):
            rc = MOD.main(["--sql-only"])
        self.assertEqual(rc, 0)
        report = json.loads(buf.getvalue())
        self.assertEqual(report["kind"], "sql_only_preflight")
        self.assertEqual(report["status"], "pass")
        self.assertEqual(report["expected_tables"], MOD.EXPECTED_TABLES)
        self.assertEqual(report["expected_indexes"], list(MOD.EXPECTED_INDEXES.keys()))
        self.assertTrue(report["additive_only"])
        self.assertTrue(report["single_transaction_safe"])
        self.assertTrue(report["no_business_seeds"])
        self.assertFalse(report["live_db_checked"])
        self.assertFalse(report["ready_to_enable_flag"])
        self.assertEqual(
            report["migration_sha256"],
            hashlib.sha256(MOD.DEFAULT_MIGRATION_PATH.read_bytes()).hexdigest(),
        )

    def test_checksum_mismatch_rejected(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            man, mig = _write_fixture(Path(tmp), self.repo_sql, {"migration_sha256": "0" * 64})
            with self.assertRaisesRegex(ValueError, "SHA-256"):
                MOD.validate_sql_contract(man, mig)

    def test_manifest_table_tamper_rejected(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            man, mig = _write_fixture(Path(tmp), self.repo_sql, {"business_tables": ["core_v1_entitlements"]})
            with self.assertRaisesRegex(ValueError, "exact 4 Core v1 tables"):
                MOD.validate_sql_contract(man, mig)

    def test_manifest_cutover_approved_rejected(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            man, mig = _write_fixture(Path(tmp), self.repo_sql, {"database_cutover_approved": True})
            with self.assertRaisesRegex(ValueError, "database_cutover_approved"):
                MOD.validate_sql_contract(man, mig)

    def test_forbidden_statements_rejected(self) -> None:
        cases = [
            ("DROP TABLE public.core_v1_entitlements;", "DROP"),
            ("TRUNCATE public.core_v1_usage_events;", "TRUNCATE"),
            ("DELETE FROM public.core_v1_audit_events;", "DELETE"),
            ("INSERT INTO public.core_v1_usage_events VALUES ();", "INSERT"),
            ("CREATE INDEX CONCURRENTLY idx_x ON public.core_v1_entitlements (tenant_id);", "CONCURRENTLY"),
            ("ALTER TABLE public.core_v1_entitlements ADD COLUMN x TEXT;", "ALTER"),
            ("GRANT SELECT ON public.core_v1_entitlements TO operator;", "GRANT"),
            ("\\i other.sql", "meta-commands"),
            ("DO $$ BEGIN NULL; END $$;", "Dollar-quoted"),
        ]
        for snippet, expected in cases:
            with self.subTest(snippet=snippet):
                with tempfile.TemporaryDirectory() as tmp:
                    man, mig = _write_fixture(Path(tmp), self.repo_sql + "\n" + snippet + "\n")
                    with self.assertRaisesRegex(ValueError, expected):
                        MOD.validate_sql_contract(man, mig)

    def test_comments_and_string_literals_do_not_false_positive(self) -> None:
        extra = (
            "-- DROP TABLE TRUNCATE DELETE INSERT CONCURRENTLY\n"
            "/* nested /* DROP */ comment */\n"
        )
        with tempfile.TemporaryDirectory() as tmp:
            man, mig = _write_fixture(Path(tmp), extra + self.repo_sql)
            _, report = MOD.validate_sql_contract(man, mig)
            self.assertEqual(report["status"], "pass")

    def test_unterminated_comment_and_string_fail_closed(self) -> None:
        with self.assertRaisesRegex(ValueError, "block comment"):
            MOD.strip_sql_comments_and_literals("/* unclosed")
        with self.assertRaisesRegex(ValueError, "string literal"):
            MOD.strip_sql_comments_and_literals("SELECT 'unclosed")
        with self.assertRaisesRegex(ValueError, "escape string"):
            MOD.strip_sql_comments_and_literals("SELECT E'unclosed\\'")

    def test_if_not_exists_rejected(self) -> None:
        sql = self.repo_sql.replace("CREATE TABLE public.core_v1_entitlements", "CREATE TABLE IF NOT EXISTS public.core_v1_entitlements", 1)
        with tempfile.TemporaryDirectory() as tmp:
            man, mig = _write_fixture(Path(tmp), sql)
            with self.assertRaisesRegex(ValueError, "IF NOT EXISTS"):
                MOD.validate_sql_contract(man, mig)

    def test_parse_dsn_uri_and_key_value_keep_password_in_env(self) -> None:
        env = MOD.parse_dsn_to_pg_env("postgresql://auditor:s%40cret@db.internal:5432/account?sslmode=require&connect_timeout=5")
        self.assertEqual(env["PGHOST"], "db.internal")
        self.assertEqual(env["PGPORT"], "5432")
        self.assertEqual(env["PGDATABASE"], "account")
        self.assertEqual(env["PGUSER"], "auditor")
        self.assertEqual(env["PGPASSWORD"], "s@cret")
        self.assertEqual(env["PGSSLMODE"], "require")
        self.assertEqual(env["PGCONNECT_TIMEOUT"], "5")

        kv_env = MOD.parse_dsn_to_pg_env("host=127.0.0.1 port=5432 dbname=account user=auditor sslmode=disable")
        self.assertEqual(kv_env["PGHOST"], "127.0.0.1")
        self.assertEqual(kv_env["PGDATABASE"], "account")
        self.assertEqual(kv_env["PGSSLMODE"], "disable")

        with self.assertRaises(ValueError):
            MOD.parse_dsn_to_pg_env("postgresql://db.internal/")

    def test_run_readonly_psql_sets_readonly_pgoptions_and_hides_dsn(self) -> None:
        seen = {}

        def fake_run(cmd, env, text, capture_output, timeout):
            seen["cmd"] = cmd
            seen["pgoptions"] = env.get("PGOPTIONS", "")
            seen["pgpassword"] = env.get("PGPASSWORD", "")
            return mock.Mock(returncode=0, stdout="on\n", stderr="")

        with mock.patch.object(MOD.subprocess, "run", side_effect=fake_run):
            out = MOD.run_readonly_psql(
                "psql",
                {"PGHOST": "db.internal", "PGDATABASE": "account", "PGPASSWORD": "secret-value"},
                "SHOW transaction_read_only;",
            )
        self.assertEqual(out, "on")
        self.assertIn("default_transaction_read_only=on", seen["pgoptions"])
        self.assertNotIn("secret-value", " ".join(seen["cmd"]))
        self.assertEqual(seen["pgpassword"], "secret-value")

    def test_live_preflight_missing_tables_returns_exit_2_and_reports_accounts_divergence(self) -> None:
        _, base = MOD.validate_sql_contract()

        def fake_psql(_bin, _env, query):
            if query == "SHOW transaction_read_only;":
                return "on"
            if query == "SHOW server_version_num;":
                return "180007"
            if query == "SELECT current_user;":
                return "auditor"
            if "core_entitlement_decisions" in query:
                return "core_entitlement_decisions\ncore_idempotency_keys\ncore_usage_events"
            if "FROM pg_tables" in query:
                return ""
            if "FROM pg_roles" in query:
                return "operator"
            raise AssertionError(f"Unexpected query: {query}")

        with mock.patch.object(MOD, "run_readonly_psql", side_effect=fake_psql):
            report, code = MOD.run_live_preflight(base, "postgresql://auditor@db.internal:5432/account")

        self.assertEqual(code, 2)
        self.assertEqual(report["status"], "not_ready")
        self.assertFalse(report["ready_to_enable_flag"])
        self.assertEqual(report["missing_tables"], MOD.EXPECTED_TABLES)
        self.assertEqual(
            report["accounts_core_tables_present"],
            ["core_entitlement_decisions", "core_idempotency_keys", "core_usage_events"],
        )
        self.assertFalse(report["runtime_role_grants"]["operator"]["all_required_grants"])

    def test_live_preflight_all_tables_and_grants_ready_returns_exit_0(self) -> None:
        _, base = MOD.validate_sql_contract()

        def fake_psql(_bin, _env, query):
            if query == "SHOW transaction_read_only;":
                return "on"
            if query == "SHOW server_version_num;":
                return "180007"
            if query == "SELECT current_user;":
                return "auditor"
            if "core_entitlement_decisions" in query:
                return "core_entitlement_decisions\ncore_idempotency_keys\ncore_usage_events"
            if "FROM pg_tables" in query:
                return "\n".join(sorted(MOD.EXPECTED_TABLES))
            if "FROM pg_roles" in query:
                return "operator"
            if "information_schema.columns" in query:
                for tbl, cols in MOD.EXPECTED_TABLE_COLUMNS.items():
                    if f"table_name = '{tbl}'" in query:
                        return ",".join(cols)
            if "pg_index" in query:
                for tbl, pks in MOD.EXPECTED_TABLE_PKS.items():
                    if f"relname = '{tbl}'" in query:
                        return ",".join(pks)
            if "FROM pg_indexes" in query:
                for tbl in MOD.EXPECTED_TABLES:
                    if f"tablename = '{tbl}'" in query:
                        idxs = sorted(k for k, v in MOD.EXPECTED_INDEXES.items() if v == tbl)
                        return "\n".join(idxs)
            if "has_table_privilege" in query:
                return "t"
            if "SELECT count(*)" in query:
                return "0"
            raise AssertionError(f"Unexpected query: {query}")

        with mock.patch.object(MOD, "run_readonly_psql", side_effect=fake_psql):
            report, code = MOD.run_live_preflight(base, "postgresql://auditor@db.internal:5432/account")

        self.assertEqual(code, 0)
        self.assertEqual(report["status"], "ready")
        self.assertTrue(report["ready_to_enable_flag"])
        self.assertEqual(report["missing_tables"], [])
        self.assertEqual(report["schema_mismatches"], [])
        self.assertEqual(report["runtime_roles_ready"], ["operator"])

    def test_live_preflight_refuses_if_not_readonly(self) -> None:
        _, base = MOD.validate_sql_contract()
        with mock.patch.object(MOD, "run_readonly_psql", return_value="off"):
            with self.assertRaisesRegex(ValueError, "not read-only"):
                MOD.run_live_preflight(base, "postgresql://auditor@db.internal:5432/account")


if __name__ == "__main__":
    unittest.main()
