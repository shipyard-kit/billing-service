#!/usr/bin/env python3
"""Verify Billing Core API v1 additive SQL and run read-only DB preflight.

Pure Python 3.9+ stdlib. Never executes DDL/DML or modifies database state.

Exit codes:
  0  SQL-only contract check passed, or live read-only preflight is ready.
  1  Manifest/SQL invariant violation, invalid arguments, or tool/DB error.
  2  Live read-only preflight completed, but schema/grants are not yet ready.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shlex
import subprocess
import sys
from typing import Dict, List, Mapping, Optional, Sequence, Tuple
from urllib.parse import parse_qs, unquote, urlparse

ROOT = Path(__file__).resolve().parents[1]
DEFAULT_MANIFEST_PATH = ROOT / "sql/core-v1.manifest.json"
DEFAULT_MIGRATION_PATH = ROOT / "sql/migrations/2026122301_core_v1_tables.up.sql"

EXPECTED_OWNER = "shipyard-kit/billing-service"
EXPECTED_MIGRATION_FILE = "sql/migrations/2026122301_core_v1_tables.up.sql"
EXPECTED_MIGRATION_VERSION = 2026122301
EXPECTED_FEATURE_FLAG = "CORE_V1_POSTGRES_ENABLED"

EXPECTED_TABLES: List[str] = [
    "core_v1_entitlements",
    "core_v1_idempotency_keys",
    "core_v1_usage_events",
    "core_v1_audit_events",
]

EXPECTED_TABLE_COLUMNS: Dict[str, List[str]] = {
    "core_v1_entitlements": [
        "tenant_id",
        "product_id",
        "status",
        "allowed_actions",
        "quotas",
        "valid_until",
        "source",
        "decision_version",
        "actor_id",
        "reason",
        "request_id",
        "created_at",
        "updated_at",
    ],
    "core_v1_idempotency_keys": [
        "tenant_id",
        "operation",
        "idempotency_key",
        "payload_digest",
        "status_code",
        "response_body",
        "created_at",
    ],
    "core_v1_usage_events": [
        "tenant_id",
        "product_id",
        "event_id",
        "actor_id",
        "source",
        "unit",
        "quantity",
        "occurred_at",
        "request_id",
        "dimensions",
        "recorded_at",
    ],
    "core_v1_audit_events": [
        "tenant_id",
        "event_id",
        "product_id",
        "actor_id",
        "source",
        "action",
        "target_id",
        "reason",
        "occurred_at",
        "recorded_at",
        "request_id",
        "before_state",
        "after_state",
        "metadata",
    ],
}

EXPECTED_TABLE_PKS: Dict[str, List[str]] = {
    "core_v1_entitlements": ["tenant_id", "product_id"],
    "core_v1_idempotency_keys": ["tenant_id", "operation", "idempotency_key"],
    "core_v1_usage_events": ["tenant_id", "product_id", "event_id"],
    "core_v1_audit_events": ["tenant_id", "event_id"],
}

EXPECTED_INDEXES: Dict[str, str] = {
    "idx_core_v1_entitlements_tenant_updated": "core_v1_entitlements",
    "idx_core_v1_usage_events_tenant_product_time": "core_v1_usage_events",
    "idx_core_v1_audit_events_tenant_cursor": "core_v1_audit_events",
    "idx_core_v1_audit_events_tenant_product_time": "core_v1_audit_events",
}

REQUIRED_ROLE_PRIVILEGES: Dict[str, List[str]] = {
    "core_v1_entitlements": ["SELECT", "INSERT", "UPDATE"],
    "core_v1_idempotency_keys": ["SELECT", "INSERT"],
    "core_v1_usage_events": ["SELECT", "INSERT"],
    "core_v1_audit_events": ["SELECT", "INSERT"],
}

RUNTIME_ROLES: List[str] = ["operator", "app_rw"]

# Informational check for accounts' 2026122302 tables in the shared DB.
ACCOUNTS_CORE_TABLES: List[str] = [
    "core_entitlement_decisions",
    "core_idempotency_keys",
    "core_usage_events",
]

FORBIDDEN_KEYWORDS: Tuple[str, ...] = (
    "DROP",
    "TRUNCATE",
    "DELETE",
    "INSERT",
    "UPDATE",
    "ALTER",
    "GRANT",
    "REVOKE",
    "CONCURRENTLY",
    "VACUUM",
    "REINDEX",
    "COPY",
    "DISCARD",
    "RESET",
    "SECURITY",
    "POLICY",
    "TRIGGER",
    "DO",
)

FORBIDDEN_KEYWORD_RE = re.compile(
    r"\b(" + "|".join(FORBIDDEN_KEYWORDS) + r")\b", re.IGNORECASE
)
IF_NOT_EXISTS_RE = re.compile(r"\bIF\s+NOT\s+EXISTS\b", re.IGNORECASE)
PSQL_META_RE = re.compile(r"(?m)^[ \t]*\\")
DOLLAR_TAG_RE = re.compile(r"\$[A-Za-z_][A-Za-z0-9_]*\$|\$\$")
CREATE_TABLE_HEADER_RE = re.compile(
    r"\bCREATE\s+TABLE\s+(?:([A-Za-z_][A-Za-z0-9_]*)\.)?([A-Za-z_][A-Za-z0-9_]*)\s*\(",
    re.IGNORECASE,
)
CREATE_INDEX_RE = re.compile(
    r"\bCREATE\s+(?:UNIQUE\s+)?INDEX\s+([A-Za-z_][A-Za-z0-9_]*)\s+ON\s+(?:([A-Za-z_][A-Za-z0-9_]*)\.)?([A-Za-z_][A-Za-z0-9_]*)",
    re.IGNORECASE,
)
PK_CLAUSE_RE = re.compile(r"^\s*PRIMARY\s+KEY\s*\(([^)]+)\)", re.IGNORECASE)
TABLE_CONSTRAINT_START_RE = re.compile(
    r"^\s*(PRIMARY\s+KEY|UNIQUE|CHECK|FOREIGN\s+KEY|CONSTRAINT|EXCLUDE)\b",
    re.IGNORECASE,
)
SQL_IDENT_RE = re.compile(r"^[A-Za-z_][A-Za-z0-9_]*$")


def require(condition: bool, message: str) -> None:
    if not condition:
        raise ValueError(message)


def sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def strip_sql_comments_and_literals(sql: str) -> str:
    """Strip SQL comments and single-quoted string literals while keeping structure.

    Fails closed on unterminated comments, quotes, or dollar-quoted blocks.
    """
    out: List[str] = []
    i = 0
    n = len(sql)

    while i < n:
        ch = sql[i]
        nxt = sql[i + 1] if i + 1 < n else ""

        # Line comment: -- ...
        if ch == "-" and nxt == "-":
            i += 2
            while i < n and sql[i] != "\n":
                i += 1
            if i < n:
                out.append("\n")
                i += 1
            continue

        # Nested block comment: /* ... */
        if ch == "/" and nxt == "*":
            depth = 1
            i += 2
            out.append(" ")
            while i < n and depth > 0:
                if sql[i] == "/" and i + 1 < n and sql[i + 1] == "*":
                    depth += 1
                    i += 2
                elif sql[i] == "*" and i + 1 < n and sql[i + 1] == "/":
                    depth -= 1
                    i += 2
                else:
                    if sql[i] == "\n":
                        out.append("\n")
                    i += 1
            require(depth == 0, "Unterminated block comment in SQL")
            out.append(" ")
            continue

        # Escape string literal: E'...' / e'...'
        if ch in ("E", "e") and nxt == "'" and (i == 0 or not (sql[i - 1].isalnum() or sql[i - 1] == "_")):
            i += 2
            closed = False
            while i < n:
                c = sql[i]
                if c == "\\":
                    i += 2
                    continue
                if c == "'":
                    if i + 1 < n and sql[i + 1] == "'":
                        i += 2
                        continue
                    i += 1
                    closed = True
                    break
                if c == "\n":
                    out.append("\n")
                i += 1
            require(closed, "Unterminated escape string literal in SQL")
            out.append("''")
            continue

        # Standard single-quoted string literal: '...'
        if ch == "'":
            i += 1
            closed = False
            while i < n:
                if sql[i] == "'":
                    if i + 1 < n and sql[i + 1] == "'":
                        i += 2
                        continue
                    i += 1
                    closed = True
                    break
                if sql[i] == "\n":
                    out.append("\n")
                i += 1
            require(closed, "Unterminated string literal in SQL")
            out.append("''")
            continue

        # Double-quoted identifier: "..."
        if ch == '"':
            out.append(ch)
            i += 1
            closed = False
            while i < n:
                c = sql[i]
                out.append(c)
                if c == '"':
                    if i + 1 < n and sql[i + 1] == '"':
                        out.append('"')
                        i += 2
                        continue
                    i += 1
                    closed = True
                    break
                i += 1
            require(closed, "Unterminated quoted identifier in SQL")
            continue

        # Dollar-quoted block: $tag$...$tag$
        if ch == "$":
            m = DOLLAR_TAG_RE.match(sql, i)
            if m is not None:
                tag = m.group(0)
                end = sql.find(tag, m.end())
                require(end != -1, f"Unterminated dollar-quoted block ({tag}) in SQL")
                raise ValueError(f"Dollar-quoted block ({tag}) is not permitted in additive Core v1 DDL")

        out.append(ch)
        i += 1

    return "".join(out)


def split_top_level_commas(body: str) -> List[str]:
    parts: List[str] = []
    start = 0
    depth = 0
    for i, ch in enumerate(body):
        if ch == "(":
            depth += 1
        elif ch == ")":
            depth -= 1
            require(depth >= 0, "Unbalanced closing parenthesis in CREATE TABLE body")
        elif ch == "," and depth == 0:
            parts.append(body[start:i].strip())
            start = i + 1
    require(depth == 0, "Unbalanced opening parenthesis in CREATE TABLE body")
    tail = body[start:].strip()
    if tail:
        parts.append(tail)
    return parts


def parse_create_tables(stripped_sql: str) -> Dict[str, Dict[str, List[str]]]:
    tables: Dict[str, Dict[str, List[str]]] = {}
    pos = 0
    while True:
        m = CREATE_TABLE_HEADER_RE.search(stripped_sql, pos)
        if m is None:
            break
        schema = (m.group(1) or "").lower()
        name = m.group(2).lower()
        require(schema == "public", f"Table {name!r} must be schema-qualified as public.{name}")
        require(name not in tables, f"Duplicate CREATE TABLE definition for public.{name}")

        open_idx = m.end() - 1
        depth = 0
        close_idx = -1
        for i in range(open_idx, len(stripped_sql)):
            if stripped_sql[i] == "(":
                depth += 1
            elif stripped_sql[i] == ")":
                depth -= 1
                if depth == 0:
                    close_idx = i
                    break
        require(close_idx != -1, f"Unterminated CREATE TABLE body for public.{name}")
        body = stripped_sql[open_idx + 1 : close_idx]

        columns: List[str] = []
        pk_cols: List[str] = []
        for item in split_top_level_commas(body):
            pk_match = PK_CLAUSE_RE.match(item)
            if pk_match is not None:
                pk_cols = [c.strip().strip('"').lower() for c in pk_match.group(1).split(",") if c.strip()]
                continue
            if TABLE_CONSTRAINT_START_RE.match(item):
                continue
            col_token = item.split(None, 1)[0].strip('"').lower()
            require(bool(SQL_IDENT_RE.match(col_token)), f"Invalid column identifier {col_token!r} in public.{name}")
            columns.append(col_token)

        tables[name] = {"columns": columns, "primary_key": pk_cols}
        pos = close_idx + 1
    return tables


def parse_create_indexes(stripped_sql: str) -> Dict[str, str]:
    indexes: Dict[str, str] = {}
    for m in CREATE_INDEX_RE.finditer(stripped_sql):
        idx_name = m.group(1).lower()
        schema = (m.group(2) or "").lower()
        table_name = m.group(3).lower()
        require(schema == "public", f"Index {idx_name!r} must target schema-qualified public.{table_name}")
        require(idx_name not in indexes, f"Duplicate CREATE INDEX definition for {idx_name}")
        indexes[idx_name] = table_name
    return indexes


def build_manifest_dict(migration_path: Path) -> Dict[str, object]:
    migration_bytes = migration_path.read_bytes()
    return {
        "format": 1,
        "owner": EXPECTED_OWNER,
        "migration_file": EXPECTED_MIGRATION_FILE,
        "migration_version": EXPECTED_MIGRATION_VERSION,
        "migration_sha256": sha256_bytes(migration_bytes),
        "down_migration": None,
        "business_tables": list(EXPECTED_TABLES),
        "indexes": list(EXPECTED_INDEXES.keys()),
        "reference_file": "internal/repository/core_v1_postgres.go",
        "feature_flag": EXPECTED_FEATURE_FLAG,
        "additive_only": True,
        "single_transaction_safe": True,
        "no_business_seeds": True,
        "database_cutover_approved": False,
    }


def validate_sql_contract(
    manifest_path: Path = DEFAULT_MANIFEST_PATH,
    migration_path: Path = DEFAULT_MIGRATION_PATH,
) -> Tuple[Dict[str, object], Dict[str, object]]:
    manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
    require(isinstance(manifest, dict), "Manifest must be a JSON object")
    require(manifest.get("format") == 1, "Manifest format must be 1")
    require(manifest.get("owner") == EXPECTED_OWNER, "Manifest owner mismatch")
    require(manifest.get("migration_file") == EXPECTED_MIGRATION_FILE, "Manifest migration_file mismatch")
    require(manifest.get("migration_version") == EXPECTED_MIGRATION_VERSION, "Manifest migration_version mismatch")
    require(manifest.get("down_migration") is None, "Additive Core v1 manifest must not declare a destructive down migration")
    require(manifest.get("business_tables") == EXPECTED_TABLES, "Manifest business_tables must match exact 4 Core v1 tables")
    require(manifest.get("indexes") == list(EXPECTED_INDEXES.keys()), "Manifest indexes mismatch")
    require(manifest.get("additive_only") is True, "Manifest additive_only must be true")
    require(manifest.get("single_transaction_safe") is True, "Manifest single_transaction_safe must be true")
    require(manifest.get("no_business_seeds") is True, "Manifest no_business_seeds must be true")
    require(manifest.get("feature_flag") == EXPECTED_FEATURE_FLAG, "Manifest feature_flag mismatch")
    require(manifest.get("database_cutover_approved") is False, "Manifest database_cutover_approved must remain false")

    migration_bytes = migration_path.read_bytes()
    actual_sha = sha256_bytes(migration_bytes)
    require(actual_sha == manifest.get("migration_sha256"), "Migration SHA-256 does not match manifest")

    migration_text = migration_bytes.decode("utf-8")
    stripped = strip_sql_comments_and_literals(migration_text)

    require(PSQL_META_RE.search(stripped) is None, "psql meta-commands are forbidden in versioned migration SQL")

    forbidden_hits = sorted({m.group(1).upper() for m in FORBIDDEN_KEYWORD_RE.finditer(stripped)})
    require(not forbidden_hits, f"Forbidden SQL keyword(s) found: {', '.join(forbidden_hits)}")

    require(IF_NOT_EXISTS_RE.search(stripped) is None, "IF NOT EXISTS is forbidden in additive Core v1 migration")

    parsed_tables = parse_create_tables(stripped)
    require(
        list(parsed_tables.keys()) == EXPECTED_TABLES,
        f"Expected exact tables {EXPECTED_TABLES}, got {list(parsed_tables.keys())}",
    )

    table_checks: Dict[str, Dict[str, object]] = {}
    for tbl in EXPECTED_TABLES:
        actual_cols = parsed_tables[tbl]["columns"]
        expected_cols = EXPECTED_TABLE_COLUMNS[tbl]
        require(actual_cols == expected_cols, f"Column mismatch for public.{tbl}: {actual_cols}")
        actual_pk = parsed_tables[tbl]["primary_key"]
        expected_pk = EXPECTED_TABLE_PKS[tbl]
        require(actual_pk == expected_pk, f"Primary key mismatch for public.{tbl}: {actual_pk}")
        table_checks[tbl] = {"columns": actual_cols, "primary_key": actual_pk}

    parsed_indexes = parse_create_indexes(stripped)
    require(
        parsed_indexes == EXPECTED_INDEXES,
        f"Expected exact indexes {EXPECTED_INDEXES}, got {parsed_indexes}",
    )

    report: Dict[str, object] = {
        "kind": "sql_only_preflight",
        "status": "pass",
        "owner": EXPECTED_OWNER,
        "migration_file": EXPECTED_MIGRATION_FILE,
        "migration_version": EXPECTED_MIGRATION_VERSION,
        "migration_sha256": actual_sha,
        "expected_tables": list(EXPECTED_TABLES),
        "expected_indexes": list(EXPECTED_INDEXES.keys()),
        "table_checks": table_checks,
        "additive_only": True,
        "single_transaction_safe": True,
        "no_business_seeds": True,
        "feature_flag": EXPECTED_FEATURE_FLAG,
        "live_db_checked": False,
        "ready_to_enable_flag": False,
        "database_cutover_approved": False,
    }
    return manifest, report


def parse_dsn_to_pg_env(dsn: str) -> Dict[str, str]:
    """Convert a PostgreSQL URI or key=value DSN into libpq env vars.

    Keeps credentials out of subprocess argv.
    """
    raw = dsn.strip()
    require(bool(raw), "DSN must not be empty")
    env: Dict[str, str] = {}

    if raw.startswith(("postgres://", "postgresql://")):
        parsed = urlparse(raw)
        require(bool(parsed.hostname), "DSN URI must include a hostname")
        env["PGHOST"] = parsed.hostname
        if parsed.port is not None:
            env["PGPORT"] = str(parsed.port)
        db_name = unquote(parsed.path.lstrip("/"))
        require(bool(db_name), "DSN URI must include a database name")
        env["PGDATABASE"] = db_name
        if parsed.username is not None:
            env["PGUSER"] = unquote(parsed.username)
        if parsed.password is not None:
            env["PGPASSWORD"] = unquote(parsed.password)

        qs = parse_qs(parsed.query)
        param_map = {
            "sslmode": "PGSSLMODE",
            "sslrootcert": "PGSSLROOTCERT",
            "sslcert": "PGSSLCERT",
            "sslkey": "PGSSLKEY",
            "connect_timeout": "PGCONNECT_TIMEOUT",
            "application_name": "PGAPPNAME",
            "target_session_attrs": "PGTARGETSESSIONATTRS",
        }
        for key, env_key in param_map.items():
            if key in qs and qs[key]:
                env[env_key] = qs[key][-1]
        return env

    # libpq key=value connection string
    kv_map = {
        "host": "PGHOST",
        "port": "PGPORT",
        "dbname": "PGDATABASE",
        "user": "PGUSER",
        "password": "PGPASSWORD",
        "sslmode": "PGSSLMODE",
        "sslrootcert": "PGSSLROOTCERT",
        "sslcert": "PGSSLCERT",
        "sslkey": "PGSSLKEY",
        "connect_timeout": "PGCONNECT_TIMEOUT",
        "application_name": "PGAPPNAME",
        "target_session_attrs": "PGTARGETSESSIONATTRS",
    }
    for token in shlex.split(raw):
        require("=" in token, "Invalid key=value token in DSN")
        key, value = token.split("=", 1)
        key_l = key.lower()
        require(key_l in kv_map, f"Unsupported DSN parameter: {key_l}")
        env[kv_map[key_l]] = value
    require("PGHOST" in env and "PGDATABASE" in env, "DSN must specify at least host and dbname")
    return env


def run_readonly_psql(psql_bin: str, pg_env: Mapping[str, str], query: str) -> str:
    env = os.environ.copy()
    env.update(pg_env)
    # Enforce read-only transaction at libpq startup option level.
    existing_opts = env.get("PGOPTIONS", "").strip()
    ro_opt = "-c default_transaction_read_only=on"
    env["PGOPTIONS"] = f"{existing_opts} {ro_opt}".strip() if existing_opts else ro_opt
    env.setdefault("PGCONNECT_TIMEOUT", "10")

    cmd = [psql_bin, "-XAtq", "-v", "ON_ERROR_STOP=1", "-c", query]
    result = subprocess.run(cmd, env=env, text=True, capture_output=True, timeout=30)
    if result.returncode != 0:
        raise RuntimeError("Read-only PostgreSQL preflight query failed (raw output withheld)")
    return result.stdout.strip()


def run_live_preflight(
    base_report: Dict[str, object],
    dsn: str,
    psql_bin: str = "psql",
) -> Tuple[Dict[str, object], int]:
    pg_env = parse_dsn_to_pg_env(dsn)

    ro_state = run_readonly_psql(psql_bin, pg_env, "SHOW transaction_read_only;")
    require(ro_state == "on", "Refusing to continue: PostgreSQL session is not read-only")

    server_version_num = run_readonly_psql(psql_bin, pg_env, "SHOW server_version_num;")
    current_user = run_readonly_psql(psql_bin, pg_env, "SELECT current_user;")

    table_list_sql = ",".join(f"'{t}'" for t in EXPECTED_TABLES)
    existing_raw = run_readonly_psql(
        psql_bin,
        pg_env,
        f"SELECT tablename FROM pg_tables WHERE schemaname = 'public' AND tablename IN ({table_list_sql}) ORDER BY tablename;",
    )
    existing_tables = [line.strip() for line in existing_raw.splitlines() if line.strip()]
    existing_set = set(existing_tables)
    missing_tables = [t for t in EXPECTED_TABLES if t not in existing_set]

    role_list_sql = ",".join(f"'{r}'" for r in RUNTIME_ROLES)
    roles_raw = run_readonly_psql(
        psql_bin,
        pg_env,
        f"SELECT rolname FROM pg_roles WHERE rolname IN ({role_list_sql}) ORDER BY rolname;",
    )
    present_roles = [line.strip() for line in roles_raw.splitlines() if line.strip()]

    live_tables: Dict[str, Dict[str, object]] = {}
    schema_mismatches: List[str] = []

    for tbl in EXPECTED_TABLES:
        if tbl not in existing_set:
            live_tables[tbl] = {"exists": False}
            continue

        cols_raw = run_readonly_psql(
            psql_bin,
            pg_env,
            "SELECT string_agg(column_name, ',' ORDER BY ordinal_position) "
            "FROM information_schema.columns "
            f"WHERE table_schema = 'public' AND table_name = '{tbl}';",
        )
        actual_cols = [c for c in cols_raw.split(",") if c]
        cols_ok = actual_cols == EXPECTED_TABLE_COLUMNS[tbl]
        if not cols_ok:
            schema_mismatches.append(f"{tbl}:columns")

        pk_raw = run_readonly_psql(
            psql_bin,
            pg_env,
            "SELECT string_agg(a.attname, ',' ORDER BY u.ord) "
            "FROM pg_index i "
            "JOIN pg_class c ON c.oid = i.indrelid "
            "JOIN pg_namespace n ON n.oid = c.relnamespace "
            "CROSS JOIN LATERAL unnest(i.indkey) WITH ORDINALITY AS u(attnum, ord) "
            "JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = u.attnum "
            f"WHERE n.nspname = 'public' AND c.relname = '{tbl}' AND i.indisprimary;",
        )
        actual_pk = [c for c in pk_raw.split(",") if c]
        pk_ok = actual_pk == EXPECTED_TABLE_PKS[tbl]
        if not pk_ok:
            schema_mismatches.append(f"{tbl}:primary_key")

        expected_idx = sorted(k for k, v in EXPECTED_INDEXES.items() if v == tbl)
        idx_raw = run_readonly_psql(
            psql_bin,
            pg_env,
            "SELECT indexname FROM pg_indexes "
            f"WHERE schemaname = 'public' AND tablename = '{tbl}' ORDER BY indexname;",
        )
        actual_idx = {line.strip() for line in idx_raw.splitlines() if line.strip()}
        missing_idx = [name for name in expected_idx if name not in actual_idx]
        if missing_idx:
            schema_mismatches.append(f"{tbl}:indexes:{','.join(missing_idx)}")

        can_select = run_readonly_psql(
            psql_bin,
            pg_env,
            f"SELECT has_table_privilege(current_user, 'public.{tbl}', 'SELECT');",
        )
        row_count: Optional[int] = None
        if can_select == "t":
            cnt_raw = run_readonly_psql(psql_bin, pg_env, f"SELECT count(*) FROM public.{tbl};")
            row_count = int(cnt_raw)

        live_tables[tbl] = {
            "exists": True,
            "columns_match": cols_ok,
            "primary_key_match": pk_ok,
            "missing_indexes": missing_idx,
            "row_count": row_count,
        }

    role_grants: Dict[str, Dict[str, object]] = {}
    ready_roles: List[str] = []
    for role in present_roles:
        missing_privs: Dict[str, List[str]] = {}
        for tbl in EXPECTED_TABLES:
            if tbl not in existing_set:
                missing_privs[tbl] = list(REQUIRED_ROLE_PRIVILEGES[tbl])
                continue
            absent: List[str] = []
            for priv in REQUIRED_ROLE_PRIVILEGES[tbl]:
                has_priv = run_readonly_psql(
                    psql_bin,
                    pg_env,
                    f"SELECT has_table_privilege('{role}', 'public.{tbl}', '{priv}');",
                )
                if has_priv != "t":
                    absent.append(priv)
            if absent:
                missing_privs[tbl] = absent
        role_ok = len(missing_privs) == 0
        if role_ok:
            ready_roles.append(role)
        role_grants[role] = {"all_required_grants": role_ok, "missing": missing_privs}

    accounts_list_sql = ",".join(f"'{t}'" for t in ACCOUNTS_CORE_TABLES)
    accounts_raw = run_readonly_psql(
        psql_bin,
        pg_env,
        f"SELECT tablename FROM pg_tables WHERE schemaname = 'public' AND tablename IN ({accounts_list_sql}) ORDER BY tablename;",
    )
    accounts_present = [line.strip() for line in accounts_raw.splitlines() if line.strip()]

    ready = (
        len(missing_tables) == 0
        and len(schema_mismatches) == 0
        and len(ready_roles) > 0
    )

    report = dict(base_report)
    report.update(
        {
            "kind": "live_readonly_preflight",
            "status": "ready" if ready else "not_ready",
            "live_db_checked": True,
            "transaction_read_only": ro_state,
            "server_version_num": server_version_num,
            "connected_role": current_user,
            "existing_tables": existing_tables,
            "missing_tables": missing_tables,
            "schema_mismatches": schema_mismatches,
            "live_tables": live_tables,
            "runtime_roles_present": present_roles,
            "runtime_role_grants": role_grants,
            "runtime_roles_ready": ready_roles,
            "accounts_core_tables_present": accounts_present,
            "ready_to_enable_flag": ready,
        }
    )
    return report, (0 if ready else 2)


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description="Verify Billing Core API v1 migration SQL and optionally run a read-only PostgreSQL preflight."
    )
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument(
        "--sql-only",
        action="store_true",
        help="Offline manifest and SQL contract check only (default when --dsn is omitted).",
    )
    mode.add_argument(
        "--dsn",
        help="PostgreSQL DSN (URI or libpq key=value) for strictly read-only live preflight.",
    )
    parser.add_argument(
        "--manifest",
        type=Path,
        default=DEFAULT_MANIFEST_PATH,
        help="Path to sql/core-v1.manifest.json.",
    )
    parser.add_argument(
        "--migration",
        type=Path,
        default=DEFAULT_MIGRATION_PATH,
        help="Path to sql/migrations/2026122301_core_v1_tables.up.sql.",
    )
    parser.add_argument(
        "--psql-bin",
        default="psql",
        help="Path to psql executable (for --dsn mode).",
    )
    parser.add_argument(
        "--write-manifest",
        action="store_true",
        help="Write sql/core-v1.manifest.json from --migration and exit.",
    )
    return parser


def main(argv: Optional[Sequence[str]] = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)

    if args.write_manifest:
        require(not args.dsn, "--write-manifest cannot be combined with --dsn")
        manifest = build_manifest_dict(args.migration)
        args.manifest.write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
        print(json.dumps({"kind": "manifest_written", "manifest": str(args.manifest), "migration_sha256": manifest["migration_sha256"]}, sort_keys=True))
        return 0

    _, base_report = validate_sql_contract(args.manifest, args.migration)
    if args.dsn:
        report, code = run_live_preflight(base_report, args.dsn, psql_bin=args.psql_bin)
    else:
        report, code = base_report, 0

    print(json.dumps(report, indent=2, sort_keys=True))
    return code


if __name__ == "__main__":
    try:
        raise SystemExit(main())
    except (ValueError, OSError, KeyError, RuntimeError, subprocess.TimeoutExpired) as exc:
        print(
            json.dumps(
                {
                    "status": "error",
                    "error": str(exc),
                },
                sort_keys=True,
            ),
            file=sys.stderr,
        )
        raise SystemExit(1)
