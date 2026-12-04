#!/usr/bin/env python3
"""Append one validated schema-v2 JSON line to the ContextCompiler field log.

In-repo tool: tools/cc_log/cc_log.py (standalone stdlib Python; the rest of
the repo is Go). Never logs secrets. Never rewrites or truncates the log.
"""
import argparse
import fcntl
import json
import os
import random
import string
import subprocess
import sys
from datetime import datetime, timedelta, timezone

DEFAULT_LOG = "/workspace/context-compiler-field-log/runs.jsonl"
DEFAULT_BIN = "/home/box/.opencode/bin/opencode"
TZ = timezone(timedelta(hours=4))  # Asia/Yerevan, UTC+4

TASK_TYPES = {"css", "logic", "bugfix", "refactor", "test", "review",
              "design", "docs", "mgmt", "research"}
DIFFICULTIES = {"trivial", "routine", "hard"}
TIERS = {"free", "flash", "mid", "pro"}
STRATEGIES = {"hand_picked", "full_files", "snippets", "summary", "grep_hits", "none"}
RESULTS = {"pass", "fail", "no_diff", "timeout", "error"}
FAIL_REASONS = {"missing_context", "wrong_file", "misread_task", "syntax",
                "test_fail", "style", "hallucinated_api", "overflow", "other"}
GATE_VALUES = {"pass", "fail", "n/a"}
GATE_NAMES = ["tests", "lint", "ponytail", "overflow"]
ORDER = ["v", "run_id", "parent_run_id", "ts", "agent", "project", "item",
         "task_type", "difficulty_est", "scope", "model", "tier", "key",
         "context", "attempt", "result", "fail_reason", "gates",
         "accepted_by_agent", "rework_needed", "tokens_in", "tokens_out",
         "tokens_cached", "cost_usd", "wall_min", "escalated_to", "notes"]


def infer_tier(model):
    m = model or ""
    if "free" in m or m.startswith("opencode/"):
        return "free"
    if "deepseek-v4.1-flash" in m:
        return "flash"
    if "glm-5.3" in m:
        return "mid"
    if "kimi" in m or "-pro" in m:
        return "pro"
    return "flash"


def str2bool(v):
    if isinstance(v, bool):
        return v
    if v.lower() in ("true", "1", "yes", "y"):
        return True
    if v.lower() in ("false", "0", "no", "n"):
        return False
    raise argparse.ArgumentTypeError("expected true or false")


def parse_args():
    p = argparse.ArgumentParser(description="Append a v2 run to the field log.")
    p.add_argument("--log", default=DEFAULT_LOG)
    p.add_argument("--agent")
    p.add_argument("--project")
    p.add_argument("--item")
    p.add_argument("--task-type", dest="task_type", choices=sorted(TASK_TYPES))
    p.add_argument("--difficulty-est", dest="difficulty_est", choices=sorted(DIFFICULTIES))
    p.add_argument("--model")
    p.add_argument("--tier", choices=sorted(TIERS))
    p.add_argument("--result", choices=sorted(RESULTS))
    p.add_argument("--fail-reason", dest="fail_reason", choices=sorted(FAIL_REASONS))
    p.add_argument("--parent-run-id", dest="parent_run_id")
    p.add_argument("--attempt", type=int)
    p.add_argument("--escalated-to", dest="escalated_to")
    p.add_argument("--notes")
    p.add_argument("--key")
    p.add_argument("--wall-min", dest="wall_min", type=float)
    p.add_argument("--tokens-in", dest="tokens_in", type=int)
    p.add_argument("--tokens-out", dest="tokens_out", type=int)
    p.add_argument("--tokens-cached", dest="tokens_cached", type=int)
    p.add_argument("--cost-usd", dest="cost_usd", type=float)
    p.add_argument("--accepted-by-agent", dest="accepted_by_agent",
                   type=str2bool, nargs="?", const=True)
    p.add_argument("--rework-needed", dest="rework_needed",
                   type=str2bool, nargs="?", const=True)
    p.add_argument("--ts")
    p.add_argument("--run-id", dest="run_id")
    p.add_argument("--scope-json", dest="scope_json", type=json.loads)
    p.add_argument("--context-json", dest="context_json", type=json.loads)
    p.add_argument("--gates-json", dest="gates_json", type=json.loads)
    p.add_argument("--context-strategy", dest="context_strategy",
                   choices=sorted(STRATEGIES))
    p.add_argument("--json", dest="json_obj", type=json.loads)
    p.add_argument("--dir")
    p.add_argument("--session")
    p.add_argument("--title")
    p.add_argument("--export-json", dest="export_json")
    return p.parse_args()


def now_iso():
    return datetime.now(TZ).isoformat(timespec="seconds")


