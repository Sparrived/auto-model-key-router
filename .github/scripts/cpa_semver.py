#!/usr/bin/env python3
"""CPA SDK 升级策略（仅标准库，供 cpa-update.yml 与单元测试共用）。

职责：
  * 严格解析稳定版 semver：只接受 `v?MAJOR.MINOR.PATCH`，拒绝预发布/build 元数据、
    前导零、缺失段、多余字符。
  * 比较当前 SDK 版本与上游 releases/latest：升级时划分 major/minor/patch，
    同版本返回 noop，任何降级明确返回 downgrade（绝不自动应用）。
  * 从 go.mod 读取当前 SDK 版本、推导模块路径（/vN 随 major 变化）。
  * 生成固定分支名、发布 tag 名和精确 `module@version`。

命令行输出一律为 `KEY=VALUE`，方便 GitHub Actions 写入 $GITHUB_OUTPUT。
"""
from __future__ import annotations

import argparse
import re
import sys
from dataclasses import dataclass

_SEMVER_RE = re.compile(r"v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)")
_MODULE_BASE = "github.com/router-for-me/CLIProxyAPI"


class SemverError(ValueError):
    """非法版本号或无法确定的 SDK 版本。"""


@dataclass(frozen=True)
class Semver:
    major: int
    minor: int
    patch: int

    def __str__(self) -> str:
        return f"{self.major}.{self.minor}.{self.patch}"

    def triple(self) -> tuple[int, int, int]:
        return (self.major, self.minor, self.patch)


@dataclass(frozen=True)
class Classification:
    action: str  # pr | issue | noop | downgrade
    kind: str  # major | minor | patch | none | downgrade
    current: str
    candidate: str


def parse_semver(raw: str) -> Semver:
    """严格解析 `v?X.Y.Z`；只允许可选的单个小写 v 前缀。"""
    if not isinstance(raw, str):
        raise SemverError(f"版本号必须是字符串：{raw!r}")
    m = _SEMVER_RE.fullmatch(raw)
    if not m:
        raise SemverError(f"非法稳定版 semver：{raw!r}")
    return Semver(major=int(m.group(1)), minor=int(m.group(2)), patch=int(m.group(3)))


def is_strict_stable(raw: str) -> bool:
    """严格稳定版：合法 `v?X.Y.Z` 且 major >= 1（排除 0.x 初始版本）。"""
    try:
        return parse_semver(raw).major >= 1
    except SemverError:
        return False


def classify(current: str, candidate: str) -> Classification:
    """比较当前与候选版本，返回升级策略。

    * candidate 必须是严格稳定版，否则抛 SemverError。
    * current 必须是合法 semver（允许 0.x，便于识别旧状态），否则抛 SemverError。
    * candidate < current 返回 downgrade，调用方必须视为不升级。
    """
    cur = parse_semver(current)
    if not is_strict_stable(candidate):
        raise SemverError(f"候选版本不是严格稳定版：{candidate!r}")
    cand = parse_semver(candidate)
    if cand.triple() == cur.triple():
        return Classification("noop", "none", str(cur), str(cand))
    if cand.triple() < cur.triple():
        return Classification("downgrade", "downgrade", str(cur), str(cand))
    if cand.major > cur.major:
        return Classification("issue", "major", str(cur), str(cand))
    if cand.minor > cur.minor:
        return Classification("pr", "minor", str(cur), str(cand))
    return Classification("pr", "patch", str(cur), str(cand))


def current_sdk_version(gomod: str, module: str) -> str:
    """从 go.mod 文本中取指定 SDK 模块的直接依赖版本（忽略 indirect）。"""
    if not module:
        raise SemverError("模块路径不能为空")
    pattern = re.compile(
        r"^\s*" + re.escape(module) + r"\s+(\S+)(?:\s*//\s*(.*))?$"
    )
    for line in gomod.splitlines():
        m = pattern.match(line)
        if not m:
            continue
        version, comment = m.group(1), m.group(2) or ""
        if comment.strip().startswith("indirect"):
            continue
        if not is_strict_stable(version):
            raise SemverError(f"go.mod 中的 {module} 版本不是严格稳定版：{version!r}")
        return version
    raise SemverError(f"go.mod 中没有找到直接依赖 {module}")


