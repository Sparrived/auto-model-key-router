#!/usr/bin/env python3
"""cpa_semver 策略的单元测试（红绿门禁）。

运行：python3 -m unittest discover -s .github/scripts -p 'test_*.py' -v
"""
import importlib.util
import pathlib
import sys
import unittest

_MODULE_PATH = pathlib.Path(__file__).with_name("cpa_semver.py")


def _load():
    spec = importlib.util.spec_from_file_location("cpa_semver", _MODULE_PATH)
    if spec is None or spec.loader is None:
        raise ImportError(f"无法加载 {_MODULE_PATH}")
    module = importlib.util.module_from_spec(spec)
    # dataclass 需要模块已登记在 sys.modules 中才能解析注解。
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


class SemverPolicyTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.mod = _load()

    # ---- 版本解析 ----
    def test_parse_valid_stable(self):
        v = self.mod.parse_semver("v8.2.1")
        self.assertEqual((v.major, v.minor, v.patch), (8, 2, 1))
        self.assertEqual(str(v), "8.2.1")

    def test_parse_strict_leading_v_only(self):
        self.assertEqual(str(self.mod.parse_semver("8.2.1")), "8.2.1")
        for bad in ("vv8.2.1", "V8.2.1", "refs/tags/v8.2.1"):
            with self.assertRaises(self.mod.SemverError, msg=bad):
                self.mod.parse_semver(bad)

    def test_parse_rejects_invalid(self):
        for bad in (
            "",
            "v8.2",
            "v8",
            "v8.2.1.0",
            "v8.02.1",
            "v8.2.1-",
            "v8.2.1+",
            "v8.2.1-rc1",
            "v8.2.1+meta",
            "v8.2.1-alpha",
            "v8.2.1-0",
            "v08.2.1",
            "v8.2.1\n",
            " v8.2.1",
            "v8.2.x",
            "latest",
            "v1.2.3.4",
        ):
            with self.assertRaises(self.mod.SemverError, msg=repr(bad)):
                self.mod.parse_semver(bad)

    def test_is_strict_stable(self):
        self.assertTrue(self.mod.is_strict_stable("v8.2.1"))
        self.assertTrue(self.mod.is_strict_stable("8.2.1"))
        for bad in ("v8.2.1-rc.1", "v8.2.1+build", "v8.2", "nightly", "v0.0.0", ""):
            self.assertFalse(self.mod.is_strict_stable(bad), bad)

    # ---- 策略判定 ----
    def test_patch_upgrade_is_pr(self):
        r = self.mod.classify("v8.1.35", "v8.1.36")
        self.assertEqual(r.action, "pr")
        self.assertEqual(r.kind, "patch")

    def test_minor_upgrade_is_pr(self):
        r = self.mod.classify("v8.1.35", "v8.2.0")
        self.assertEqual(r.action, "pr")
        self.assertEqual(r.kind, "minor")

    def test_major_upgrade_is_issue(self):
        r = self.mod.classify("v8.1.35", "v9.0.0")
        self.assertEqual(r.action, "issue")
        self.assertEqual(r.kind, "major")

    def test_same_version_is_noop(self):
        r = self.mod.classify("v8.1.35", "v8.1.35")
        self.assertEqual(r.action, "noop")
        self.assertEqual(r.kind, "none")

    def test_downgrade_is_never_applied(self):
        for current, candidate in (
            ("v8.1.35", "v8.1.34"),
            ("v8.2.0", "v8.1.99"),
            ("v9.0.0", "v8.99.99"),
            ("v8.1.35", "v7.0.0"),
        ):
            r = self.mod.classify(current, candidate)
            self.assertEqual(r.action, "downgrade", (current, candidate))
            self.assertNotIn(r.action, ("pr", "issue"))

    def test_invalid_current_raises(self):
        with self.assertRaises(self.mod.SemverError):
            self.mod.classify("not-a-version", "v8.1.36")

    def test_invalid_candidate_raises(self):
        for cand in ("v8.1.36-rc1", "v8.1.36+build", "v8.1", "garbage", ""):
            with self.assertRaises(self.mod.SemverError, msg=cand):
                self.mod.classify("v8.1.35", cand)

    # ---- 当前 SDK 版本提取 ----
    def test_current_sdk_from_gomod(self):
        gomod = (
            "module example\n\nrequire (\n"
            "\tgithub.com/router-for-me/CLIProxyAPI/v8 v8.1.35\n"
            "\tgithub.com/gin-gonic/gin v1.10.1\n)\n"
        )
        self.assertEqual(
            self.mod.current_sdk_version(gomod, "github.com/router-for-me/CLIProxyAPI/v8"),
            "v8.1.35",
        )

    def test_current_sdk_from_gomod_ignores_indirect_and_other_major(self):
        gomod = (
            "require (\n"
            "\tgithub.com/router-for-me/CLIProxyAPI/v7 v7.9.9 // indirect\n"
        )
        with self.assertRaises(self.mod.SemverError):
            self.mod.current_sdk_version(gomod, "github.com/router-for-me/CLIProxyAPI/v8")

    def test_current_module_from_gomod(self):
        gomod = (
            "module example\n\nrequire (\n"
            "\tgithub.com/router-for-me/CLIProxyAPI/v8 v8.1.35\n"
            "\tgithub.com/router-for-me/CLIProxyAPI/v7 v7.9.9 // indirect\n"
            ")\n"
        )
        self.assertEqual(
            self.mod.current_module(gomod),
            "github.com/router-for-me/CLIProxyAPI/v8",
        )

    def test_current_module_rejects_missing_or_ambiguous(self):
        for gomod in (
            "module example\nrequire github.com/gin-gonic/gin v1.10.1\n",
            "require (\n\tgithub.com/router-for-me/CLIProxyAPI/v8 v8.1.35\n"
            "\tgithub.com/router-for-me/CLIProxyAPI/v9 v9.0.0\n)\n",
        ):
            with self.assertRaises(self.mod.SemverError):
                self.mod.current_module(gomod)

    def test_current_sdk_from_gomod_missing_raises(self):
        gomod = "module example\nrequire github.com/gin-gonic/gin v1.10.1\n"
        with self.assertRaises(self.mod.SemverError):
            self.mod.current_sdk_version(gomod, "github.com/router-for-me/CLIProxyAPI/v8")

    # ---- 模块路径与版本映射 ----
    def test_module_path_tracks_major(self):
        self.assertEqual(self.mod.module_path("v8.1.35"), "github.com/router-for-me/CLIProxyAPI/v8")
        self.assertEqual(self.mod.module_path("v9.0.0"), "github.com/router-for-me/CLIProxyAPI/v9")
        with self.assertRaises(self.mod.SemverError):
            self.mod.module_path("0.1.0")

    def test_go_get_spec_requires_exact_version(self):
        self.assertEqual(
            self.mod.go_get_spec("github.com/router-for-me/CLIProxyAPI/v8", "v8.1.36"),
            "github.com/router-for-me/CLIProxyAPI/v8@v8.1.36",
        )
        for bad in ("v8.1.36-rc1", "latest", "v8.1", "v8.1.36+meta"):
            with self.assertRaises(self.mod.SemverError, msg=bad):
                self.mod.go_get_spec("github.com/router-for-me/CLIProxyAPI/v8", bad)

    # ---- 固定分支 / tag 命名 ----
    def test_update_branch_is_fixed_and_versioned(self):
        b = self.mod.update_branch("v8.1.36")
        self.assertEqual(b, "cpa-update/v8.1.36")
        self.assertEqual(b, self.mod.update_branch("v8.1.36"))

    def test_release_tag_has_no_v_prefix_and_not_latest(self):
        tag = self.mod.release_tag("v8.1.36")
        self.assertEqual(tag, "cpa-worker-v8.1.36")
        self.assertFalse(tag.startswith("v"))
        self.assertNotIn("latest", tag.lower())

    def test_release_tag_rejects_invalid(self):
        for bad in ("v8.1.36-rc1", "latest", ""):
            with self.assertRaises(self.mod.SemverError):
                self.mod.release_tag(bad)


if __name__ == "__main__":
    unittest.main()