def make_run_id(agent):
    stamp = datetime.now(TZ).strftime("%Y%m%d-%H%M")
    tail = "".join(random.choice(string.ascii_lowercase + string.digits) for _ in range(2))
    return "%s-%s-%s" % (agent, stamp, tail)


def opencode_bin():
    return os.environ.get("OPENCODE_BIN", DEFAULT_BIN)


def run_opencode(args, cmd):
    cwd = args.dir or os.getcwd()
    return subprocess.run(cmd, cwd=cwd, env=os.environ,
                          capture_output=True, text=True)


def list_sessions(args, n):
    r = run_opencode(args, [opencode_bin(), "session", "list", "-n", str(n),
                            "--format", "json"])
    if r.returncode != 0 or not r.stdout.strip():
        return []
    try:
        data = json.loads(r.stdout)
    except ValueError:
        return []
    return data if isinstance(data, list) else []


def resolve_session_id(args):
    if args.session and args.session != "latest":
        return args.session
    if args.session == "latest":
        sessions = list_sessions(args, 20)
        return sessions[0].get("id") if sessions else None
    if args.title:
        sessions = list_sessions(args, 50)
        matches = [s for s in sessions if args.title in (s.get("title") or "")]
        if not matches:
            return None
        matches.sort(key=lambda s: s.get("updated", 0), reverse=True)
        return matches[0].get("id")
    return None


def find_session_file(sid):
    base = os.environ.get("XDG_DATA_HOME")
    if not base:
        return None
    root = os.path.join(base, "opencode")
    for dirpath, _, files in os.walk(root):
        for fn in files:
            if sid in fn and fn.endswith(".json"):
                try:
                    with open(os.path.join(dirpath, fn), encoding="utf-8") as f:
                        return json.load(f)
                except (OSError, ValueError):
                    pass
    return None


def export_session(args, sid):
    r = run_opencode(args, [opencode_bin(), "export", sid])
    if r.returncode == 0 and r.stdout.strip():
        try:
            return json.loads(r.stdout)
        except ValueError:
            pass
    return find_session_file(sid)


def load_export(args):
    if args.export_json:
        try:
            with open(args.export_json, encoding="utf-8") as f:
                return json.load(f)
        except (OSError, ValueError):
            return None
    if not (args.session or args.title):
        return None
    sid = resolve_session_id(args)
    if not sid:
        return None
    return export_session(args, sid)


def fill_from_export(rec, exp):
    if not isinstance(exp, dict):
        return
    info = exp.get("info") or {}
    tokens = info.get("tokens") or {}
    cache = tokens.get("cache") or {}
    values = {
        "tokens_in": tokens.get("input"),
        "tokens_out": tokens.get("output"),
        "tokens_cached": cache.get("read"),
        "cost_usd": info.get("cost"),
    }
    for key, val in values.items():
        if rec.get(key) is None and val is not None:
            rec[key] = val
    if rec.get("wall_min") is None:
        t = info.get("time") or {}
        if t.get("created") is not None and t.get("updated") is not None:
            rec["wall_min"] = round((t["updated"] - t["created"]) / 60000.0, 3)


def build_record(args):
    rec = dict(args.json_obj) if isinstance(args.json_obj, dict) else {}

    scope = dict(rec["scope"]) if isinstance(rec.get("scope"), dict) else {}
    if isinstance(args.scope_json, dict):
        scope.update(args.scope_json)
    for k in ("files_touched", "loc_changed", "repo_files_total"):
        scope.setdefault(k, None)
    rec["scope"] = scope

    ctx = dict(rec["context"]) if isinstance(rec.get("context"), dict) else {}
    if isinstance(args.context_json, dict):
        ctx.update(args.context_json)
    if args.context_strategy is not None:
        ctx["strategy"] = args.context_strategy
    ctx.setdefault("files", [])
    for k in ("chars_total", "chars_task", "chars_files", "chars_history", "chars_rules"):
        ctx.setdefault(k, None)
    rec["context"] = ctx

    gates = dict(rec["gates"]) if isinstance(rec.get("gates"), dict) else {}
    if isinstance(args.gates_json, dict):
        gates.update(args.gates_json)
    for k in GATE_NAMES:
        gates.setdefault(k, "n/a")
    rec["gates"] = gates

    flag_map = {
        "agent": "agent", "project": "project", "item": "item",
        "task_type": "task_type", "difficulty_est": "difficulty_est",
        "model": "model", "tier": "tier", "result": "result",
        "fail_reason": "fail_reason", "parent_run_id": "parent_run_id",
        "attempt": "attempt", "escalated_to": "escalated_to", "notes": "notes",
        "key": "key", "wall_min": "wall_min", "tokens_in": "tokens_in",
        "tokens_out": "tokens_out", "tokens_cached": "tokens_cached",
        "cost_usd": "cost_usd", "accepted_by_agent": "accepted_by_agent",
        "rework_needed": "rework_needed", "ts": "ts", "run_id": "run_id",
    }
    for attr, key in flag_map.items():
        val = getattr(args, attr)
        if val is not None:
            rec[key] = val

    if rec.get("tier") is None and rec.get("model"):
        rec["tier"] = infer_tier(rec["model"])

    if rec.get("v") is None:
        rec["v"] = 2
    if not rec.get("run_id"):
        rec["run_id"] = make_run_id(rec.get("agent") or "agent")
    if not rec.get("ts"):
        rec["ts"] = now_iso()
    rec.setdefault("parent_run_id", None)
    if rec.get("attempt") is None:
        rec["attempt"] = 1
    for k in ("accepted_by_agent", "rework_needed", "fail_reason",
              "escalated_to", "notes", "key",
              "tokens_in", "tokens_out", "tokens_cached", "cost_usd", "wall_min"):
        rec.setdefault(k, None)

    fill_from_export(rec, load_export(args))
    return rec


