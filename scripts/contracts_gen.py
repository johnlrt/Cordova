#!/usr/bin/env python3
"""Cordova C1-C9 contract validator and deterministic Go/Rust/TypeScript generator.

Uses ONLY Python standard library modules (no third-party packages, no Docker).
"""

from __future__ import annotations

import argparse
import datetime as dt
import difflib
import json
import os
import re
import sys
import tempfile
from pathlib import Path
from typing import Any

ROOT = Path(__file__).resolve().parent.parent
CONTRACTS_DIR = ROOT / "contracts"
OPENAPI_PATH = CONTRACTS_DIR / "openapi.yaml"
WS_SCHEMA_PATH = CONTRACTS_DIR / "ws" / "v1.schema.json"
TOKENIZER_SCHEMA_PATH = CONTRACTS_DIR / "internal" / "tokenizer.schema.json"
FIXTURES_INDEX_PATH = CONTRACTS_DIR / "fixtures" / "index.json"
GEN_DIR = CONTRACTS_DIR / "generated"
FRONTEND_GEN_TS = ROOT / "frontend" / "src" / "lib" / "api" / "generated" / "contracts.ts"
FRONTEND_LEGACY_TS = ROOT / "frontend" / "src" / "lib" / "generated" / "contracts.ts"

UUID_RE = re.compile(r"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$", re.IGNORECASE)
DATE_TIME_RE = re.compile(r"^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$")
URI_RE = re.compile(r"^[a-zA-Z][a-zA-Z0-9+.-]*:[^\s]+$")


def reject_duplicate_keys(pairs: list[tuple[str, Any]]) -> dict[str, Any]:
    obj: dict[str, Any] = {}
    for k, v in pairs:
        if k in obj:
            raise ValueError(f"duplicate JSON key: {k!r}")
        obj[k] = v
    return obj


def read_strict_json(path: Path) -> Any:
    raw = path.read_text(encoding="utf-8")
    return json.loads(raw, object_pairs_hook=reject_duplicate_keys)


def resolve_pointer(doc: Any, pointer: str) -> Any:
    if not pointer or pointer == "#":
        return doc
    clean = pointer[2:] if pointer.startswith("#/") else pointer.lstrip("#")
    if not clean:
        return doc
    cur = doc
    for raw_part in clean.split("/"):
        part = raw_part.replace("~1", "/").replace("~0", "~")
        if not isinstance(cur, dict) or part not in cur:
            raise KeyError(f"Unresolved JSON pointer: {pointer}")
        cur = cur[part]
    return cur


def deep_equal(a: Any, b: Any) -> bool:
    if type(a) is bool or type(b) is bool:
        return type(a) is type(b) and a == b
    if isinstance(a, (int, float)) and isinstance(b, (int, float)):
        return a == b
    if type(a) is not type(b):
        return False
    if isinstance(a, list):
        return len(a) == len(b) and all(deep_equal(x, y) for x, y in zip(a, b))
    if isinstance(a, dict):
        return set(a.keys()) == set(b.keys()) and all(deep_equal(a[k], b[k]) for k in a)
    return a == b


def matches_type(val: Any, expected_type: str) -> bool:
    if expected_type == "null":
        return val is None
    if expected_type == "boolean":
        return isinstance(val, bool)
    if expected_type == "string":
        return isinstance(val, str)
    if expected_type == "integer":
        return isinstance(val, int) and not isinstance(val, bool)
    if expected_type == "number":
        return isinstance(val, (int, float)) and not isinstance(val, bool)
    if expected_type == "array":
        return isinstance(val, list)
    if expected_type == "object":
        return isinstance(val, dict)
    return False


def matches_format(val: Any, fmt: str) -> bool:
    if not isinstance(val, str):
        return True
    if fmt == "uuid":
        return bool(UUID_RE.match(val))
    if fmt == "date-time":
        if not DATE_TIME_RE.match(val):
            return False
        norm = val[:-1] + "+00:00" if val.endswith("Z") else val
        try:
            dt.datetime.fromisoformat(norm)
            return True
        except ValueError:
            return False
    if fmt == "uri":
        return bool(URI_RE.match(val))
    return True


def validate_value(val: Any, schema: Any, root_doc: Any, loc: str = "$") -> list[str]:
    errors: list[str] = []
    if not isinstance(schema, dict):
        return errors

    if "$ref" in schema:
        target = resolve_pointer(root_doc, schema["$ref"])
        return validate_value(val, target, root_doc, loc)

    if "const" in schema and not deep_equal(val, schema["const"]):
        errors.append(f"{loc}: expected const {schema['const']!r}")

    if "enum" in schema and not any(deep_equal(val, e) for e in schema["enum"]):
        errors.append(f"{loc}: value {val!r} not in enum {schema['enum']!r}")

    if "type" in schema:
        types = schema["type"] if isinstance(schema["type"], list) else [schema["type"]]
        if not any(matches_type(val, t) for t in types):
            actual = "null" if val is None else ("boolean" if isinstance(val, bool) else type(val).__name__)
            errors.append(f"{loc}: expected type {'|'.join(types)}, got {actual}")
            return errors

    if isinstance(val, str):
        if "minLength" in schema and len(val) < schema["minLength"]:
            errors.append(f"{loc}: length {len(val)} < minLength {schema['minLength']}")
        if "maxLength" in schema and len(val) > schema["maxLength"]:
            errors.append(f"{loc}: length {len(val)} > maxLength {schema['maxLength']}")
        if "x-max-utf8-bytes" in schema and len(val.encode("utf-8")) > schema["x-max-utf8-bytes"]:
            errors.append(f"{loc}: utf8 bytes > {schema['x-max-utf8-bytes']}")
        if "pattern" in schema and not re.search(schema["pattern"], val):
            errors.append(f"{loc}: does not match pattern {schema['pattern']}")
        if "format" in schema and not matches_format(val, schema["format"]):
            errors.append(f"{loc}: invalid format {schema['format']}")

    if isinstance(val, (int, float)) and not isinstance(val, bool):
        if "minimum" in schema and val < schema["minimum"]:
            errors.append(f"{loc}: {val} < minimum {schema['minimum']}")
        if "maximum" in schema and val > schema["maximum"]:
            errors.append(f"{loc}: {val} > maximum {schema['maximum']}")
        if "exclusiveMinimum" in schema and val <= schema["exclusiveMinimum"]:
            errors.append(f"{loc}: {val} <= exclusiveMinimum {schema['exclusiveMinimum']}")
        if "exclusiveMaximum" in schema and val >= schema["exclusiveMaximum"]:
            errors.append(f"{loc}: {val} >= exclusiveMaximum {schema['exclusiveMaximum']}")

    if isinstance(val, list):
        if "minItems" in schema and len(val) < schema["minItems"]:
            errors.append(f"{loc}: array length {len(val)} < minItems {schema['minItems']}")
        if "maxItems" in schema and len(val) > schema["maxItems"]:
            errors.append(f"{loc}: array length {len(val)} > maxItems {schema['maxItems']}")
        if schema.get("uniqueItems"):
            for i in range(len(val)):
                for j in range(i + 1, len(val)):
                    if deep_equal(val[i], val[j]):
                        errors.append(f"{loc}: duplicate item at indices {i} and {j}")
                        break
        if "items" in schema:
            for idx, item in enumerate(val):
                errors.extend(validate_value(item, schema["items"], root_doc, f"{loc}[{idx}]"))
        if "contains" in schema:
            matches = sum(1 for item in val if not validate_value(item, schema["contains"], root_doc, loc))
            min_contains = schema.get("minContains", 1)
            if matches < min_contains:
                errors.append(f"{loc}: contains matched {matches} < {min_contains}")

    if isinstance(val, dict):
        if "required" in schema:
            for req_key in schema["required"]:
                if req_key not in val:
                    errors.append(f"{loc}: missing required property {req_key!r}")
        props = schema.get("properties", {})
        add_props = schema.get("additionalProperties", True)
        for k, v in val.items():
            if k in props:
                errors.extend(validate_value(v, props[k], root_doc, f"{loc}.{k}"))
            elif add_props is False:
                errors.append(f"{loc}: unexpected property {k!r}")
            elif isinstance(add_props, dict):
                errors.extend(validate_value(v, add_props, root_doc, f"{loc}.{k}"))

    if "allOf" in schema:
        for sub in schema["allOf"]:
            errors.extend(validate_value(val, sub, root_doc, loc))

    if "anyOf" in schema:
        if not any(not validate_value(val, sub, root_doc, loc) for sub in schema["anyOf"]):
            errors.append(f"{loc}: failed anyOf")

    if "oneOf" in schema:
        match_count = sum(1 for sub in schema["oneOf"] if not validate_value(val, sub, root_doc, loc))
        if match_count != 1:
            errors.append(f"{loc}: expected exactly 1 oneOf match, got {match_count}")

    if "not" in schema:
        if not validate_value(val, schema["not"], root_doc, loc):
            errors.append(f"{loc}: matched forbidden 'not' schema")

    if "if" in schema:
        cond_ok = not validate_value(val, schema["if"], root_doc, loc)
        if cond_ok and "then" in schema:
            errors.extend(validate_value(val, schema["then"], root_doc, loc))
        elif not cond_ok and "else" in schema:
            errors.extend(validate_value(val, schema["else"], root_doc, loc))

    return errors


# ---------------------------------------------------------------------------
# TypeScript Generator (types + runtime boundary assertions)
# ---------------------------------------------------------------------------

def merge_object_schema(schema: dict[str, Any], root_doc: dict[str, Any]) -> dict[str, Any]:
    """Flatten simple allOf combinations (used for WS variants & conditional rules)."""
    if "allOf" not in schema:
        return schema
    merged_props: dict[str, Any] = dict(schema.get("properties", {}))
    merged_req: list[str] = list(schema.get("required", []))
    add_props = schema.get("additionalProperties", True)
    has_object = "properties" in schema or schema.get("type") == "object"
    for part in schema["allOf"]:
        resolved = resolve_pointer(root_doc, part["$ref"]) if "$ref" in part else part
        if isinstance(resolved, dict) and ("properties" in resolved or resolved.get("type") == "object"):
            has_object = True
            for pk, pv in resolved.get("properties", {}).items():
                merged_props[pk] = pv
            for rk in resolved.get("required", []):
                if rk not in merged_req:
                    merged_req.append(rk)
            if resolved.get("additionalProperties") is False:
                add_props = False
    if has_object and merged_props:
        out: dict[str, Any] = {
            "type": "object",
            "properties": merged_props,
            "required": merged_req,
            "additionalProperties": add_props,
        }
        return out
    return schema


def schema_to_ts(schema: Any, root_doc: dict[str, Any], prefix: str, indent: int = 0) -> str:
    pad = "\t" * indent
    if not isinstance(schema, dict):
        return "unknown"

    if "$ref" in schema:
        name = schema["$ref"].split("/")[-1]
        return f"{prefix}{name}"
    if "const" in schema:
        return json.dumps(schema["const"])
    if "enum" in schema:
        return " | ".join(json.dumps(v) for v in schema["enum"])
    if "anyOf" in schema:
        return " | ".join(schema_to_ts(s, root_doc, prefix, indent) for s in schema["anyOf"])
    if "oneOf" in schema:
        return " | ".join(schema_to_ts(s, root_doc, prefix, indent) for s in schema["oneOf"])
    if "allOf" in schema:
        if "properties" in schema or schema.get("type") == "object":
            merged = merge_object_schema(schema, root_doc)
            return schema_to_ts(merged, root_doc, prefix, indent)
        parts: list[str] = []
        for sub in schema["allOf"]:
            # Skip conditional if/then/else constraints that don't define additional fields
            if "if" in sub and "properties" not in sub and "$ref" not in sub:
                continue
            parts.append(schema_to_ts(sub, root_doc, prefix, indent))
        if not parts:
            return schema_to_ts({k: v for k, v in schema.items() if k != "allOf"}, root_doc, prefix, indent)
        return " & ".join(parts)

    if isinstance(schema.get("type"), list):
        return " | ".join(schema_to_ts({**schema, "type": t}, root_doc, prefix, indent) for t in schema["type"])

    stype = schema.get("type")
    if not stype and ("properties" in schema or "required" in schema):
        stype = "object"

    if stype == "null":
        return "null"
    if stype == "boolean":
        return "boolean"
    if stype == "string":
        return "string"
    if stype in ("integer", "number"):
        return "number"
    if stype == "array":
        item_ts = schema_to_ts(schema["items"], root_doc, prefix, indent) if "items" in schema else "unknown"
        return f"({item_ts})[]" if (" | " in item_ts or " & " in item_ts) else f"{item_ts}[]"
    if stype == "object":
        props = schema.get("properties", {})
        if not props:
            add = schema.get("additionalProperties")
            if isinstance(add, dict):
                return f"Record<string, {schema_to_ts(add, root_doc, prefix, indent)}>"
            return "Record<string, unknown>"
        req = set(schema.get("required", []))
        lines = []
        for k, v in props.items():
            opt = "" if k in req else "?"
            prop_key = k if re.match(r"^[A-Za-z_$][A-Za-z0-9_$]*$", k) else json.dumps(k)
            lines.append(f"{pad}\t{prop_key}{opt}: {schema_to_ts(v, root_doc, prefix, indent + 1)};")
        return "{\n" + "\n".join(lines) + f"\n{pad}" + "}"
    return "unknown"


