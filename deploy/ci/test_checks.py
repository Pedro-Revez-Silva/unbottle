import subprocess
import unittest
from contextlib import chdir
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest.mock import patch

from checks import ALL, checks_for, select_checks


class CheckSelection(unittest.TestCase):
    def test_inputs(self):
        cases = [
            (set(), ["README.md", "docs/testing.md", "LICENSE"]),
            ({"browser"}, ["web/e2e/reading.spec.ts", "web/unit/api.test.ts", "deploy/demo/demo.ts",
                           "deploy/ci/media.Dockerfile", "deploy/ci/media-tool.sh", "web/playwright.config.ts"]),
            ({"browser", "image"}, ["web/src/main.tsx", "web/bun.lock", "web/public/logo.svg"]),
            ({"go"}, ["server/internal/api/http_test.go", "cli/cmd/unbottle/a_test.go",
                      "deploy/ci/go.Dockerfile", "deploy/ci/go-test.sh"]),
            ({"go", "browser", "image"}, ["server/internal/db/schema.sql", "cli/cmd/unbottle/main.go"]),
            ({"recovery"}, ["deploy/ops/unbottle_ops.py"]),
            ({"image"}, ["Dockerfile"]),
            ({"go", "image"}, [".dockerignore"]),
            ({"go", "image", "recovery"}, ["deploy/compose.yml", "deploy/.env.example"]),
            (ALL, ["go.mod", "go.sum", ".github/workflows/ci.yml", "deploy/ci/checks.py", "unknown"]),
        ]
        for expected, paths in cases:
            for path in paths:
                with self.subTest(path=path):
                    self.assertEqual(checks_for(path), expected)

    def test_missing_base_or_failed_diff_runs_everything(self):
        for base in ["", "0" * 40, "invalid"]:
            self.assertEqual(select_checks(base), ALL)
        with patch("checks.subprocess.run", return_value=subprocess.CompletedProcess([], 128)), patch("builtins.print"):
            self.assertEqual(select_checks("a" * 40), ALL)

    def test_real_diff_includes_both_sides_of_renames_and_all_commits(self):
        with TemporaryDirectory() as directory:
            root = Path(directory)

            def git(*args):
                return subprocess.check_output(["git", *args], cwd=root, text=True).strip()

            def commit():
                git("add", "-A")
                git("-c", "user.name=CI", "-c", "user.email=ci@example.invalid",
                    "commit", "-qm", "fixture", "--no-gpg-sign")
                return git("rev-parse", "HEAD")

            git("init", "-q")
            (root / "web").mkdir()
            (root / "docs").mkdir()
            source = root / "web" / "old.ts"
            source.write_text("fixture")
            base = commit()
            source.rename(root / "docs" / "renamed.md")
            renamed = commit()
            (root / "docs" / "guide\nnew.md").touch()
            docs = commit()
            with chdir(root):
                self.assertEqual(select_checks(renamed), set())
                self.assertEqual(select_checks(base), {"browser", "image"})
                (root / "deploy" / "ops").mkdir(parents=True)
                (root / "deploy" / "ops" / "test.py").touch()
                commit()
                self.assertEqual(select_checks(docs), {"recovery"})
                self.assertEqual(select_checks(base), {"browser", "image", "recovery"})