def current_module(gomod: str) -> str:
    """从 go.mod 文本中取 CLIProxyAPI 的直接依赖模块路径（如 .../v8）。"""
    pattern = re.compile(
        r"^\s*(" + re.escape(_MODULE_BASE) + r"/v[0-9]+)\s+(\S+)(?:\s*//\s*(.*))?$"
    )
    found: set[str] = set()
    for line in gomod.splitlines():
        m = pattern.match(line)
        if not m:
            continue
        comment = m.group(3) or ""
        if comment.strip().startswith("indirect"):
            continue
        found.add(m.group(1))
    if len(found) != 1:
        raise SemverError(
            f"go.mod 中 CLIProxyAPI 直接依赖模块应恰好一个，实际 {sorted(found)!r}"
        )
    return found.pop()


def module_path(version: str) -> str:
    """按 major 推导 Go 模块路径：v8 -> .../v8，v9 -> .../v9。"""
    if not is_strict_stable(version):
        raise SemverError(f"版本不是严格稳定版：{version!r}")
    v = parse_semver(version)
    return f"{_MODULE_BASE}/v{v.major}"


def go_get_spec(module: str, version: str) -> str:
    """生成 `module@vX.Y.Z`，只允许精确稳定版，拒绝 latest/范围/预发布。"""
    if not module:
        raise SemverError("模块路径不能为空")
    if not is_strict_stable(version):
        raise SemverError(f"go get 只接受精确稳定版：{version!r}")
    return f"{module}@v{parse_semver(version)}"


def update_branch(version: str) -> str:
    """固定版本分支名（推送仅 fast-forward 不 force；已关闭或草稿 PR 仍去重跳过）。"""
    if not is_strict_stable(version):
        raise SemverError(f"非法版本：{version!r}")
    return f"cpa-update/v{parse_semver(version)}"


def release_tag(version: str) -> str:
    """Worker 独立发布 tag：非 v 前缀，避免被主程序 v* 发布流程选中。"""
    if not is_strict_stable(version):
        raise SemverError(f"非法版本：{version!r}")
    return f"cpa-worker-v{parse_semver(version)}"


def _cmd_classify(args: argparse.Namespace) -> int:
    result = classify(args.current, args.candidate)
    print(f"action={result.action}")
    print(f"kind={result.kind}")
    print(f"current={result.current}")
    print(f"candidate={result.candidate}")
    return 0


def _cmd_current(args: argparse.Namespace) -> int:
    with open(args.gomod, encoding="utf-8") as fh:
        print(current_sdk_version(fh.read(), args.module))
    return 0


def _cmd_current_module(args: argparse.Namespace) -> int:
    with open(args.gomod, encoding="utf-8") as fh:
        print(current_module(fh.read()))
    return 0


def _cmd_strict(args: argparse.Namespace) -> int:
    if not is_strict_stable(args.version):
        raise SemverError(f"不是严格稳定版：{args.version!r}")
    print(str(parse_semver(args.version)))
    return 0


def _cmd_module_path(args: argparse.Namespace) -> int:
    print(module_path(args.version))
    return 0


def _cmd_go_get(args: argparse.Namespace) -> int:
    print(go_get_spec(args.module, args.version))
    return 0


def _cmd_branch(args: argparse.Namespace) -> int:
    print(update_branch(args.version))
    return 0


def _cmd_tag(args: argparse.Namespace) -> int:
    print(release_tag(args.version))
    return 0


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="CPA SDK semver 升级策略")
    sub = parser.add_subparsers(dest="cmd", required=True)

    p = sub.add_parser("classify")
    p.add_argument("--current", required=True)
    p.add_argument("--candidate", required=True)
    p.set_defaults(func=_cmd_classify)

    p = sub.add_parser("current")
    p.add_argument("--gomod", required=True)
    p.add_argument("--module", required=True)
    p.set_defaults(func=_cmd_current)

    p = sub.add_parser("current-module")
    p.add_argument("--gomod", required=True)
    p.set_defaults(func=_cmd_current_module)

    p = sub.add_parser("strict")
    p.add_argument("--version", required=True)
    p.set_defaults(func=_cmd_strict)

    p = sub.add_parser("module-path")
    p.add_argument("--version", required=True)
    p.set_defaults(func=_cmd_module_path)

    p = sub.add_parser("go-get")
    p.add_argument("--module", required=True)
    p.add_argument("--version", required=True)
    p.set_defaults(func=_cmd_go_get)

    p = sub.add_parser("branch")
    p.add_argument("--version", required=True)
    p.set_defaults(func=_cmd_branch)

    p = sub.add_parser("tag")
    p.add_argument("--version", required=True)
    p.set_defaults(func=_cmd_tag)

    args = parser.parse_args(argv)
    try:
        return args.func(args)
    except SemverError as exc:
        print(f"semver 策略拒绝：{exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