def render_typescript(openapi: dict[str, Any], ws_schema: dict[str, Any], tok_schema: dict[str, Any]) -> str:
    out: list[str] = [
        "// Code generated by scripts/contracts_gen.py from contracts/{openapi.yaml,ws/v1.schema.json,internal/tokenizer.schema.json}.",
        "// DO NOT EDIT MANUALLY. Run `make contracts-check` to verify or `make contracts-gen` to regenerate.",
        "",
        "export const PRIVACY_NOTICE_VERSION = 'privacy-v1' as const;",
        "export const PRIVACY_NOTICE_TEXT =",
        "\t'Community nodes receive prompts in plaintext and can copy them. Cordova cannot technically prevent this on consumer hardware. Do not submit secrets or data you cannot disclose to the serving node. A small disclosed verification sample may also reach a second community node.';",
        "",
        "// OpenAPI 3.1 component schemas",
    ]

    openapi_schemas = openapi.get("components", {}).get("schemas", {})
    for name in sorted(openapi_schemas.keys()):
        raw = openapi_schemas[name]
        # Flatten top-level allOf object definitions cleanly
        eff = merge_object_schema(raw, openapi) if ("allOf" in raw and ("properties" in raw or raw.get("type") == "object")) else raw
        ts = schema_to_ts(eff, openapi, "", 0)
        if ts.startswith("{"):
            out.append(f"export interface {name} {ts}")
        else:
            out.append(f"export type {name} = {ts};")
        out.append("")

    out.append("// WebSocket v1 schema definitions")
    ws_defs = ws_schema.get("$defs", {})
    for name in sorted(ws_defs.keys()):
        raw = ws_defs[name]
        if name in ("NodeVariant", "LiveVariant"):
            variants = []
            for sub in raw.get("oneOf", []):
                merged = merge_object_schema(sub, ws_schema)
                variants.append(schema_to_ts(merged, ws_schema, "Ws", 0))
            out.append(f"export type Ws{name} = {' | '.join(variants)};")
            out.append("")
            continue
        if name == "ErrorVariant":
            merged = merge_object_schema(raw, ws_schema)
            ts = schema_to_ts(merged, ws_schema, "Ws", 0)
            out.append(f"export interface Ws{name} {ts}" if ts.startswith("{") else f"export type Ws{name} = {ts};")
            out.append("")
            continue
        ts = schema_to_ts(raw, ws_schema, "Ws", 0)
        if ts.startswith("{"):
            out.append(f"export interface Ws{name} {ts}")
        else:
            out.append(f"export type Ws{name} = {ts};")
        out.append("")

    out.append("// Internal Tokenizer C9 schema definitions")
    tok_defs = tok_schema.get("$defs", {})
    for name in sorted(tok_defs.keys()):
        ts = schema_to_ts(tok_defs[name], tok_schema, "Tokenizer", 0)
        if ts.startswith("{"):
            out.append(f"export interface Tokenizer{name} {ts}")
        else:
            out.append(f"export type Tokenizer{name} = {ts};")
        out.append("")

    # Emit compact runtime validators + embedded JSON validator for strict boundary decoding
    validator_block = """
// Runtime boundary validators (C1-C4)
const UUID_V4_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
const UUID_ANY_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const HASH_RE = /^[0-9a-f]{64}$/;
const MONEY_RE = /^(?:0|[1-9][0-9]{0,17}|[1-8][0-9]{18}|90{18})$/;
const SIGNED_MONEY_RE = /^(?:0|-?[1-9][0-9]{0,17}|-?[1-8][0-9]{18}|-?90{18})$/;
const MODEL_SLUG_RE = /^[a-z0-9]+(?:-[a-z0-9]+)*$/;
const RFC3339_RE = /^\\d{4}-\\d{2}-\\d{2}T\\d{2}:\\d{2}:\\d{2}(?:\\.\\d+)?(?:Z|[+-]\\d{2}:\\d{2})$/;

export const C2_ERROR_TYPES = [
\t'invalid_request_error',
\t'authentication_error',
\t'permission_error',
\t'rate_limit_error',
\t'server_error'
] as const;

export const C2_ERROR_CODES = [
\t'invalid_request',
\t'unsupported_parameter',
\t'unauthenticated',
\t'forbidden',
\t'csrf_failed',
\t'not_found',
\t'conflict',
\t'insufficient_funds',
\t'spend_cap_exceeded',
\t'rate_limited',
\t'model_not_found',
\t'model_warming',
\t'no_capacity',
\t'node_failed',
\t'timeout',
\t'storage_unavailable',
\t'tokenizer_unavailable',
\t'wallet_unavailable',
\t'replay_unavailable',
\t'verification_required',
\t'enrollment_pending'
] as const;

export const C4_LIVE_MESSAGE_TYPES = [
\t'live.auth',
\t'live.ready',
\t'live.subscribe',
\t'live.event',
\t'live.resync',
\t'live.ping',
\t'live.pong',
\t'error'
] as const;

function isRecord(v: unknown): v is Record<string, unknown> {
\treturn v !== null && typeof v === 'object' && !Array.isArray(v);
}

function fail(ctx: string, reason: string): never {
\tthrow new Error(`Contract validation failed at ${ctx}: ${reason}`);
}

export function isId(v: unknown): v is string {
\treturn typeof v === 'string' && UUID_V4_RE.test(v);
}

export function isHash(v: unknown): v is string {
\treturn typeof v === 'string' && HASH_RE.test(v);
}

export function isMoney(v: unknown): v is string {
\treturn typeof v === 'string' && MONEY_RE.test(v);
}

export function isSignedMoney(v: unknown): v is string {
\treturn typeof v === 'string' && SIGNED_MONEY_RE.test(v);
}

export function isTimestamp(v: unknown): v is string {
\treturn typeof v === 'string' && RFC3339_RE.test(v) && !Number.isNaN(Date.parse(v));
}

export function isModelSlug(v: unknown): v is string {
\treturn typeof v === 'string' && v.length <= 128 && MODEL_SLUG_RE.test(v);
}

function assertKeys(obj: Record<string, unknown>, allowed: string[], required: string[], ctx: string): void {
\tfor (const req of required) {
\t\tif (!(req in obj)) fail(ctx, `missing required field "${req}"`);
\t}
\tfor (const k of Object.keys(obj)) {
\t\tif (!allowed.includes(k)) fail(ctx, `unexpected field "${k}"`);
\t}
}

export function assertAccount(v: unknown, ctx = 'Account'): Account {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tassertKeys(v, ['id', 'username', 'created_at', 'totp_enabled', 'privacy_notice_version'], ['id', 'username', 'created_at', 'totp_enabled', 'privacy_notice_version'], ctx);
\tif (!isId(v.id)) fail(`${ctx}.id`, 'expected UUIDv4');
\tif (typeof v.username !== 'string' || v.username.length < 3 || v.username.length > 64) fail(`${ctx}.username`, 'invalid username');
\tif (!isTimestamp(v.created_at)) fail(`${ctx}.created_at`, 'expected UTC timestamp');
\tif (typeof v.totp_enabled !== 'boolean') fail(`${ctx}.totp_enabled`, 'expected boolean');
\tif (typeof v.privacy_notice_version !== 'string' || v.privacy_notice_version.length < 1) fail(`${ctx}.privacy_notice_version`, 'expected version');
\treturn v as unknown as Account;
}

export function assertSessionView(v: unknown, ctx = 'SessionView'): SessionView {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tassertKeys(v, ['account', 'csrf_token', 'expires_at'], ['account', 'csrf_token', 'expires_at'], ctx);
\tassertAccount(v.account, `${ctx}.account`);
\tif (typeof v.csrf_token !== 'string' || v.csrf_token.length < 16) fail(`${ctx}.csrf_token`, 'invalid csrf_token');
\tif (!isTimestamp(v.expires_at)) fail(`${ctx}.expires_at`, 'expected timestamp');
\treturn v as unknown as SessionView;
}

export function assertRegistrationResult(v: unknown, ctx = 'RegistrationResult'): RegistrationResult {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tassertKeys(v, ['account', 'csrf_token', 'expires_at', 'recovery_codes'], ['account', 'csrf_token', 'expires_at', 'recovery_codes'], ctx);
\tassertAccount(v.account, `${ctx}.account`);
\tif (typeof v.csrf_token !== 'string' || v.csrf_token.length < 16) fail(`${ctx}.csrf_token`, 'invalid csrf_token');
\tif (!isTimestamp(v.expires_at)) fail(`${ctx}.expires_at`, 'expected timestamp');
\tif (!Array.isArray(v.recovery_codes) || v.recovery_codes.length < 1 || !v.recovery_codes.every((c) => typeof c === 'string' && c.length >= 8)) {
\t\tfail(`${ctx}.recovery_codes`, 'invalid recovery codes');
\t}
\treturn v as unknown as RegistrationResult;
}

export function assertModel(v: unknown, ctx = 'Model'): Model {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tconst fields = ['id', 'object', 'created', 'owned_by', 'context_tokens', 'max_output_tokens', 'availability', 'input_rate_piconero_per_million', 'output_rate_piconero_per_million', 'owner_share_bps', 'price_version'];
\tassertKeys(v, fields, fields, ctx);
\tif (!isModelSlug(v.id)) fail(`${ctx}.id`, 'invalid slug');
\tif (v.object !== 'model' || v.owned_by !== 'cordova') fail(ctx, 'invalid model constants');
\tif (!Number.isInteger(v.context_tokens) || (v.context_tokens as number) < 1) fail(`${ctx}.context_tokens`, 'expected >= 1');
\tif (!Number.isInteger(v.max_output_tokens) || (v.max_output_tokens as number) < 1) fail(`${ctx}.max_output_tokens`, 'expected >= 1');
\tif (!['ready', 'warming', 'unavailable'].includes(String(v.availability))) fail(`${ctx}.availability`, 'invalid availability');
\tif (!isMoney(v.input_rate_piconero_per_million) || !isMoney(v.output_rate_piconero_per_million)) fail(ctx, 'invalid decimal money rate');
\tif (!Number.isInteger(v.owner_share_bps) || (v.owner_share_bps as number) < 0 || (v.owner_share_bps as number) > 10000) fail(`${ctx}.owner_share_bps`, 'out of range');
\tif (!isId(v.price_version)) fail(`${ctx}.price_version`, 'expected UUIDv4');
\treturn v as unknown as Model;
}

export function assertModelList(v: unknown, ctx = 'ModelList'): ModelList {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tassertKeys(v, ['object', 'data'], ['object', 'data'], ctx);
\tif (v.object !== 'list' || !Array.isArray(v.data)) fail(ctx, 'invalid model list');
\tv.data.forEach((m, i) => assertModel(m, `${ctx}.data[${i}]`));
\treturn v as unknown as ModelList;
}

export function assertHardware(v: unknown, ctx = 'Hardware'): Hardware {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tconst fields = ['platform', 'arch', 'backend', 'gpu_name', 'reported_total_vram_bytes', 'reported_free_vram_bytes', 'ram_bytes'];
\tassertKeys(v, fields, fields, ctx);
\tif (!['linux', 'windows', 'macos'].includes(String(v.platform))) fail(`${ctx}.platform`, 'invalid platform');
\tif (!['x86_64', 'aarch64'].includes(String(v.arch))) fail(`${ctx}.arch`, 'invalid arch');
\tif (!['cuda', 'metal', 'vulkan', 'cpu'].includes(String(v.backend))) fail(`${ctx}.backend`, 'invalid backend');
\tif (v.gpu_name !== null && typeof v.gpu_name !== 'string') fail(`${ctx}.gpu_name`, 'expected string|null');
\tif (!Number.isInteger(v.reported_total_vram_bytes) || (v.reported_total_vram_bytes as number) < 0) fail(`${ctx}.reported_total_vram_bytes`, 'expected >=0');
\tif (!Number.isInteger(v.reported_free_vram_bytes) || (v.reported_free_vram_bytes as number) < 0) fail(`${ctx}.reported_free_vram_bytes`, 'expected >=0');
\tif (!Number.isInteger(v.ram_bytes) || (v.ram_bytes as number) < 1) fail(`${ctx}.ram_bytes`, 'expected >=1');
\treturn v as unknown as Hardware;
}

export function assertNodeModel(v: unknown, ctx = 'NodeModel'): NodeModel {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tconst fields = ['model_id', 'state', 'active_slots', 'max_slots', 'verified_capacity_bytes', 'updated_at'];
\tassertKeys(v, fields, fields, ctx);
\tif (!isModelSlug(v.model_id)) fail(`${ctx}.model_id`, 'invalid slug');
\tif (!['loaded', 'on_disk', 'absent', 'downloading', 'loading', 'failed'].includes(String(v.state))) fail(`${ctx}.state`, 'invalid state');
\tif (!Number.isInteger(v.active_slots) || !Number.isInteger(v.max_slots) || !Number.isInteger(v.verified_capacity_bytes)) fail(ctx, 'invalid integer slot/capacity');
\tif (!isTimestamp(v.updated_at)) fail(`${ctx}.updated_at`, 'expected timestamp');
\treturn v as unknown as NodeModel;
}

export function assertNode(v: unknown, ctx = 'Node'): Node {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tconst fields = ['id', 'name', 'status', 'rank', 'rank_updated_at', 'hardware', 'verified_capacity_bytes', 'measured_tokens_per_second', 'latency_ms', 'uptime_ratio', 'success_ratio', 'last_seen_at', 'models', 'earnings_pending_piconero', 'earnings_available_piconero', 'hold_until'];
\tassertKeys(v, fields, fields, ctx);
\tif (!isId(v.id)) fail(`${ctx}.id`, 'expected UUIDv4');
\tif (typeof v.name !== 'string' || v.name.length < 1 || v.name.length > 64) fail(`${ctx}.name`, 'invalid name');
\tif (!['enrolling', 'benchmarking', 'online', 'busy', 'warming', 'offline', 'draining', 'quarantined'].includes(String(v.status))) fail(`${ctx}.status`, 'invalid status');
\tif (v.rank !== null && (!Number.isInteger(v.rank) || (v.rank as number) < 0 || (v.rank as number) > 100)) fail(`${ctx}.rank`, 'invalid rank');
\tif (v.rank_updated_at !== null && !isTimestamp(v.rank_updated_at)) fail(`${ctx}.rank_updated_at`, 'invalid timestamp');
\tif (v.hardware !== null) assertHardware(v.hardware, `${ctx}.hardware`);
\tif (!Array.isArray(v.models)) fail(`${ctx}.models`, 'expected array');
\tv.models.forEach((m, i) => assertNodeModel(m, `${ctx}.models[${i}]`));
\tif (v.earnings_pending_piconero !== null && !isMoney(v.earnings_pending_piconero)) fail(`${ctx}.earnings_pending_piconero`, 'invalid money');
\tif (v.earnings_available_piconero !== null && !isMoney(v.earnings_available_piconero)) fail(`${ctx}.earnings_available_piconero`, 'invalid money');
\tif (v.hold_until !== null && !isTimestamp(v.hold_until)) fail(`${ctx}.hold_until`, 'invalid timestamp');
\treturn v as unknown as Node;
}

export function assertNodePage(v: unknown, ctx = 'NodePage'): NodePage {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tassertKeys(v, ['data', 'next_cursor'], ['data', 'next_cursor'], ctx);
\tif (!Array.isArray(v.data)) fail(`${ctx}.data`, 'expected array');
\tv.data.forEach((n, i) => assertNode(n, `${ctx}.data[${i}]`));
\tif (v.next_cursor !== null && typeof v.next_cursor !== 'string') fail(`${ctx}.next_cursor`, 'expected string|null');
\treturn v as unknown as NodePage;
}

export function assertApiKey(v: unknown, ctx = 'ApiKey'): ApiKey {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tconst allowed = ['id', 'account_id', 'name', 'prefix', 'permissions', 'model_ids', 'daily_spend_cap_piconero', 'created_at', 'last_used_at', 'revoked_at'];
\tconst req = ['id', 'name', 'prefix', 'permissions', 'model_ids', 'daily_spend_cap_piconero', 'created_at', 'last_used_at', 'revoked_at'];
\tassertKeys(v, allowed, req, ctx);
\tif (!isId(v.id)) fail(`${ctx}.id`, 'expected UUIDv4');
\tif (typeof v.name !== 'string' || v.name.length < 1 || v.name.length > 64) fail(`${ctx}.name`, 'invalid name');
\tif (typeof v.prefix !== 'string' || v.prefix.length < 1) fail(`${ctx}.prefix`, 'invalid prefix');
\tif (!Array.isArray(v.permissions) || v.permissions.length < 1) fail(`${ctx}.permissions`, 'invalid permissions');
\tif (!Array.isArray(v.model_ids) || v.model_ids.length < 1) fail(`${ctx}.model_ids`, 'invalid model_ids');
\tif (!isMoney(v.daily_spend_cap_piconero)) fail(`${ctx}.daily_spend_cap_piconero`, 'invalid money');
\tif (!isTimestamp(v.created_at)) fail(`${ctx}.created_at`, 'invalid timestamp');
\tif (v.last_used_at !== null && !isTimestamp(v.last_used_at)) fail(`${ctx}.last_used_at`, 'invalid timestamp');
\tif (v.revoked_at !== null && !isTimestamp(v.revoked_at)) fail(`${ctx}.revoked_at`, 'invalid timestamp');
\treturn v as unknown as ApiKey;
}

export function assertApiKeyPage(v: unknown, ctx = 'APIKeyList'): APIKeyList {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tassertKeys(v, ['data', 'next_cursor'], ['data', 'next_cursor'], ctx);
\tif (!Array.isArray(v.data)) fail(`${ctx}.data`, 'expected array');
\tv.data.forEach((k, i) => assertApiKey(k, `${ctx}.data[${i}]`));
\tif (v.next_cursor !== null && typeof v.next_cursor !== 'string') fail(`${ctx}.next_cursor`, 'expected string|null');
\treturn v as unknown as APIKeyList;
}

export function assertApiKeyCreateResponse(v: unknown, ctx = 'APIKeyCreateResponse'): APIKeyCreateResponse {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tassertKeys(v, ['key', 'secret'], ['key', 'secret'], ctx);
\tassertApiKey(v.key, `${ctx}.key`);
\tif (typeof v.secret !== 'string' || !/^cvk_[0-9a-f]{64}$/.test(v.secret)) fail(`${ctx}.secret`, 'invalid secret format');
\treturn v as unknown as APIKeyCreateResponse;
}

export function assertBalance(v: unknown, ctx = 'Balance'): Balance {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tconst fields = ['available_piconero', 'reserved_piconero', 'earnings_pending_piconero', 'earnings_available_piconero', 'payout_reserved_piconero', 'currency', 'updated_at'];
\tassertKeys(v, fields, fields, ctx);
\tfor (const m of ['available_piconero', 'reserved_piconero', 'earnings_pending_piconero', 'earnings_available_piconero', 'payout_reserved_piconero']) {
\t\tif (!isMoney(v[m])) fail(`${ctx}.${m}`, 'expected decimal money string');
\t}
\tif (v.currency !== 'XMR') fail(`${ctx}.currency`, 'expected XMR');
\tif (!isTimestamp(v.updated_at)) fail(`${ctx}.updated_at`, 'expected timestamp');
\treturn v as unknown as Balance;
}

export function assertDepositAddress(v: unknown, ctx = 'DepositAddress'): DepositAddress {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tconst fields = ['address', 'network', 'confirmations_required', 'uri', 'created_at'];
\tassertKeys(v, fields, fields, ctx);
\tif (typeof v.address !== 'string' || v.address.length < 95) fail(`${ctx}.address`, 'invalid monero address');
\tif (!['stagenet', 'mainnet'].includes(String(v.network))) fail(`${ctx}.network`, 'invalid network');
\tif (!Number.isInteger(v.confirmations_required) || (v.confirmations_required as number) < 1) fail(`${ctx}.confirmations_required`, 'invalid int');
\tif (typeof v.uri !== 'string' || !v.uri.startsWith('monero:')) fail(`${ctx}.uri`, 'invalid monero URI');
\tif (!isTimestamp(v.created_at)) fail(`${ctx}.created_at`, 'expected timestamp');
\treturn v as unknown as DepositAddress;
}

export function assertDepositPage(v: unknown, ctx = 'DepositPage'): DepositPage {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tassertKeys(v, ['data', 'next_cursor'], ['data', 'next_cursor'], ctx);
\tif (!Array.isArray(v.data)) fail(`${ctx}.data`, 'expected array');
\tfor (let i = 0; i < v.data.length; i++) {
\t\tconst d = v.data[i];
\t\tif (!isRecord(d)) fail(`${ctx}.data[${i}]`, 'expected object');
\t\tconst fields = ['id', 'txid', 'amount_piconero', 'confirmations', 'status', 'observed_at', 'credited_at'];
\t\tassertKeys(d, fields, fields, `${ctx}.data[${i}]`);
\t\tif (!isId(d.id) || !isHash(d.txid) || !isMoney(d.amount_piconero)) fail(`${ctx}.data[${i}]`, 'invalid id/txid/amount');
\t\tif (!['pending', 'credited', 'reversed', 'locked'].includes(String(d.status))) fail(`${ctx}.data[${i}].status`, 'invalid status');
\t}
\tif (v.next_cursor !== null && typeof v.next_cursor !== 'string') fail(`${ctx}.next_cursor`, 'expected string|null');
\treturn v as unknown as DepositPage;
}

export function assertLedgerPage(v: unknown, ctx = 'LedgerPage'): LedgerPage {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tassertKeys(v, ['data', 'next_cursor'], ['data', 'next_cursor'], ctx);
\tif (!Array.isArray(v.data)) fail(`${ctx}.data`, 'expected array');
\tfor (let i = 0; i < v.data.length; i++) {
\t\tconst row = v.data[i];
\t\tif (!isRecord(row)) fail(`${ctx}.data[${i}]`, 'expected object');
\t\tconst fields = ['id', 'kind', 'request_id', 'amount_piconero', 'balance_after_piconero', 'created_at', 'reference_id'];
\t\tassertKeys(row, fields, fields, `${ctx}.data[${i}]`);
\t\tif (!isSignedMoney(row.amount_piconero) || !isMoney(row.balance_after_piconero)) fail(`${ctx}.data[${i}]`, 'invalid decimal money');
\t}
\tif (v.next_cursor !== null && typeof v.next_cursor !== 'string') fail(`${ctx}.next_cursor`, 'expected string|null');
\treturn v as unknown as LedgerPage;
}

export function assertPayoutSettings(v: unknown, ctx = 'PayoutSettings'): PayoutSettings {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tconst fields = ['address', 'network', 'minimum_piconero', 'changed_at', 'eligible_after'];
\tassertKeys(v, fields, fields, ctx);
\tif (v.address !== null && typeof v.address !== 'string') fail(`${ctx}.address`, 'expected string|null');
\tif (!['stagenet', 'mainnet'].includes(String(v.network))) fail(`${ctx}.network`, 'invalid network');
\tif (!isMoney(v.minimum_piconero)) fail(`${ctx}.minimum_piconero`, 'invalid money');
\treturn v as unknown as PayoutSettings;
}

export function assertPayoutPage(v: unknown, ctx = 'PayoutPage'): PayoutPage {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tassertKeys(v, ['data', 'next_cursor'], ['data', 'next_cursor'], ctx);
\tif (!Array.isArray(v.data)) fail(`${ctx}.data`, 'expected array');
\tfor (let i = 0; i < v.data.length; i++) {
\t\tconst p = v.data[i];
\t\tif (!isRecord(p)) fail(`${ctx}.data[${i}]`, 'expected object');
\t\tconst fields = ['id', 'amount_piconero', 'status', 'txids', 'created_at', 'updated_at', 'hold_reason'];
\t\tassertKeys(p, fields, fields, `${ctx}.data[${i}]`);
\t\tif (!isId(p.id) || !isMoney(p.amount_piconero)) fail(`${ctx}.data[${i}]`, 'invalid id/amount');
\t\tif (!['queued', 'prepared', 'relaying', 'broadcast', 'confirmed', 'unknown', 'failed'].includes(String(p.status))) fail(`${ctx}.data[${i}].status`, 'invalid payout status');
\t\tif (!Array.isArray(p.txids) || !p.txids.every((t) => isHash(t))) fail(`${ctx}.data[${i}].txids`, 'invalid txids');
\t}
\tif (v.next_cursor !== null && typeof v.next_cursor !== 'string') fail(`${ctx}.next_cursor`, 'expected string|null');
\treturn v as unknown as PayoutPage;
}

export function assertUsageRow(v: unknown, ctx = 'UsageRow'): UsageRow {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tconst allowed = ['request_id', 'api_key_id', 'model_id', 'status', 'input_tokens', 'output_tokens', 'charged_piconero', 'billable', 'tokenization_verified', 'billing_note', 'latency_ms', 'created_at', 'finished_at'];
\tconst req = ['request_id', 'model_id', 'status', 'input_tokens', 'output_tokens', 'charged_piconero', 'latency_ms', 'created_at', 'finished_at'];
\tassertKeys(v, allowed, req, ctx);
\tif (!isId(v.request_id)) fail(`${ctx}.request_id`, 'expected UUIDv4');
\tif (!isModelSlug(v.model_id)) fail(`${ctx}.model_id`, 'invalid slug');
\tif (!['accepted', 'running', 'settled', 'refunded', 'cancelled', 'recovering', 'completed'].includes(String(v.status))) fail(`${ctx}.status`, 'invalid status');
\tif (v.charged_piconero !== null && !isMoney(v.charged_piconero)) fail(`${ctx}.charged_piconero`, 'invalid money');
\tif (v.billable !== undefined && typeof v.billable !== 'boolean') fail(`${ctx}.billable`, 'expected boolean');
\tif (v.tokenization_verified !== undefined && typeof v.tokenization_verified !== 'boolean') fail(`${ctx}.tokenization_verified`, 'expected boolean');
\tif (!isTimestamp(v.created_at)) fail(`${ctx}.created_at`, 'invalid timestamp');
\tif (v.finished_at !== null && !isTimestamp(v.finished_at)) fail(`${ctx}.finished_at`, 'invalid timestamp');
\treturn v as unknown as UsageRow;
}

export function assertUsagePage(v: unknown, ctx = 'UsagePage'): UsagePage {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tassertKeys(v, ['data', 'next_cursor'], ['data', 'next_cursor'], ctx);
\tif (!Array.isArray(v.data)) fail(`${ctx}.data`, 'expected array');
\tv.data.forEach((r, i) => assertUsageRow(r, `${ctx}.data[${i}]`));
\tif (v.next_cursor !== null && typeof v.next_cursor !== 'string') fail(`${ctx}.next_cursor`, 'expected string|null');
\treturn v as unknown as UsagePage;
}

export function assertAnalytics(v: unknown, ctx = 'Analytics'): Analytics {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tassertKeys(v, ['from', 'to', 'bucket', 'buckets'], ['from', 'to', 'bucket', 'buckets'], ctx);
\tif (!isTimestamp(v.from) || !isTimestamp(v.to)) fail(ctx, 'invalid from/to');
\tif (!['hour', 'day'].includes(String(v.bucket))) fail(`${ctx}.bucket`, 'invalid bucket');
\tif (!Array.isArray(v.buckets)) fail(`${ctx}.buckets`, 'expected array');
\tfor (let i = 0; i < v.buckets.length; i++) {
\t\tconst b = v.buckets[i];
\t\tif (!isRecord(b)) fail(`${ctx}.buckets[${i}]`, 'expected object');
\t\tconst fields = ['start', 'requests', 'input_tokens', 'output_tokens', 'spend_piconero', 'p50_latency_ms', 'p95_latency_ms', 'successes', 'failures'];
\t\tassertKeys(b, fields, fields, `${ctx}.buckets[${i}]`);
\t\tif (!isMoney(b.spend_piconero)) fail(`${ctx}.buckets[${i}].spend_piconero`, 'invalid money');
\t}
\treturn v as unknown as Analytics;
}

export function assertLiveTicket(v: unknown, ctx = 'LiveTicket'): LiveTicket {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tassertKeys(v, ['ticket', 'expires_at'], ['ticket', 'expires_at'], ctx);
\tif (typeof v.ticket !== 'string' || v.ticket.length < 32) fail(`${ctx}.ticket`, 'invalid ticket');
\tif (!isTimestamp(v.expires_at)) fail(`${ctx}.expires_at`, 'invalid timestamp');
\treturn v as unknown as LiveTicket;
}

export function assertTOTPSetupResponse(v: unknown, ctx = 'TOTPSetupResponse'): TOTPSetupResponse {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tassertKeys(v, ['setup_id', 'otpauth_uri', 'expires_at'], ['setup_id', 'otpauth_uri', 'expires_at'], ctx);
\tif (!isId(v.setup_id)) fail(`${ctx}.setup_id`, 'expected UUIDv4');
\tif (typeof v.otpauth_uri !== 'string' || !v.otpauth_uri.startsWith('otpauth://totp/')) fail(`${ctx}.otpauth_uri`, 'invalid otpauth URI');
\tif (!isTimestamp(v.expires_at)) fail(`${ctx}.expires_at`, 'invalid timestamp');
\treturn v as unknown as TOTPSetupResponse;
}

export function assertStepUpResponse(v: unknown, ctx = 'StepUpResponse'): StepUpResponse {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tassertKeys(v, ['step_up_token', 'expires_at'], ['step_up_token', 'expires_at'], ctx);
\tif (typeof v.step_up_token !== 'string' || v.step_up_token.length < 32) fail(`${ctx}.step_up_token`, 'invalid token');
\tif (!isTimestamp(v.expires_at)) fail(`${ctx}.expires_at`, 'invalid timestamp');
\treturn v as unknown as StepUpResponse;
}

export function assertErrorResponse(v: unknown, ctx = 'ErrorResponse'): ErrorResponse {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tassertKeys(v, ['error', 'request_id', 'original_request_id'], ['error', 'request_id'], ctx);
\tif (!isRecord(v.error)) fail(`${ctx}.error`, 'expected object');
\tassertKeys(v.error, ['message', 'type', 'param', 'code'], ['message', 'type', 'param', 'code'], `${ctx}.error`);
\tif (!C2_ERROR_TYPES.includes(v.error.type as (typeof C2_ERROR_TYPES)[number])) fail(`${ctx}.error.type`, 'unknown error type');
\tif (!C2_ERROR_CODES.includes(v.error.code as (typeof C2_ERROR_CODES)[number])) fail(`${ctx}.error.code`, 'unknown error code');
\tif (typeof v.request_id !== 'string' || !UUID_ANY_RE.test(v.request_id)) fail(`${ctx}.request_id`, 'expected uuid');
\treturn v as unknown as ErrorResponse;
}

export function assertLiveFrame(v: unknown, ctx = 'WsLiveFrame'): WsLiveVariant | WsErrorVariant {
\tif (!isRecord(v)) fail(ctx, 'expected object');
\tassertKeys(v, ['v', 'type', 'message_id', 'request_id', 'session_id', 'seq', 'sent_at', 'payload', 'error'], ['v', 'type', 'message_id', 'request_id', 'session_id', 'seq', 'sent_at', 'payload', 'error'], ctx);
\tif (v.v !== 1) fail(`${ctx}.v`, 'expected v=1');
\tif (typeof v.type !== 'string' || !(C4_LIVE_MESSAGE_TYPES as readonly string[]).includes(v.type)) fail(`${ctx}.type`, `forbidden or unknown live message type: ${String(v.type)}`);
\tif (!isId(v.message_id)) fail(`${ctx}.message_id`, 'expected UUIDv4');
\tif (v.request_id !== null && !isId(v.request_id)) fail(`${ctx}.request_id`, 'expected UUIDv4|null');
\tif (v.type === 'live.auth') {
\t\tif (v.session_id !== null) fail(`${ctx}.session_id`, 'live.auth requires null session_id');
\t} else if (v.type !== 'error' && !isId(v.session_id)) {
\t\tfail(`${ctx}.session_id`, 'expected UUIDv4');
\t}
\tif (!Number.isInteger(v.seq) || (v.seq as number) < 1) fail(`${ctx}.seq`, 'expected seq >= 1');
\tif (!isTimestamp(v.sent_at)) fail(`${ctx}.sent_at`, 'expected timestamp');
\tif (!isRecord(v.payload)) fail(`${ctx}.payload`, 'expected object');
\tif (v.type === 'live.ready') {
\t\tassertKeys(v.payload, ['session_id', 'account_id', 'heartbeat_interval_ms'], ['session_id', 'account_id', 'heartbeat_interval_ms'], `${ctx}.payload`);
\t\tif (!isId(v.payload.session_id) || !isId(v.payload.account_id) || v.payload.heartbeat_interval_ms !== 15000) fail(`${ctx}.payload`, 'invalid live.ready');
\t} else if (v.type === 'live.event') {
\t\tassertKeys(v.payload, ['event_id', 'topic', 'resource_id', 'revision', 'action'], ['event_id', 'topic', 'resource_id', 'revision', 'action'], `${ctx}.payload`);
\t\tif (typeof v.payload.event_id !== 'string' || !v.payload.event_id) fail(`${ctx}.payload.event_id`, 'invalid event_id');
\t\tif (!['nodes', 'usage', 'billing'].includes(String(v.payload.topic))) fail(`${ctx}.payload.topic`, 'invalid topic');
\t\tif (!isId(v.payload.resource_id)) fail(`${ctx}.payload.resource_id`, 'expected UUIDv4');
\t\tif (!Number.isInteger(v.payload.revision) || (v.payload.revision as number) < 1) fail(`${ctx}.payload.revision`, 'expected >=1');
\t\tif (v.payload.action !== 'invalidate') fail(`${ctx}.payload.action`, 'expected invalidate');
\t} else if (v.type === 'live.resync') {
\t\tassertKeys(v.payload, ['reason'], ['reason'], `${ctx}.payload`);
\t\tif (!['cursor_expired', 'gap', 'slow_consumer'].includes(String(v.payload.reason))) fail(`${ctx}.payload.reason`, 'invalid resync reason');
\t} else if (v.type === 'live.ping' || v.type === 'live.pong') {
\t\tassertKeys(v.payload, ['time'], ['time'], `${ctx}.payload`);
\t\tif (!isTimestamp(v.payload.time)) fail(`${ctx}.payload.time`, 'invalid time');
\t}
\treturn v as unknown as WsLiveVariant | WsErrorVariant;
}
"""
    out.append(validator_block.lstrip("\n"))
    return "\n".join(out) + "\n"


