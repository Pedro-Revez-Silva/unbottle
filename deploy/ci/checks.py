import os
import re
import subprocess


ALL = {"go", "browser", "recovery", "image"}


def checks_for(path):
    if path.startswith("docs/") or path in {"README.md", "LICENSE", ".gitignore"}:
        return set()
    if path.startswith(("web/e2e/", "web/unit/", "deploy/demo/")) or path in {
        "web/playwright.config.ts", "web/tsconfig.e2e.json",
        "deploy/ci/media.Dockerfile", "deploy/ci/media-tool.sh",
    }:
        return {"browser"}
    if path.startswith("web/"):
        return {"browser", "image"}
    if path.startswith(("server/", "cli/")):
        return {"go"} if path.endswith("_test.go") else {"go", "browser", "image"}
    if path in {"deploy/ci/go.Dockerfile", "deploy/ci/go-test.sh"}:
        return {"go"}
    if path.startswith("deploy/ops/"):
        return {"recovery"}
    if path == "Dockerfile":
        return {"image"}
    if path == ".dockerignore":
        return {"go", "image"}
    if path in {"deploy/compose.yml", "deploy/.env.example", "docker-compose.yml", "deploy/litestream.yml"}:
        return {"go", "image", "recovery"}
    return ALL


def select_checks(base):
    if not re.fullmatch(r"[0-9a-f]{40}", base) or base == "0" * 40:
        return ALL
    result = subprocess.run(
        ["git", "diff", "--name-only", "--no-renames", "-z", base, "HEAD", "--"],
        stdout=subprocess.PIPE,
    )
    if result.returncode:
        print("::warning::Cannot compare the base commit. Running all checks.")
        return ALL
    selected = set()
    for path in result.stdout.split(b"\0"):
        if path:
            selected.update(checks_for(os.fsdecode(path)))
    return selected


if __name__ == "__main__":
    selected = select_checks(os.environ.get("BASE_SHA", ""))
    print("Selected checks:", ", ".join(sorted(selected)) or "none")
    with open(os.environ["GITHUB_OUTPUT"], "a") as output:
        for check in sorted(ALL):
            print(f"{check}={str(check in selected).lower()}", file=output)
