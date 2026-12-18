#!/usr/bin/env python3
"""Tests for deps2list.py: python3 scripts/test_deps2list.py"""
import os
import subprocess
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
SCRIPT = os.path.join(HERE, "deps2list.py")

A, B, C = "a" * 64, "b" * 64, "c" * 64

FLAT = """
vars = {
  'checkout_android': False,
  'checkout_linux': True,
  'checkout_win': False,
  'tool_rev': 'abc',
}
deps = {
  'src/third_party/android_sdk': {
    'dep_type': 'cipd',
    'condition': 'checkout_android',
    'packages': [{'package': 'chromium/android_sdk/platform-tools', 'version': 'v1'}],
  },
  'src/third_party/tool': {
    'dep_type': 'cipd',
    'packages': [{'package': 'infra/tools/tool/${{platform}}', 'version': Var('tool_rev')}],
  },
  'src/third_party/node': {
    'dep_type': 'gcs',
    'condition': 'checkout_linux',
    'bucket': 'chromium-nodejs',
    'objects': [
      {'object_name': 'aaa111', 'sha256sum': '%s', 'size_bytes': 123,
       'generation': 1700000000000001, 'condition': 'host_os == "linux"'},
      {'object_name': 'bbb222', 'sha256sum': '%s', 'size_bytes': 456,
       'generation': 1700000000000002, 'condition': 'host_os == "mac"'},
    ],
  },
  'src/third_party/win_only': {
    'dep_type': 'gcs',
    'condition': 'checkout_win',
    'bucket': 'win-bucket',
    'objects': [{'object_name': 'ccc333', 'sha256sum': '%s', 'size_bytes': 9, 'generation': 5}],
  },
  'src/buildtools/linux64-format:abc123': {
    'url': 'gs://chromium-clang-format/abc123',
    'condition': 'host_os == "linux" and host_cpu == "x64"',
  },
  'src/buildtools/mac_arm64-format:def456': {
    'url': 'gs://chromium-clang-format/def456',
    'condition': 'host_os == "mac" and host_cpu == "arm64"',
  },
  'src/git/dep': {'url': 'https://example.com/repo.git@deadbeef'},
}
""" % (A, B, C)


class Deps2ListTest(unittest.TestCase):
    def run_script(self, *args):
        with tempfile.TemporaryDirectory() as d:
            flat = os.path.join(d, "flat.deps")
            gcs = os.path.join(d, "gcs.txt")
            with open(flat, "w") as f:
                f.write(FLAT)
            p = subprocess.run([sys.executable, SCRIPT, flat, "--gcs-out", gcs, *args],
                               capture_output=True, text=True)
            lines = []
            if os.path.exists(gcs):
                with open(gcs) as f:
                    lines = f.read().splitlines()
            return p, p.stdout.splitlines(), lines

    def test_linux_profile(self):
        p, cipd, gcs = self.run_script("--platform", "linux-amd64", "--platform", "mac-arm64",
                                       "--set", "host_os=linux", "--set", "host_cpu=x64")
        self.assertEqual(p.returncode, 0, p.stderr)
        # the android package is skipped by its condition, ${{platform}} is
        # expanded, and a name that came from the expansion is marked optional
        self.assertEqual(cipd, ["infra/tools/tool/linux-amd64 abc optional",
                                "infra/tools/tool/mac-arm64 abc optional"])
        # only the objects whose own condition holds; the pins are kept, and a
        # gs:// url, which is how `gclient flatten` prints a GCS dependency,
        # gives a bare "bucket/object"
        self.assertEqual(gcs, ["chromium-clang-format/abc123",
                               "chromium-nodejs/aaa111#1700000000000001 sha256=%s size=123" % A])

    def test_windows_android_profile(self):
        p, cipd, gcs = self.run_script("--platform", "linux-amd64", "--set", "host_os=win", "--set", "host_cpu=x64",
                                       "--set", "checkout_android=true", "--set", "checkout_win=true",
                                       "--set", "checkout_linux=false")
        self.assertEqual(p.returncode, 0, p.stderr)
        # a name without ${{platform}} is required, so it has no marker
        self.assertIn("chromium/android_sdk/platform-tools v1", cipd)
        self.assertEqual(gcs, ["win-bucket/ccc333#5 sha256=%s size=9" % C])

    def test_mac_arm64_gs_url(self):
        p, _, gcs = self.run_script("--platform", "mac-arm64", "--set", "host_os=mac",
                                    "--set", "host_cpu=arm64", "--set", "checkout_linux=false")
        self.assertEqual(p.returncode, 0, p.stderr)
        self.assertEqual(gcs, ["chromium-clang-format/def456"])

    def test_unknown_variable_is_reported(self):
        p, _, _ = self.run_script("--platform", "linux-amd64")
        self.assertNotEqual(p.returncode, 0)
        self.assertIn("host_os", p.stderr)


if __name__ == "__main__":
    unittest.main()