# ---------------------------------------------------------------------------
# Go Generator (contracts/generated/go)
# ---------------------------------------------------------------------------

def render_go_mod() -> str:
    return """module github.com/johnlrt/deliciouscow/contracts/generated/go

go 1.24.3
"""


def render_go_contracts() -> str:
    return """// Code generated by scripts/contracts_gen.py from contracts/{openapi.yaml,ws/v1.schema.json,internal/tokenizer.schema.json}.
// DO NOT EDIT MANUALLY. Run `make contracts-check` to verify or `make contracts-gen` to regenerate.

package contracts

import (
\t"bytes"
\t"encoding/json"
\t"errors"
\t"fmt"
\t"io"
\t"math"
\t"regexp"
\t"strconv"
\t"strings"
)

const (
\tPrivacyNoticeVersion = "privacy-v1"
\tPrivacyNoticeText    = "Community nodes receive prompts in plaintext and can copy them. Cordova cannot technically prevent this on consumer hardware. Do not submit secrets or data you cannot disclose to the serving node. A small disclosed verification sample may also reach a second community node."

\tMaxBodyBytes        = 1 << 20
\tMaxWSFrameBytes     = 1 << 20
\tMaxDeltaTextBytes   = 16384
\tHeartbeatIntervalMS = 15000
\tHeartbeatTimeoutMS  = 45000
\tMaxPiconero         = int64(9000000000000000000)
)

const (
\tErrTypeInvalidRequest = "invalid_request_error"
\tErrTypeAuthentication = "authentication_error"
\tErrTypePermission     = "permission_error"
\tErrTypeRateLimit      = "rate_limit_error"
\tErrTypeServer         = "server_error"
)

const (
\tErrCodeInvalidRequest       = "invalid_request"
\tErrCodeUnsupportedParameter = "unsupported_parameter"
\tErrCodeUnauthenticated      = "unauthenticated"
\tErrCodeForbidden            = "forbidden"
\tErrCodeCSRFFailed           = "csrf_failed"
\tErrCodeNotFound             = "not_found"
\tErrCodeConflict             = "conflict"
\tErrCodeInsufficientFunds    = "insufficient_funds"
\tErrCodeSpendCapExceeded     = "spend_cap_exceeded"
\tErrCodeRateLimited          = "rate_limited"
\tErrCodeModelNotFound        = "model_not_found"
\tErrCodeModelWarming         = "model_warming"
\tErrCodeNoCapacity           = "no_capacity"
\tErrCodeNodeFailed           = "node_failed"
\tErrCodeTimeout              = "timeout"
\tErrCodeStorageUnavailable   = "storage_unavailable"
\tErrCodeTokenizerUnavailable = "tokenizer_unavailable"
\tErrCodeWalletUnavailable    = "wallet_unavailable"
\tErrCodeReplayUnavailable    = "replay_unavailable"
\tErrCodeVerificationRequired = "verification_required"
\tErrCodeEnrollmentPending    = "enrollment_pending"
)

var (
\tuuidV4Re      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
\thashRe        = regexp.MustCompile(`^[0-9a-f]{64}$`)
\tmoneyRe       = regexp.MustCompile(`^(?:0|[1-9][0-9]{0,17}|[1-8][0-9]{18}|90{18})$`)
\tsignedMoneyRe = regexp.MustCompile(`^(?:0|-?[1-9][0-9]{0,17}|-?[1-8][0-9]{18}|-?90{18})$`)
\tmodelSlugRe   = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
)

// Money is a canonical unsigned decimal string representing piconero capped at 9e18.
type Money string

func ParseMoney(s string) (Money, error) {
\tif !moneyRe.MatchString(s) {
\t\treturn "", fmt.Errorf("invalid canonical piconero string: %q", s)
\t}
\treturn Money(s), nil
}

func FormatMoney(v int64) (Money, error) {
\tif v < 0 || v > MaxPiconero {
\t\treturn "", fmt.Errorf("piconero out of range: %d", v)
\t}
\treturn Money(strconv.FormatInt(v, 10)), nil
}

func (m Money) Int64() (int64, error) {
\tif !moneyRe.MatchString(string(m)) {
\t\treturn 0, fmt.Errorf("invalid money value %q", string(m))
\t}
\tv, err := strconv.ParseInt(string(m), 10, 64)
\tif err != nil || v < 0 || v > MaxPiconero {
\t\treturn 0, fmt.Errorf("money overflow: %q", string(m))
\t}
\treturn v, nil
}

func (m *Money) UnmarshalJSON(data []byte) error {
\tvar s string
\tif err := json.Unmarshal(data, &s); err != nil {
\t\treturn errors.New("money must be a canonical decimal JSON string")
\t}
\tparsed, err := ParseMoney(s)
\tif err != nil {
\t\treturn err
\t}
\t*m = parsed
\treturn nil
}

func (m Money) MarshalJSON() ([]byte, error) {
\tif !moneyRe.MatchString(string(m)) {
\t\tif string(m) == "" {
\t\t\treturn json.Marshal("0")
\t\t}
\t\treturn nil, fmt.Errorf("invalid money string %q", string(m))
\t}
\treturn json.Marshal(string(m))
}

// SignedMoney is a canonical signed decimal string for ledger postings (-0 forbidden).
type SignedMoney string

func ParseSignedMoney(s string) (SignedMoney, error) {
\tif !signedMoneyRe.MatchString(s) {
\t\treturn "", fmt.Errorf("invalid signed piconero string: %q", s)
\t}
\treturn SignedMoney(s), nil
}

func (m *SignedMoney) UnmarshalJSON(data []byte) error {
\tvar s string
\tif err := json.Unmarshal(data, &s); err != nil {
\t\treturn errors.New("signed money must be a canonical decimal JSON string")
\t}
\tparsed, err := ParseSignedMoney(s)
\tif err != nil {
\t\treturn err
\t}
\t*m = parsed
\treturn nil
}

// Hash is a lowercase 64-char SHA-256 hex digest.
type Hash string

func ParseHash(s string) (Hash, error) {
\tif !hashRe.MatchString(s) {
\t\treturn "", fmt.Errorf("invalid sha256 hash: %q", s)
\t}
\treturn Hash(s), nil
}

// ID is a lowercase UUIDv4 string.
type ID string

func ParseID(s string) (ID, error) {
\tif !uuidV4Re.MatchString(s) {
\t\treturn "", fmt.Errorf("invalid UUIDv4: %q", s)
\t}
\treturn ID(s), nil
}

func IsValidModelSlug(s string) bool {
\treturn len(s) >= 1 && len(s) <= 128 && modelSlugRe.MatchString(s)
}

// CheckedAdd64 performs overflow-checked int64 addition.
func CheckedAdd64(a, b int64) (int64, error) {
\tif (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
\t\treturn 0, errors.New("int64 overflow")
\t}
\treturn a + b, nil
}

// ValidateNoDuplicateKeys rejects any JSON document containing duplicate object keys at any nesting level.
func ValidateNoDuplicateKeys(raw []byte) error {
\tdec := json.NewDecoder(bytes.NewReader(raw))
\tdec.UseNumber()
\tif err := walkJSONValue(dec); err != nil {
\t\treturn err
\t}
\tif _, err := dec.Token(); err != io.EOF {
\t\treturn errors.New("trailing JSON data")
\t}
\treturn nil
}

func walkJSONValue(dec *json.Decoder) error {
\ttok, err := dec.Token()
\tif err != nil {
\t\treturn err
\t}
\tdelim, ok := tok.(json.Delim)
\tif !ok {
\t\treturn nil
\t}
\tswitch delim {
\tcase '{':
\t\tseen := make(map[string]struct{})
\t\tfor dec.More() {
\t\t\tktok, err := dec.Token()
\t\t\tif err != nil {
\t\t\t\treturn err
\t\t\t}
\t\t\tkey, ok := ktok.(string)
\t\t\tif !ok {
\t\t\t\treturn errors.New("expected JSON object key")
\t\t\t}
\t\t\tif _, exists := seen[key]; exists {
\t\t\t\treturn fmt.Errorf("duplicate JSON key: %q", key)
\t\t\t}
\t\t\tseen[key] = struct{}{}
\t\t\tif err := walkJSONValue(dec); err != nil {
\t\t\t\treturn err
\t\t\t}
\t\t}
\t\tendTok, err := dec.Token()
\t\tif err != nil || endTok != json.Delim('}') {
\t\t\treturn errors.New("expected '}'")
\t\t}
\tcase '[':
\t\tfor dec.More() {
\t\t\tif err := walkJSONValue(dec); err != nil {
\t\t\t\treturn err
\t\t\t}
\t\t}
\t\tendTok, err := dec.Token()
\t\tif err != nil || endTok != json.Delim(']') {
\t\t\treturn errors.New("expected ']'")
\t\t}
\t}
\treturn nil
}

// DecodeStrictJSON enforces maxSize bytes, no duplicate keys, no unknown fields, and no trailing tokens.
func DecodeStrictJSON(raw []byte, maxSize int, dst any) error {
\tif maxSize > 0 && len(raw) > maxSize {
\t\treturn fmt.Errorf("payload exceeds %d bytes", maxSize)
\t}
\tif len(bytes.TrimSpace(raw)) == 0 {
\t\treturn errors.New("empty JSON body")
\t}
\tif err := ValidateNoDuplicateKeys(raw); err != nil {
\t\treturn err
\t}
\tdec := json.NewDecoder(bytes.NewReader(raw))
\tdec.DisallowUnknownFields()
\tif err := dec.Decode(dst); err != nil {
\t\treturn err
\t}
\tif tok, err := dec.Token(); err != io.EOF {
\t\t_ = tok
\t\treturn errors.New("unexpected trailing JSON token")
\t}
\treturn nil
}

// Canonical REST DTOs (C1/C2)

type Health struct {
\tStatus string `json:"status"`
}

type ReadyResponse struct {
\tStatus string `json:"status"`
\tReady  bool   `json:"ready"`
}

type Account struct {
\tID                   string `json:"id"`
\tUsername             string `json:"username"`
\tCreatedAt            string `json:"created_at"`
\tTOTPEnabled          bool   `json:"totp_enabled"`
\tPrivacyNoticeVersion string `json:"privacy_notice_version"`
}

type SessionView struct {
\tAccount       Account  `json:"account"`
\tCSRFToken     string   `json:"csrf_token"`
\tExpiresAt     string   `json:"expires_at"`
\tRecoveryCodes []string `json:"recovery_codes,omitempty"`
}

type ModelDefinition struct {
\tID                           string `json:"id"`
\tObject                       string `json:"object"`
\tCreated                      int64  `json:"created"`
\tOwnedBy                      string `json:"owned_by"`
\tContextTokens                int    `json:"context_tokens"`
\tMaxOutputTokens              int    `json:"max_output_tokens"`
\tInputRatePiconeroPerMillion  Money  `json:"input_rate_piconero_per_million"`
\tOutputRatePiconeroPerMillion Money  `json:"output_rate_piconero_per_million"`
\tOwnerShareBps                int    `json:"owner_share_bps"`
\tPriceVersion                 string `json:"price_version"`
}

type CatalogManifest struct {
\tModel              ModelDefinition `json:"model"`
\tArtifactURL        string          `json:"artifact_url"`
\tArtifactSHA256     Hash            `json:"artifact_sha256"`
\tArtifactSizeBytes  int64           `json:"artifact_size_bytes"`
\tTokenizerSHA256    Hash            `json:"tokenizer_sha256"`
\tTemplateSHA256     Hash            `json:"template_sha256"`
\tLlamaCommit        string          `json:"llama_commit"`
\tAddBOS             bool            `json:"add_bos"`
\tMinMemoryBytes     int64           `json:"min_memory_bytes"`
\tMemoryPerSlotBytes int64           `json:"memory_per_slot_bytes"`
\tLicenseSPDX        string          `json:"license_spdx"`
\tVersion            string          `json:"version"`
\tSignature          string          `json:"signature"`
}

type Model struct {
\tID                           string `json:"id"`
\tObject                       string `json:"object"`
\tCreated                      int64  `json:"created"`
\tOwnedBy                      string `json:"owned_by"`
\tContextTokens                int    `json:"context_tokens"`
\tMaxOutputTokens              int    `json:"max_output_tokens"`
\tAvailability                 string `json:"availability"`
\tInputRatePiconeroPerMillion  Money  `json:"input_rate_piconero_per_million"`
\tOutputRatePiconeroPerMillion Money  `json:"output_rate_piconero_per_million"`
\tOwnerShareBps                int    `json:"owner_share_bps"`
\tPriceVersion                 string `json:"price_version"`
}

type ModelList struct {
\tObject string  `json:"object"`
\tData   []Model `json:"data"`
}

type ApiKey struct {
\tID                    string   `json:"id"`
\tName                  string   `json:"name"`
\tPrefix                string   `json:"prefix"`
\tPermissions           []string `json:"permissions"`
\tModelIDs              []string `json:"model_ids"`
\tDailySpendCapPiconero Money    `json:"daily_spend_cap_piconero"`
\tCreatedAt             string   `json:"created_at"`
\tLastUsedAt            *string  `json:"last_used_at"`
\tRevokedAt             *string  `json:"revoked_at"`
}

type Hardware struct {
\tPlatform               string  `json:"platform"`
\tArch                   string  `json:"arch"`
\tBackend                string  `json:"backend"`
\tGPUName                *string `json:"gpu_name"`
\tReportedTotalVRAMBytes uint64  `json:"reported_total_vram_bytes"`
\tReportedFreeVRAMBytes  uint64  `json:"reported_free_vram_bytes"`
\tRAMBytes               uint64  `json:"ram_bytes"`
}

type NodeModel struct {
\tModelID               string `json:"model_id"`
\tState                 string `json:"state"`
\tActiveSlots           int    `json:"active_slots"`
\tMaxSlots              int    `json:"max_slots"`
\tVerifiedCapacityBytes uint64 `json:"verified_capacity_bytes"`
\tUpdatedAt             string `json:"updated_at"`
}

type Node struct {
\tID                        string      `json:"id"`
\tName                      string      `json:"name"`
\tStatus                    string      `json:"status"`
\tRank                      *int        `json:"rank"`
\tRankUpdatedAt             *string     `json:"rank_updated_at"`
\tHardware                  *Hardware   `json:"hardware"`
\tVerifiedCapacityBytes     *uint64     `json:"verified_capacity_bytes"`
\tMeasuredTokensPerSecond   *float64    `json:"measured_tokens_per_second"`
\tLatencyMS                 *uint64     `json:"latency_ms"`
\tUptimeRatio               *float64    `json:"uptime_ratio"`
\tSuccessRatio              *float64    `json:"success_ratio"`
\tLastSeenAt                *string     `json:"last_seen_at"`
\tModels                    []NodeModel `json:"models"`
\tEarningsPendingPiconero   *Money      `json:"earnings_pending_piconero"`
\tEarningsAvailablePiconero *Money      `json:"earnings_available_piconero"`
\tHoldUntil                 *string     `json:"hold_until"`
}

type NodePage struct {
\tData       []Node  `json:"data"`
\tNextCursor *string `json:"next_cursor"`
}

type Balance struct {
\tAvailablePiconero         Money  `json:"available_piconero"`
\tReservedPiconero          Money  `json:"reserved_piconero"`
\tEarningsPendingPiconero   Money  `json:"earnings_pending_piconero"`
\tEarningsAvailablePiconero Money  `json:"earnings_available_piconero"`
\tPayoutReservedPiconero    Money  `json:"payout_reserved_piconero"`
\tCurrency                  string `json:"currency"`
\tUpdatedAt                 string `json:"updated_at"`
}

type DepositAddress struct {
\tAddress               string `json:"address"`
\tNetwork               string `json:"network"`
\tConfirmationsRequired int    `json:"confirmations_required"`
\tURI                   string `json:"uri"`
\tCreatedAt             string `json:"created_at"`
}

type Deposit struct {
\tID             string  `json:"id"`
\tTxID           Hash    `json:"txid"`
\tAmountPiconero Money   `json:"amount_piconero"`
\tConfirmations  int     `json:"confirmations"`
\tStatus         string  `json:"status"`
\tObservedAt     string  `json:"observed_at"`
\tCreditedAt     *string `json:"credited_at"`
}

type DepositPage struct {
\tData       []Deposit `json:"data"`
\tNextCursor *string   `json:"next_cursor"`
}

type LedgerView struct {
\tID                   string      `json:"id"`
\tKind                 string      `json:"kind"`
\tRequestID            *string     `json:"request_id"`
\tAmountPiconero       SignedMoney `json:"amount_piconero"`
\tBalanceAfterPiconero Money       `json:"balance_after_piconero"`
\tCreatedAt            string      `json:"created_at"`
\tReferenceID          string      `json:"reference_id"`
}

type LedgerPage struct {
\tData       []LedgerView `json:"data"`
\tNextCursor *string      `json:"next_cursor"`
}

type PayoutSettings struct {
\tAddress         *string `json:"address"`
\tNetwork         string  `json:"network"`
\tMinimumPiconero Money   `json:"minimum_piconero"`
\tChangedAt       *string `json:"changed_at"`
\tEligibleAfter   *string `json:"eligible_after"`
}

type Payout struct {
\tID             string  `json:"id"`
\tAmountPiconero Money   `json:"amount_piconero"`
\tStatus         string  `json:"status"`
\tTxIDs          []Hash  `json:"txids"`
\tCreatedAt      string  `json:"created_at"`
\tUpdatedAt      string  `json:"updated_at"`
\tHoldReason     *string `json:"hold_reason"`
}

type PayoutPage struct {
\tData       []Payout `json:"data"`
\tNextCursor *string  `json:"next_cursor"`
}

type UsageRow struct {
\tRequestID            string  `json:"request_id"`
\tAPIKeyID             *string `json:"api_key_id,omitempty"`
\tModelID              string  `json:"model_id"`
\tStatus               string  `json:"status"`
\tInputTokens          int     `json:"input_tokens"`
\tOutputTokens         int     `json:"output_tokens"`
\tChargedPiconero      *Money  `json:"charged_piconero"`
\tBillable             *bool   `json:"billable,omitempty"`
\tTokenizationVerified *bool   `json:"tokenization_verified,omitempty"`
\tBillingNote          *string `json:"billing_note,omitempty"`
\tLatencyMS            *int64  `json:"latency_ms"`
\tCreatedAt            string  `json:"created_at"`
\tFinishedAt           *string `json:"finished_at"`
}

type UsagePage struct {
\tData       []UsageRow `json:"data"`
\tNextCursor *string    `json:"next_cursor"`
}

type AnalyticsBucket struct {
\tStart         string `json:"start"`
\tRequests      int    `json:"requests"`
\tInputTokens   int64  `json:"input_tokens"`
\tOutputTokens  int64  `json:"output_tokens"`
\tSpendPiconero Money  `json:"spend_piconero"`
\tP50LatencyMS  *int64 `json:"p50_latency_ms"`
\tP95LatencyMS  *int64 `json:"p95_latency_ms"`
\tSuccesses     int    `json:"successes"`
\tFailures      int    `json:"failures"`
}

type Analytics struct {
\tFrom    string            `json:"from"`
\tTo      string            `json:"to"`
\tBucket  string            `json:"bucket"`
\tBuckets []AnalyticsBucket `json:"buckets"`
}

type LiveTicket struct {
\tTicket    string `json:"ticket"`
\tExpiresAt string `json:"expires_at"`
}

type ErrorDetail struct {
\tMessage string  `json:"message"`
\tType    string  `json:"type"`
\tParam   *string `json:"param"`
\tCode    string  `json:"code"`
}

type ErrorResponse struct {
\tError             ErrorDetail `json:"error"`
\tRequestID         string      `json:"request_id"`
\tOriginalRequestID *string     `json:"original_request_id,omitempty"`
}

// WebSocket v1 C3/C4 Envelope and Payloads

type WsError struct {
\tCode      string `json:"code"`
\tMessage   string `json:"message"`
\tRetryable bool   `json:"retryable"`
}

type WsEnvelope struct {
\tV         int             `json:"v"`
\tType      string          `json:"type"`
\tMessageID string          `json:"message_id"`
\tRequestID *string         `json:"request_id"`
\tSessionID *string         `json:"session_id"`
\tSeq       uint32          `json:"seq"`
\tSentAt    string          `json:"sent_at"`
\tPayload   json.RawMessage `json:"payload"`
\tError     *WsError        `json:"error"`
}

type WsHelloPayload struct {
\tNodeID           string   `json:"node_id"`
\tNodeVersion      string   `json:"node_version"`
\tProtocolVersions []int    `json:"protocol_versions"`
\tHardware         Hardware `json:"hardware"`
\tHWIDHash         string   `json:"hwid_hash"`
}

type WsWelcomePayload struct {
\tSessionID           string `json:"session_id"`
\tHeartbeatIntervalMS int    `json:"heartbeat_interval_ms"`
\tHeartbeatTimeoutMS  int    `json:"heartbeat_timeout_ms"`
\tCatalogVersion      string `json:"catalog_version"`
\tMaxFrameBytes       int    `json:"max_frame_bytes"`
\tConnectionExpiresAt string `json:"connection_expires_at"`
}

type WsHeartbeatPayload struct {
\tActiveLeases []string    `json:"active_leases"`
\tHardware     Hardware    `json:"hardware"`
\tModels       []NodeModel `json:"models"`
}

type WsHeartbeatAckPayload struct {
\tServerTime       string `json:"server_time"`
\tSessionExpiresAt string `json:"session_expires_at"`
}

type WsCatalogGetPayload struct {
\tKnownVersion *string `json:"known_version"`
}

type WsCatalogSnapshotPayload struct {
\tVersion string            `json:"version"`
\tModels  []CatalogManifest `json:"models"`
}

type WsModelRefPayload struct {
\tModelID        string `json:"model_id"`
\tCatalogVersion string `json:"catalog_version"`
}

type WsModelStatePayload struct {
\tModelID        string  `json:"model_id"`
\tState          string  `json:"state"`
\tArtifactSHA256 *string `json:"artifact_sha256"`
\tActiveSlots    int     `json:"active_slots"`
\tMaxSlots       int     `json:"max_slots"`
\tReasonCode     *string `json:"reason_code"`
}

type WsModelCommandPayload struct {
\tModelID        string `json:"model_id"`
\tCatalogVersion string `json:"catalog_version"`
\tCommandID      string `json:"command_id"`
\tDeadlineAt     string `json:"deadline_at"`
}

type WsModelAcceptedPayload struct {
\tModelID   string `json:"model_id"`
\tCommandID string `json:"command_id"`
\tOperation string `json:"operation"`
}

type WsModelProgressPayload struct {
\tModelID        string `json:"model_id"`
\tCommandID      string `json:"command_id"`
\tPhase          string `json:"phase"`
\tCompletedBytes int64  `json:"completed_bytes"`
\tTotalBytes     int64  `json:"total_bytes"`
}

type WsModelReadyPayload struct {
\tModelID               string `json:"model_id"`
\tCommandID             string `json:"command_id"`
\tArtifactSHA256        string `json:"artifact_sha256"`
\tTokenizerSHA256       string `json:"tokenizer_sha256"`
\tTemplateSHA256        string `json:"template_sha256"`
\tMaxSlots              int    `json:"max_slots"`
\tVerifiedCapacityBytes uint64 `json:"verified_capacity_bytes"`
}

type WsModelRejectPayload struct {
\tModelID   string  `json:"model_id"`
\tCommandID *string `json:"command_id"`
\tCode      string  `json:"code"`
\tRetryable bool    `json:"retryable"`
}

type WsInferenceParameters struct {
\tTemperature float64  `json:"temperature"`
\tTopP        float64  `json:"top_p"`
\tStop        []string `json:"stop"`
\tSeed        *int64   `json:"seed"`
}

type WsInferenceStartPayload struct {
\tAttemptID            string                `json:"attempt_id"`
\tLeaseID              string                `json:"lease_id"`
\tModelID              string                `json:"model_id"`
\tCatalogVersion       string                `json:"catalog_version"`
\tInputTokenIDs        []int                 `json:"input_token_ids"`
\tInputTokens          int                   `json:"input_tokens"`
\tTokenizationVerified bool                  `json:"tokenization_verified"`
\tMaxTokens            int                   `json:"max_tokens"`
\tParameters           WsInferenceParameters `json:"parameters"`
\tDeadlineAt           string                `json:"deadline_at"`
\tKind                 string                `json:"kind"`
}

type WsAttemptLeasePayload struct {
\tAttemptID string `json:"attempt_id"`
\tLeaseID   string `json:"lease_id"`
}

type WsInferenceDeltaPayload struct {
\tAttemptID  string `json:"attempt_id"`
\tLeaseID    string `json:"lease_id"`
\tChunkIndex int    `json:"chunk_index"`
\tText       string `json:"text"`
}

type WsInferenceCompletePayload struct {
\tAttemptID           string `json:"attempt_id"`
\tLeaseID             string `json:"lease_id"`
\tLastChunkIndex      *int   `json:"last_chunk_index"`
\tFinishReason        string `json:"finish_reason"`
\tClaimedInputTokens  int    `json:"claimed_input_tokens"`
\tClaimedOutputTokens int    `json:"claimed_output_tokens"`
}

type WsInferenceCancelPayload struct {
\tAttemptID string `json:"attempt_id"`
\tLeaseID   string `json:"lease_id"`
\tReason    string `json:"reason"`
}

type WsBenchmarkLease struct {
\tSlotIndex int    `json:"slot_index"`
\tLeaseID   string `json:"lease_id"`
}

type WsBenchmarkStartPayload struct {
\tBenchmarkID         string             `json:"benchmark_id"`
\tModelID             string             `json:"model_id"`
\tCatalogVersion      string             `json:"catalog_version"`
\tInputTokenIDs       []int              `json:"input_token_ids"`
\tMaxTokens           int                `json:"max_tokens"`
\tSeed                int64              `json:"seed"`
\tRequiredConcurrency int                `json:"required_concurrency"`
\tLeases              []WsBenchmarkLease `json:"leases"`
\tDeadlineAt          string             `json:"deadline_at"`
}

type WsBenchmarkDeltaPayload struct {
\tBenchmarkID string `json:"benchmark_id"`
\tSlotIndex   int    `json:"slot_index"`
\tLeaseID     string `json:"lease_id"`
\tChunkIndex  int    `json:"chunk_index"`
\tText        string `json:"text"`
}

type WsBenchmarkSlotResult struct {
\tSlotIndex           int    `json:"slot_index"`
\tLeaseID             string `json:"lease_id"`
\tClaimedOutputTokens int    `json:"claimed_output_tokens"`
\tFinishReason        string `json:"finish_reason"`
}

type WsBenchmarkResultPayload struct {
\tBenchmarkID           string                  `json:"benchmark_id"`
\tSlots                 []WsBenchmarkSlotResult `json:"slots"`
\tReportedPeakVRAMBytes uint64                  `json:"reported_peak_vram_bytes"`
\tCompletedSlots        int                     `json:"completed_slots"`
}

type WsDrainPayload struct {
\tDeadlineAt string `json:"deadline_at"`
\tReason     string `json:"reason"`
}

type WsLeaseListPayload struct {
\tActiveLeases []string `json:"active_leases"`
}

type WsGoodbyePayload struct {
\tReason       string   `json:"reason"`
\tActiveLeases []string `json:"active_leases"`
}

type WsErrorPayload struct {
\tOperationType string  `json:"operation_type"`
\tAttemptID     *string `json:"attempt_id"`
\tLeaseID       *string `json:"lease_id"`
\tCommandID     *string `json:"command_id"`
}

type WsLiveAuthPayload struct {
\tTicket string `json:"ticket"`
}

type WsLiveReadyPayload struct {
\tSessionID           string `json:"session_id"`
\tAccountID           string `json:"account_id"`
\tHeartbeatIntervalMS int    `json:"heartbeat_interval_ms"`
}

type WsLiveSubscribePayload struct {
\tTopics      []string `json:"topics"`
\tLastEventID *string  `json:"last_event_id"`
}

type WsLiveEventPayload struct {
\tEventID    string `json:"event_id"`
\tTopic      string `json:"topic"`
\tResourceID string `json:"resource_id"`
\tRevision   int64  `json:"revision"`
\tAction     string `json:"action"`
}

type WsLiveResyncPayload struct {
\tReason string `json:"reason"`
}

type WsLiveTimePayload struct {
\tTime string `json:"time"`
}

// Tokenizer C9 Internal DTOs

type TokenizerMessage struct {
\tRole    string `json:"role"`
\tContent string `json:"content"`
}

type TokenizerPrepareRequest struct {
\tModelID        string             `json:"model_id"`
\tCatalogVersion string             `json:"catalog_version"`
\tMessages       []TokenizerMessage `json:"messages"`
}

type TokenizerPrepareResponse struct {
\tInputTokenIDs   []int  `json:"input_token_ids"`
\tInputTokens     int    `json:"input_tokens"`
\tContextTokens   int    `json:"context_tokens"`
\tTokenizerSHA256 string `json:"tokenizer_sha256"`
\tTemplateSHA256  string `json:"template_sha256"`
}

type TokenizerCountRequest struct {
\tModelID        string `json:"model_id"`
\tCatalogVersion string `json:"catalog_version"`
\tText           string `json:"text"`
}

type TokenizerCountResponse struct {
\tTokens int `json:"tokens"`
}

type TokenizerReady struct {
\tStatus         string   `json:"status"`
\tCatalogVersion *string  `json:"catalog_version"`
\tModels         []string `json:"models"`
}

func IsLiveMessageType(t string) bool {
\tswitch t {
\tcase "live.auth", "live.ready", "live.subscribe", "live.event", "live.resync", "live.ping", "live.pong", "error":
\t\treturn true
\tdefault:
\t\treturn false
\t}
}

func IsNodeMessageType(t string) bool {
\treturn !strings.HasPrefix(t, "live.") && t != ""
}
"""


