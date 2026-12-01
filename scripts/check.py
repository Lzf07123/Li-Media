#!/usr/bin/env python3
"""Li&Media 质量门禁（Go + Leptos 版）。

宿主无需安装工具链：Go/Rust 检查通过 Docker 开发容器执行。常规模式在容器
未运行时给出警告，发布模式要求两个开发容器运行并执行 govulncheck。
compose 语法、空白错误和设计令牌/品牌来源始终校验。

用法:
    python3 scripts/check.py          # 常规门禁（不含 e2e）
    python3 scripts/check.py --e2e    # 追加 Playwright 全量 e2e（需运行中的栈）
    python3 scripts/check.py --release  # 必须通过 Go/Rust 检查和漏洞扫描

环境变量 BUILD_JOBS 控制容器内编译并发（默认 4），低配机可设 2。
默认使用 limedia-rust-dev，LIMEDIA_RUST_DEV_CONTAINER 可指定另一个 Rust 开发容器。
"""

from __future__ import annotations

import argparse
import os
import subprocess
import sys
from pathlib import Path


ROOT = Path(__file__).resolve().parents[1]


def run(command: list[str], *, cwd: Path | None = None) -> None:
    location = cwd if cwd is not None else ROOT
    relative = location.relative_to(ROOT) if location != ROOT else Path(".")
    print(f"\n[check] {' '.join(command)} (cwd: {relative})")
    completed = subprocess.run(command, cwd=location, check=False)
    if completed.returncode != 0:
        raise SystemExit(completed.returncode)


def check_container(name: str, component: str, source: Path, required: bool) -> bool:
    mount_source = (
        '{{range .Mounts}}{{if and (eq .Type "bind") (eq .Destination "/work")}}'
        '{{.Source}}{{end}}{{end}}'
    )
    completed = subprocess.run(
        ["docker", "container", "inspect", "-f", "{{.State.Running}}\n" + mount_source, name],
        cwd=ROOT,
        capture_output=True,
        text=True,
        check=False,
    )
    running, _, mounted = completed.stdout.strip().partition("\n")
    if completed.returncode != 0 or running != "true":
        message = f"{name} 未运行(见 AGENTS.md 开发环境)"
    elif not mounted or Path(mounted).resolve() != source.resolve():
        message = f"{name} 的 /work 未绑定当前项目的 {source.relative_to(ROOT)}/"
    else:
        return True
    if required:
        raise SystemExit(f"[check] {component} 检查无法执行: {message}")
    print(f"\n[check] 跳过 {component} 检查: {message}")
    return False


def build_jobs() -> str:
    """编译并发上限:默认 4,避免门禁本身打满整机;可用 BUILD_JOBS 覆盖。"""
    return os.environ.get("BUILD_JOBS", "4")


def check_backend(*, release: bool) -> None:
    if not check_container("limedia-go-dev", "Go", ROOT / "backend", release):
        return
    command = (
        'cd /work && go build -p "$BUILD_JOBS" ./... && go vet ./... '
        '&& go test -p "$BUILD_JOBS" ./... -count=1'
    )
    if release:
        command += " && govulncheck ./..."
    run(
        [
            "docker",
            "exec",
            "-e",
            f"BUILD_JOBS={build_jobs()}",
            "limedia-go-dev",
            "sh",
            "-c",
            command,
        ]
    )


def check_frontend(*, release: bool) -> None:
    name = os.environ.get("LIMEDIA_RUST_DEV_CONTAINER", "limedia-rust-dev")
    if not check_container(name, "Rust", ROOT / "frontend", release):
        return
    run(
        [
            "docker",
            "exec",
            "-e",
            f"CARGO_BUILD_JOBS={build_jobs()}",
            name,
            "sh",
            "-c",
            "cd /work && cargo check --locked --target wasm32-unknown-unknown "
            "&& trunk build --locked --dist /tmp/limedia-check-dist",
        ]
    )


def main() -> None:
    parser = argparse.ArgumentParser(description="Run all Li&Media quality gates.")
    parser.add_argument(
        "--release",
        action="store_true",
        help="require both dev containers and run govulncheck in the Go container",
    )
    parser.add_argument(
        "--e2e",
        action="store_true",
        help="run Playwright against the running stack (PLAYWRIGHT_BASE_URL)",
    )
    args = parser.parse_args()
    if args.release and args.e2e and not os.environ.get("PLAYWRIGHT_BASE_URL"):
        parser.error("--release --e2e requires PLAYWRIGHT_BASE_URL for the running stack")

    run(["docker", "compose", "config", "--quiet"])
    run(["git", "diff", "--check"])

    print("\n[check] design tokens and brand source")
    run([sys.executable, str(ROOT / "scripts" / "check_frontend_sources.py")])

    check_backend(release=args.release)
    check_frontend(release=args.release)

    if args.e2e:
        run(["npx", "playwright", "test"], cwd=ROOT / "frontend")


if __name__ == "__main__":
    sys.exit(main())