def validate(rec):
    errors = []
    for k in ("agent", "project", "item", "task_type", "difficulty_est",
              "model", "tier", "result"):
        if rec.get(k) in (None, ""):
            errors.append("missing required field: %s" % k)
    if rec.get("task_type") not in TASK_TYPES:
        errors.append("bad task_type: %r" % rec.get("task_type"))
    if rec.get("difficulty_est") not in DIFFICULTIES:
        errors.append("bad difficulty_est: %r" % rec.get("difficulty_est"))
    if rec.get("tier") not in TIERS:
        errors.append("bad tier: %r" % rec.get("tier"))
    if rec.get("result") not in RESULTS:
        errors.append("bad result: %r" % rec.get("result"))
    if rec.get("v") != 2:
        errors.append("bad v: %r (expected 2)" % rec.get("v"))

    ctx = rec.get("context")
    if not isinstance(ctx, dict):
        errors.append("context must be an object")
    else:
        if ctx.get("strategy") not in STRATEGIES:
            errors.append("bad context.strategy: %r" % ctx.get("strategy"))
        if not isinstance(ctx.get("files"), list):
            errors.append("context.files must be a list")
        for k in ("chars_total", "chars_task", "chars_files",
                  "chars_history", "chars_rules"):
            if k not in ctx:
                errors.append("missing context.%s" % k)
            elif ctx[k] is not None and not isinstance(ctx[k], int):
                errors.append("context.%s must be int or null" % k)

    gates = rec.get("gates")
    if not isinstance(gates, dict):
        errors.append("gates must be an object")
    else:
        for k in GATE_NAMES:
            if gates.get(k) not in GATE_VALUES:
                errors.append("bad gates.%s: %r" % (k, gates.get(k)))

    if rec.get("fail_reason") is not None and rec["fail_reason"] not in FAIL_REASONS:
        errors.append("bad fail_reason: %r" % rec["fail_reason"])
    if not isinstance(rec.get("attempt"), int):
        errors.append("attempt must be an int")
    for k in ("tokens_in", "tokens_out", "tokens_cached"):
        if rec.get(k) is not None and not isinstance(rec[k], int):
            errors.append("%s must be int or null" % k)
    for k in ("cost_usd", "wall_min"):
        if rec.get(k) is not None and not isinstance(rec[k], (int, float)):
            errors.append("%s must be number or null" % k)
    for k in ("accepted_by_agent", "rework_needed"):
        if rec.get(k) is not None and not isinstance(rec[k], bool):
            errors.append("%s must be bool or null" % k)
    return errors


def ordered(rec):
    out = {k: rec.get(k) for k in ORDER}
    for k, v in rec.items():
        if k not in out:
            out[k] = v
    return out


def append_line(path, rec):
    line = json.dumps(ordered(rec), ensure_ascii=False)
    with open(path, "a", encoding="utf-8") as f:
        fcntl.flock(f, fcntl.LOCK_EX)
        try:
            f.write(line + "\n")
            f.flush()
            os.fsync(f.fileno())
        finally:
            fcntl.flock(f, fcntl.LOCK_UN)


def main():
    args = parse_args()
    rec = build_record(args)
    errors = validate(rec)
    if errors:
        for e in errors:
            print("cc_log: %s" % e, file=sys.stderr)
        return 1
    append_line(args.log, rec)
    print("logged run_id=%s model=%s result=%s tokens_in=%s tokens_out=%s cost_usd=%s"
          % (rec["run_id"], rec["model"], rec["result"],
             rec["tokens_in"], rec["tokens_out"], rec["cost_usd"]))
    return 0


if __name__ == "__main__":
    sys.exit(main())