def render_go_contracts_test() -> str:
    return """package contracts_test

import (
\t"encoding/json"
\t"testing"

\t"github.com/johnlrt/deliciouscow/contracts/generated/go"
)

func TestMoneyStrictnessAndBounds(t *testing.T) {
\tvalid := []string{"0", "1", "95", "999", "9007199254740993", "9000000000000000000"}
\tfor _, v := range valid {
\t\tvar m contracts.Money
\t\traw, _ := json.Marshal(v)
\t\tif err := json.Unmarshal(raw, &m); err != nil {
\t\t\tt.Fatalf("expected valid money %q, got err=%v", v, err)
\t\t}
\t\tif _, err := m.Int64(); err != nil {
\t\t\tt.Fatalf("expected Int64() success for %q: %v", v, err)
\t\t}
\t}

\tinvalidJSON := []string{"123", "0.5", `"-1"`, `"-0"`, `"01"`, `"9000000000000000001"`, `"1e5"`}
\tfor _, raw := range invalidJSON {
\t\tvar m contracts.Money
\t\tif err := json.Unmarshal([]byte(raw), &m); err == nil {
\t\t\tt.Fatalf("expected error unmarshaling invalid money %s", raw)
\t\t}
\t}

\tvar sm contracts.SignedMoney
\tif err := json.Unmarshal([]byte(`"-0"`), &sm); err == nil {
\t\tt.Fatalf("expected -0 rejection for SignedMoney")
\t}
\tif err := json.Unmarshal([]byte(`"-9500000000000"`), &sm); err != nil {
\t\tt.Fatalf("expected valid negative SignedMoney: %v", err)
\t}
}

func TestStrictJSONDuplicateKeys(t *testing.T) {
\tvar dst struct {
\t\tA int `json:"a"`
\t}
\tif err := contracts.DecodeStrictJSON([]byte(`{"a":1,"a":2}`), 1024, &dst); err == nil {
\t\tt.Fatalf("expected duplicate JSON key rejection")
\t}
\tif err := contracts.DecodeStrictJSON([]byte(`{"a":1,"b":2}`), 1024, &dst); err == nil {
\t\tt.Fatalf("expected unknown JSON field rejection")
\t}
\tif err := contracts.DecodeStrictJSON([]byte(`{"a":1} {"a":2}`), 1024, &dst); err == nil {
\t\tt.Fatalf("expected trailing JSON rejection")
\t}
\tif err := contracts.DecodeStrictJSON([]byte(`{"a":1}`), 1024, &dst); err != nil || dst.A != 1 {
\t\tt.Fatalf("expected valid strict JSON decode, got err=%v dst=%+v", err, dst)
\t}
}
"""


