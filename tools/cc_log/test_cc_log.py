import json
import os
import subprocess
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
SCRIPT = os.path.join(HERE, "cc_log.py")
FIXTURES = os.path.join(HERE, "fixtures")
USAGE_EXPORT = os.path.join(FIXTURES, "opencode-export-usage.json")


def run_cc_log(args):
    return subprocess.run(
        [sys.executable, SCRIPT] + args,
        capture_output=True,
        text=True,
    )


def base_args(log_path):
    return [
        "--log", log_path,
        "--agent", "tester",
        "--project", "context-compiler",
        "--item", "cc-log-selftest",
        "--task-type", "test",
        "--difficulty-est", "trivial",
        "--tier", "pro",
        "--model", "opencode-go/synthetic",
        "--result", "pass",
        "--context-strategy", "hand_picked",
    ]


def read_rows(path):
    with open(path, encoding="utf-8") as f:
        return [json.loads(line) for line in f if line.strip()]


class CCLogTest(unittest.TestCase):
    def test_appends_valid_v2_row(self):
        with tempfile.TemporaryDirectory() as td:
            log = os.path.join(td, "runs.jsonl")
            result = run_cc_log(base_args(log))
            self.assertEqual(result.returncode, 0, result.stderr)

            rows = read_rows(log)
            self.assertEqual(len(rows), 1)
            row = rows[0]

            self.assertEqual(row["v"], 2)
            self.assertTrue(row["run_id"].startswith("tester-"))
            self.assertTrue(row["ts"])
            self.assertIsNone(row["parent_run_id"])
            self.assertEqual(row["attempt"], 1)
            self.assertEqual(
                row["scope"],
                {"files_touched": None, "loc_changed": None, "repo_files_total": None},
            )
            self.assertEqual(row["context"]["strategy"], "hand_picked")
            self.assertEqual(row["context"]["files"], [])
            for key in ("chars_total", "chars_task", "chars_files",
                        "chars_history", "chars_rules"):
                self.assertIsNone(row["context"][key])
            for gate in ("tests", "lint", "ponytail", "overflow"):
                self.assertEqual(row["gates"][gate], "n/a")
            for key in ("tokens_in", "tokens_out", "tokens_cached", "cost_usd",
                        "wall_min", "accepted_by_agent", "rework_needed"):
                self.assertIsNone(row[key])

    def test_fills_tokens_and_cost_from_export(self):
        with tempfile.TemporaryDirectory() as td:
            log = os.path.join(td, "runs.jsonl")
            args = base_args(log) + ["--export-json", USAGE_EXPORT]
            result = run_cc_log(args)
            self.assertEqual(result.returncode, 0, result.stderr)

            row = read_rows(log)[0]
            self.assertEqual(row["tokens_in"], 1234)
            self.assertEqual(row["tokens_out"], 321)
            self.assertEqual(row["tokens_cached"], 900)
            self.assertAlmostEqual(row["cost_usd"], 0.0123)
            self.assertAlmostEqual(row["wall_min"], 1.0)

    def test_unknown_tokens_and_cost_stay_null(self):
        with tempfile.TemporaryDirectory() as td:
            log = os.path.join(td, "runs.jsonl")
            result = run_cc_log(base_args(log))
            self.assertEqual(result.returncode, 0, result.stderr)
            row = read_rows(log)[0]
            for key in ("tokens_in", "tokens_out", "tokens_cached", "cost_usd"):
                self.assertIsNone(row[key], "%s should be null, not 0" % key)

        with open(USAGE_EXPORT, encoding="utf-8") as f:
            payload = json.load(f)
        info = payload.get("info") or {}
        info.pop("tokens", None)
        info.pop("cost", None)

        with tempfile.TemporaryDirectory() as td:
            log = os.path.join(td, "runs.jsonl")
            export_path = os.path.join(td, "export.json")
            with open(export_path, "w", encoding="utf-8") as f:
                json.dump(payload, f)
            args = base_args(log) + ["--export-json", export_path]
            result = run_cc_log(args)
            self.assertEqual(result.returncode, 0, result.stderr)
            row = read_rows(log)[0]
            for key in ("tokens_in", "tokens_out", "tokens_cached", "cost_usd"):
                self.assertIsNone(row[key], "%s should be null, not 0" % key)

    def test_infer_tier_when_omitted(self):
        cases = [
            ("opencode-go/deepseek-v4.1-flash", "flash"),
            ("opencode/gpt-oss-20b", "free"),
        ]
        for model, expected in cases:
            with self.subTest(model=model):
                with tempfile.TemporaryDirectory() as td:
                    log = os.path.join(td, "runs.jsonl")
                    args = base_args(log)
                    tier_index = args.index("--tier")
                    del args[tier_index:tier_index + 2]
                    args[args.index("--model") + 1] = model
                    result = run_cc_log(args)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    row = read_rows(log)[0]
                    self.assertEqual(row["tier"], expected)

    def test_validation_error_exits_nonzero_and_writes_nothing(self):
        with tempfile.TemporaryDirectory() as td:
            log = os.path.join(td, "runs.jsonl")
            args = base_args(log)
            result_index = args.index("--result")
            del args[result_index:result_index + 2]

            result = run_cc_log(args)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("missing required field: result", result.stderr)
            self.assertFalse(os.path.exists(log))


if __name__ == "__main__":
    unittest.main()