# ---------------------------------------------------------------------------
# Rust Generator (contracts/generated/rust)
# ---------------------------------------------------------------------------

def render_rust_cargo() -> str:
    return """[package]
name = "cordova-contracts"
version = "0.1.0"
edition = "2021"
publish = false

[dependencies]
serde = { version = "1.0", features = ["derive"] }
serde_json = "1.0"
thiserror = "1.0"
"""


def render_rust_lib() -> str:
    return """// Code generated by scripts/contracts_gen.py from contracts/{openapi.yaml,ws/v1.schema.json,internal/tokenizer.schema.json}.
// DO NOT EDIT MANUALLY. Run `make contracts-check` to verify or `make contracts-gen` to regenerate.

#![forbid(unsafe_code)]

use serde::{Deserialize, Deserializer, Serialize, Serializer};
use serde::de::DeserializeOwned;
use thiserror::Error;

pub const PRIVACY_NOTICE_VERSION: &str = "privacy-v1";
pub const MAX_WS_FRAME_BYTES: usize = 1_048_576;
pub const MAX_DELTA_TEXT_BYTES: usize = 16_384;
pub const HEARTBEAT_INTERVAL_MS: u64 = 15_000;
pub const HEARTBEAT_TIMEOUT_MS: u64 = 45_000;
pub const MAX_PICONERO: u64 = 9_000_000_000_000_000_000;
pub const MAX_JSON_DEPTH: usize = 128;

#[derive(Debug, Error)]
pub enum ContractError {
    #[error("invalid canonical money string")]
    InvalidMoney,
    #[error("invalid signed money string")]
    InvalidSignedMoney,
    #[error("invalid sha256 hash")]
    InvalidHash,
    #[error("duplicate json key: {0}")]
    DuplicateJsonKey(String),
    #[error("json nesting depth exceeded")]
    MaxDepthExceeded,
    #[error("json parse error: {0}")]
    Json(#[from] serde_json::Error),
}

#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub struct Money(String);

impl Money {
    pub fn parse(s: &str) -> Result<Self, ContractError> {
        if !is_canonical_unsigned_money(s) {
            return Err(ContractError::InvalidMoney);
        }
        Ok(Self(s.to_owned()))
    }

    pub fn from_u64(v: u64) -> Result<Self, ContractError> {
        if v > MAX_PICONERO {
            return Err(ContractError::InvalidMoney);
        }
        Ok(Self(v.to_string()))
    }

    pub fn as_u64(&self) -> Result<u64, ContractError> {
        self.0.parse::<u64>().map_err(|_| ContractError::InvalidMoney)
    }

    pub fn as_str(&self) -> &str {
        &self.0
    }
}

impl Serialize for Money {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.serialize_str(&self.0)
    }
}

impl<'de> Deserialize<'de> for Money {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        let s = String::deserialize(deserializer)?;
        Money::parse(&s).map_err(serde::de::Error::custom)
    }
}

#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub struct Hash(String);

impl Hash {
    pub fn parse(s: &str) -> Result<Self, ContractError> {
        if s.len() != 64 || !s.bytes().all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f')) {
            return Err(ContractError::InvalidHash);
        }
        Ok(Self(s.to_owned()))
    }

    pub fn as_str(&self) -> &str {
        &self.0
    }
}

impl Serialize for Hash {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.serialize_str(&self.0)
    }
}

impl<'de> Deserialize<'de> for Hash {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        let s = String::deserialize(deserializer)?;
        Hash::parse(&s).map_err(serde::de::Error::custom)
    }
}

pub fn is_canonical_unsigned_money(s: &str) -> bool {
    if s == "0" {
        return true;
    }
    let bytes = s.as_bytes();
    if bytes.is_empty() || bytes.len() > 19 || bytes[0] < b'1' || bytes[0] > b'9' {
        return false;
    }
    if !bytes.iter().all(|b| b.is_ascii_digit()) {
        return false;
    }
    match s.parse::<u64>() {
        Ok(v) => v <= MAX_PICONERO,
        Err(_) => false,
    }
}

pub fn is_canonical_signed_money(s: &str) -> bool {
    if s == "-0" {
        return false;
    }
    if let Some(rest) = s.strip_prefix('-') {
        rest != "0" && is_canonical_unsigned_money(rest)
    } else {
        is_canonical_unsigned_money(s)
    }
}

pub fn is_valid_uuid_v4(s: &str) -> bool {
    let b = s.as_bytes();
    if b.len() != 36 {
        return false;
    }
    for (i, &ch) in b.iter().enumerate() {
        if i == 8 || i == 13 || i == 18 || i == 23 {
            if ch != b'-' {
                return false;
            }
        } else if !matches!(ch, b'0'..=b'9' | b'a'..=b'f') {
            return false;
        }
    }
    b[14] == b'4' && matches!(b[19], b'8' | b'9' | b'a' | b'b')
}

/// Scans raw JSON text and rejects duplicate keys anywhere in any JSON object.
pub fn reject_duplicate_json_keys(raw: &str) -> Result<(), ContractError> {
    let bytes = raw.as_bytes();
    let mut idx = 0usize;
    skip_ws(bytes, &mut idx);
    scan_value(bytes, &mut idx, 0)?;
    skip_ws(bytes, &mut idx);
    if idx != bytes.len() {
        return Err(ContractError::InvalidMoney); // trailing bytes handled by serde_json as well
    }
    Ok(())
}

pub fn parse_strict_json_no_dups<T: DeserializeOwned>(raw: &str) -> Result<T, ContractError> {
    if let Err(e) = reject_duplicate_json_keys(raw) {
        if matches!(e, ContractError::DuplicateJsonKey(_)) {
            return Err(e);
        }
    }
    Ok(serde_json::from_str::<T>(raw)?)
}

fn skip_ws(b: &[u8], i: &mut usize) {
    while *i < b.len() && matches!(b[*i], b' ' | b'\\t' | b'\\r' | b'\\n') {
        *i += 1;
    }
}

fn scan_string(b: &[u8], i: &mut usize) -> Result<String, ()> {
    if *i >= b.len() || b[*i] != b'"' {
        return Err(());
    }
    let start = *i;
    *i += 1;
    while *i < b.len() {
        match b[*i] {
            b'\\\\' => {
                *i = i.saturating_add(2);
            }
            b'"' => {
                *i += 1;
                let slice = std::str::from_utf8(&b[start..*i]).map_err(|_| ())?;
                return serde_json::from_str::<String>(slice).map_err(|_| ());
            }
            _ => {
                *i += 1;
            }
        }
    }
    Err(())
}

fn scan_value(b: &[u8], i: &mut usize, depth: usize) -> Result<(), ContractError> {
    if depth > MAX_JSON_DEPTH {
        return Err(ContractError::MaxDepthExceeded);
    }
    skip_ws(b, i);
    if *i >= b.len() {
        return Ok(());
    }
    match b[*i] {
        b'{' => {
            *i += 1;
            skip_ws(b, i);
            let mut seen = std::collections::HashSet::new();
            if *i < b.len() && b[*i] == b'}' {
                *i += 1;
                return Ok(());
            }
            loop {
                skip_ws(b, i);
                let Ok(key) = scan_string(b, i) else {
                    return Ok(());
                };
                if !seen.insert(key.clone()) {
                    return Err(ContractError::DuplicateJsonKey(key));
                }
                skip_ws(b, i);
                if *i >= b.len() || b[*i] != b':' {
                    return Ok(());
                }
                *i += 1;
                scan_value(b, i, depth + 1)?;
                skip_ws(b, i);
                if *i < b.len() && b[*i] == b',' {
                    *i += 1;
                    continue;
                }
                if *i < b.len() && b[*i] == b'}' {
                    *i += 1;
                }
                break;
            }
            Ok(())
        }
        b'[' => {
            *i += 1;
            skip_ws(b, i);
            if *i < b.len() && b[*i] == b']' {
                *i += 1;
                return Ok(());
            }
            loop {
                scan_value(b, i, depth + 1)?;
                skip_ws(b, i);
                if *i < b.len() && b[*i] == b',' {
                    *i += 1;
                    continue;
                }
                if *i < b.len() && b[*i] == b']' {
                    *i += 1;
                }
                break;
            }
            Ok(())
        }
        b'"' => {
            let _ = scan_string(b, i);
            Ok(())
        }
        _ => {
            while *i < b.len() && !matches!(b[*i], b',' | b'}' | b']' | b' ' | b'\\t' | b'\\r' | b'\\n') {
                *i += 1;
            }
            Ok(())
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "lowercase")]
pub enum Platform {
    Linux,
    Windows,
    Macos,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum Arch {
    #[serde(rename = "x86_64")]
    X86_64,
    #[serde(rename = "aarch64")]
    Aarch64,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "lowercase")]
pub enum ComputeBackend {
    Cuda,
    Metal,
    Vulkan,
    Cpu,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct Hardware {
    pub platform: Platform,
    pub arch: Arch,
    pub backend: ComputeBackend,
    pub gpu_name: Option<String>,
    pub reported_total_vram_bytes: u64,
    pub reported_free_vram_bytes: u64,
    pub ram_bytes: u64,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum NodeModelState {
    Loaded,
    OnDisk,
    Absent,
    Downloading,
    Loading,
    Failed,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct NodeModel {
    pub model_id: String,
    pub state: NodeModelState,
    pub active_slots: u32,
    pub max_slots: u32,
    pub verified_capacity_bytes: u64,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct ModelDefinition {
    pub id: String,
    pub object: String,
    pub created: u64,
    pub owned_by: String,
    pub context_tokens: u32,
    pub max_output_tokens: u32,
    pub input_rate_piconero_per_million: Money,
    pub output_rate_piconero_per_million: Money,
    pub owner_share_bps: u32,
    pub price_version: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct CatalogManifest {
    pub model: ModelDefinition,
    pub artifact_url: String,
    pub artifact_sha256: Hash,
    pub artifact_size_bytes: u64,
    pub tokenizer_sha256: Hash,
    pub template_sha256: Hash,
    pub llama_commit: String,
    pub add_bos: bool,
    pub min_memory_bytes: u64,
    pub memory_per_slot_bytes: u64,
    pub license_spdx: String,
    pub version: String,
    pub signature: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct NodeError {
    pub code: String,
    pub message: String,
    pub retryable: bool,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct WsEnvelope {
    pub v: u8,
    #[serde(rename = "type")]
    pub msg_type: String,
    pub message_id: String,
    pub request_id: Option<String>,
    pub session_id: Option<String>,
    pub seq: u32,
    pub sent_at: String,
    pub payload: serde_json::Value,
    pub error: Option<NodeError>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct HelloPayload {
    pub node_id: String,
    pub node_version: String,
    pub protocol_versions: Vec<u8>,
    pub hardware: Hardware,
    pub hwid_hash: Hash,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct WelcomePayload {
    pub session_id: String,
    pub heartbeat_interval_ms: u64,
    pub heartbeat_timeout_ms: u64,
    pub catalog_version: String,
    pub max_frame_bytes: u64,
    pub connection_expires_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct HeartbeatPayload {
    pub active_leases: Vec<String>,
    pub hardware: Hardware,
    pub models: Vec<NodeModel>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct HeartbeatAckPayload {
    pub server_time: String,
    pub session_expires_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct CatalogGetPayload {
    pub known_version: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct CatalogSnapshotPayload {
    pub version: String,
    pub models: Vec<CatalogManifest>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ModelRefPayload {
    pub model_id: String,
    pub catalog_version: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ModelStatePayload {
    pub model_id: String,
    pub state: String,
    pub artifact_sha256: Option<Hash>,
    pub active_slots: u32,
    pub max_slots: u32,
    pub reason_code: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ModelCommandPayload {
    pub model_id: String,
    pub catalog_version: String,
    pub command_id: String,
    pub deadline_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ModelAcceptedPayload {
    pub model_id: String,
    pub command_id: String,
    pub operation: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ModelProgressPayload {
    pub model_id: String,
    pub command_id: String,
    pub phase: String,
    pub completed_bytes: u64,
    pub total_bytes: u64,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ModelReadyPayload {
    pub model_id: String,
    pub command_id: String,
    pub artifact_sha256: Hash,
    pub tokenizer_sha256: Hash,
    pub template_sha256: Hash,
    pub max_slots: u32,
    pub verified_capacity_bytes: u64,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ModelRejectPayload {
    pub model_id: String,
    pub command_id: Option<String>,
    pub code: String,
    pub retryable: bool,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct InferenceParameters {
    pub temperature: f64,
    pub top_p: f64,
    pub stop: Vec<String>,
    pub seed: Option<i64>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct InferenceStartPayload {
    pub attempt_id: String,
    pub lease_id: String,
    pub model_id: String,
    pub catalog_version: String,
    pub input_token_ids: Vec<i32>,
    pub input_tokens: u32,
    pub tokenization_verified: bool,
    pub max_tokens: u32,
    pub parameters: InferenceParameters,
    pub deadline_at: String,
    pub kind: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct AttemptLeasePayload {
    pub attempt_id: String,
    pub lease_id: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct InferenceDeltaPayload {
    pub attempt_id: String,
    pub lease_id: String,
    pub chunk_index: u32,
    pub text: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct InferenceCompletePayload {
    pub attempt_id: String,
    pub lease_id: String,
    pub last_chunk_index: Option<u32>,
    pub finish_reason: String,
    pub claimed_input_tokens: u32,
    pub claimed_output_tokens: u32,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct InferenceCancelPayload {
    pub attempt_id: String,
    pub lease_id: String,
    pub reason: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct BenchmarkLease {
    pub slot_index: u32,
    pub lease_id: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct BenchmarkStartPayload {
    pub benchmark_id: String,
    pub model_id: String,
    pub catalog_version: String,
    pub input_token_ids: Vec<i32>,
    pub max_tokens: u32,
    pub seed: i64,
    pub required_concurrency: u32,
    pub leases: Vec<BenchmarkLease>,
    pub deadline_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct BenchmarkDeltaPayload {
    pub benchmark_id: String,
    pub slot_index: u32,
    pub lease_id: String,
    pub chunk_index: u32,
    pub text: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct BenchmarkSlotResult {
    pub slot_index: u32,
    pub lease_id: String,
    pub claimed_output_tokens: u32,
    pub finish_reason: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct BenchmarkResultPayload {
    pub benchmark_id: String,
    pub slots: Vec<BenchmarkSlotResult>,
    pub reported_peak_vram_bytes: u64,
    pub completed_slots: u32,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct DrainPayload {
    pub deadline_at: String,
    pub reason: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct LeaseListPayload {
    pub active_leases: Vec<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct GoodbyePayload {
    pub reason: String,
    pub active_leases: Vec<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct NodeErrorPayload {
    pub operation_type: String,
    pub attempt_id: Option<String>,
    pub lease_id: Option<String>,
    pub command_id: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct NodeEnrollmentRequest {
    pub hwid_hash: Hash,
    pub node_version: String,
    pub device_name: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct NodeEnrollmentCreated {
    pub enrollment_id: String,
    pub user_code: String,
    pub device_code: String,
    pub verification_uri: String,
    pub expires_at: String,
    pub poll_interval_seconds: u32,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct NodeEnrollmentTokenRequest {
    pub device_code: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct NodeEnrollmentToken {
    pub node_id: String,
    pub node_secret: String,
    pub server_origin: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct NodeAuthChallengeRequest {
    pub node_id: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct NodeAuthChallenge {
    pub nonce: String,
    pub expires_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct NodeAuthTokenRequest {
    pub node_id: String,
    pub nonce: String,
    pub proof: Hash,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct NodeAccessToken {
    pub access_token: String,
    pub expires_at: String,
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_money_bounds() {
        assert!(Money::parse("0").is_ok());
        assert!(Money::parse("95").is_ok());
        assert!(Money::parse("9007199254740993").is_ok());
        assert!(Money::parse("9000000000000000000").is_ok());
        assert!(Money::parse("9000000000000000001").is_err());
        assert!(Money::parse("01").is_err());
        assert!(Money::parse("-0").is_err());
        assert!(!is_canonical_signed_money("-0"));
        assert!(is_canonical_signed_money("-9500000000000"));
    }

    #[test]
    fn test_duplicate_key_rejection() {
        let err = parse_strict_json_no_dups::<serde_json::Value>(r#"{"a":1,"a":2}"#);
        assert!(matches!(err, Err(ContractError::DuplicateJsonKey(_))));
        assert!(parse_strict_json_no_dups::<serde_json::Value>(r#"{"a":1,"b":2}"#).is_ok());
    }
}
"""


def build_artifacts(openapi: dict[str, Any], ws_schema: dict[str, Any], tok_schema: dict[str, Any]) -> dict[Path, str]:
    ts_code = render_typescript(openapi, ws_schema, tok_schema)
    legacy_bridge = (
        "// Re-export generated contracts from canonical API location.\n"
        "// DO NOT EDIT MANUALLY.\n"
        "export * from '../api/generated/contracts';\n"
    )
    return {
        GEN_DIR / "typescript" / "contracts.ts": ts_code,
        FRONTEND_GEN_TS: ts_code,
        FRONTEND_LEGACY_TS: legacy_bridge,
        GEN_DIR / "go" / "go.mod": render_go_mod(),
        GEN_DIR / "go" / "contracts.go": render_go_contracts(),
        GEN_DIR / "go" / "contracts_test.go": render_go_contracts_test(),
        GEN_DIR / "rust" / "Cargo.toml": render_rust_cargo(),
        GEN_DIR / "rust" / "src" / "lib.rs": render_rust_lib(),
    }


def validate_all_contracts_and_fixtures() -> tuple[dict[str, Any], dict[str, Any], dict[str, Any], int]:
    openapi = read_strict_json(OPENAPI_PATH)
    ws_schema = read_strict_json(WS_SCHEMA_PATH)
    tok_schema = read_strict_json(TOKENIZER_SCHEMA_PATH)
    index = read_strict_json(FIXTURES_INDEX_PATH)

    if not isinstance(index, list) or not index:
        raise RuntimeError("contracts/fixtures/index.json must be a non-empty JSON array")

    docs = {
        "openapi.yaml": openapi,
        "ws/v1.schema.json": ws_schema,
        "internal/tokenizer.schema.json": tok_schema,
    }

    failures: list[str] = []
    for entry in index:
        schema_ref = entry["schema"]
        schema_file, _, pointer = schema_ref.partition("#")
        if schema_file not in docs:
            failures.append(f"{entry['file']}: unknown schema file {schema_file}")
            continue
        root_doc = docs[schema_file]
        target = resolve_pointer(root_doc, f"#{pointer}" if pointer else "#")
        fixture_path = CONTRACTS_DIR / "fixtures" / entry["file"]
        try:
            data = read_strict_json(fixture_path)
        except Exception as exc:
            if entry["valid"]:
                failures.append(f"{entry['file']}: strict JSON error: {exc}")
            continue
        errs = validate_value(data, target, root_doc)
        is_valid = len(errs) == 0
        if is_valid != entry["valid"]:
            failures.append(
                f"{entry['file']} vs {schema_ref}: expected valid={entry['valid']}, got valid={is_valid}; errs={errs[:3]}"
            )

    if failures:
        for f in failures:
            print(f"FAIL: {f}", file=sys.stderr)
        raise SystemExit(1)

    return openapi, ws_schema, tok_schema, len(index)


def cmd_generate() -> None:
    openapi, ws_schema, tok_schema, count = validate_all_contracts_and_fixtures()
    artifacts = build_artifacts(openapi, ws_schema, tok_schema)
    for target_path, content in artifacts.items():
        target_path.parent.mkdir(parents=True, exist_ok=True)
        target_path.write_text(content, encoding="utf-8", newline="\n")
        print(f"GENERATED: {target_path.relative_to(ROOT)}")
    print(f"PASS: generated Go/Rust/TS contracts and validated {count}/{count} fixtures")


def cmd_check() -> None:
    openapi, ws_schema, tok_schema, count = validate_all_contracts_and_fixtures()
    artifacts = build_artifacts(openapi, ws_schema, tok_schema)
    drifts: list[str] = []
    with tempfile.TemporaryDirectory(prefix="cordova-contracts-") as tmpdir:
        tmp_root = Path(tmpdir)
        for target_path, expected in artifacts.items():
            rel = target_path.relative_to(ROOT)
            staged = tmp_root / rel
            staged.parent.mkdir(parents=True, exist_ok=True)
            staged.write_text(expected, encoding="utf-8", newline="\n")
            if not target_path.exists():
                drifts.append(f"MISSING generated file: {rel}")
                continue
            actual = target_path.read_bytes().decode("utf-8")
            if actual != staged.read_bytes().decode("utf-8"):
                diff = "".join(
                    difflib.unified_diff(
                        actual.splitlines(keepends=True),
                        expected.splitlines(keepends=True),
                        fromfile=f"actual/{rel}",
                        tofile=f"expected/{rel}",
                        n=3,
                    )
                )
                drifts.append(f"DRIFT in {rel}:\n{diff[:2000]}")
    if drifts:
        for d in drifts:
            print(f"FAIL: {d}", file=sys.stderr)
        raise SystemExit(1)
    print(f"PASS: contracts/generated/{{go,rust,typescript}} & frontend bridge in sync ({len(artifacts)} files)")
    print(f"PASS: contracts check ({count}/{count} fixtures validated)")


def main() -> None:
    parser = argparse.ArgumentParser(description="Cordova contracts validator and generator")
    group = parser.add_mutually_exclusive_group(required=True)
    group.add_argument("--generate", action="store_true", help="Generate Go, Rust, and TS contract files")
    group.add_argument("--check", action="store_true", help="Validate fixtures and verify zero generated drift")
    args = parser.parse_args()
    if args.generate:
        cmd_generate()
    else:
        cmd_check()


if __name__ == "__main__":
    main()
