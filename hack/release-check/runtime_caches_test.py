# Copyright 2026 The LocalModelCache Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#    http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Tests of runtime-caches.py that need no runtime: python3 -m unittest runtime_caches_test"""

import contextlib
import importlib.util
import io
import json
import pathlib
import tempfile
import unittest
from unittest import mock

SCAN = pathlib.Path(__file__).with_name("runtime-caches.py")
SPEC = importlib.util.spec_from_file_location("runtime_caches", SCAN)
scan = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(scan)

REPO = SCAN.parents[2]
CONTAINER = """
const (
	other = "OTHER_CACHE_DIR"
)

var runtimeCacheFolders = []CacheFolder{
	// A comment that names NOT_LISTED_CACHE_DIR.
	{Env: "KNOWN_CACHE_DIR", Folder: "known"},
	{Env: other, Folder: "other"},
	{Env: "WITH_CACHE_DIR", Folder: "with", Set: map[string]string{"WITH_CACHE_ENABLED": "1"}},
}
"""


class ScanTest(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = pathlib.Path(folder.name) / "site-packages"
        self.repo = pathlib.Path(folder.name) / "repo"
        self.write(self.repo / scan.CONTAINER, CONTAINER)
        self.decide([{"reason": "Downloads.", "variables": ["MODEL_CACHE_DIR"]}])
        self.package("known/a.py", 'os.getenv("KNOWN_CACHE_DIR")\n')
        self.package("vllm-1.2.0.dist-info/METADATA", "")

    def write(self, path, content):
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(content if isinstance(content, bytes) else content.encode())

    def package(self, path, content):
        self.write(self.root / path, content)

    def decide(self, groups, reviewed="1.2.0"):
        self.write(
            self.repo / scan.DECISIONS,
            json.dumps({"reviewed": {"vllm": reviewed}, "leftAlone": groups}),
        )

    def run_scan(self):
        """Returns the exit status and what the scan prints."""
        out = io.StringIO()
        argv = [str(SCAN), str(self.root), str(self.repo)]
        with mock.patch("sys.argv", argv), contextlib.redirect_stdout(out):
            return scan.main(), out.getvalue()

    def undecided(self):
        status, out = self.run_scan()
        names = [
            line.split()[1] for line in out.splitlines() if line.startswith("UNDECIDED")
        ]
        self.assertEqual(status, 1 if names else 0, out)
        return names

    def test_passes_when_every_cache_is_decided(self):
        self.package("models/a.py", 'os.environ["MODEL_CACHE_DIR"]\n')
        status, out = self.run_scan()
        self.assertEqual(status, 0, out)
        self.assertIn("built in:  KNOWN_CACHE_DIR\n", out)
        self.assertIn("undecided: none", out)
        self.assertNotIn("Set reviewed", out)

    def test_names_a_new_cache_and_where_it_is_used(self):
        self.package(
            "newlib/jit.py", 'import os\nroot = os.getenv("NEWLIB_CACHE_DIR")\n'
        )
        status, out = self.run_scan()
        self.assertEqual(status, 1)
        self.assertIn(
            'UNDECIDED NEWLIB_CACHE_DIR\n  newlib/jit.py:2: root = os.getenv("NEWLIB_CACHE_DIR")\n',
            out,
        )

    def test_finds_the_ways_to_name_a_variable(self):
        for name, content in {
            "A_CACHE_DIR": "os.environ.get('A_CACHE_DIR', '')",
            "A_CACHE_PATH": 'E = "A_CACHE_PATH"',
            "A_KERNEL_CACHE": 'os.getenv("A_KERNEL_CACHE")',
            "A_HOME": 'os.getenv("A_HOME")',
            "A_WORKSPACE_BASE": 'os.getenv("A_WORKSPACE_BASE")',
            "A_FIELD_CACHE_DIR": "    A_FIELD_CACHE_DIR = EnvStr(None)",
            "A_TYPED_CACHE_DIR": "    A_TYPED_CACHE_DIR: EnvField = EnvStr(None)",
            # These say nothing without their package.
            "newlib:_CACHE_DIR": 'os.getenv(f"{NAME}_CACHE_DIR")',
            "newlib:XDG_CACHE_HOME": 'os.getenv("XDG_CACHE_HOME")',
        }.items():
            with self.subTest(name):
                self.package("newlib/a.py", content + "\n")
                self.assertEqual(self.undecided(), [name])

    def test_skips_what_places_no_cache(self):
        for content in [
            'os.getenv("A_DISABLE_CACHE")',
            'os.getenv("USE_KERNEL_CACHE")',
            'os.getenv("A_KV_CACHE")',
            'os.getenv("A_CACHE_SIZE")',
            'os.getenv("CACHE")',
            '"a_cache_dir"',
            "    A_FIELD_CACHE = EnvBool(True)",
            "A_CONSTANT_CACHE_DIR = 1",
        ]:
            with self.subTest(content):
                self.package("newlib/a.py", content + "\n")
                self.assertEqual(self.undecided(), [])

    def test_skips_the_installer(self):
        self.package("pip/_internal/a.py", 'os.getenv("USER_CACHE_DIR")\n')
        self.package("newlib/pip/a.py", 'os.getenv("NEWLIB_CACHE_DIR")\n')
        self.assertEqual(self.undecided(), ["NEWLIB_CACHE_DIR"])

    def test_skips_the_tests_of_a_package(self):
        self.package("newlib/tests/a.py", 'os.getenv("NEWLIB_CACHE_DIR")\n')
        self.assertEqual(self.undecided(), [])

    def test_reads_the_sources_that_a_package_compiles(self):
        # FlashInfer ships the C++ of its kernels, and compiles it when a model needs it.
        for suffix in [
            "c",
            "cc",
            "cpp",
            "cu",
            "cuh",
            "h",
            "hpp",
            "inc",
            "inl",
            "jinja",
        ]:
            with self.subTest(suffix):
                source = self.root / f"newlib/data/csrc/a.{suffix}"
                self.write(source, 'char const* dir = getenv("NEWLIB_CACHE_DIR");\n')
                self.assertEqual(self.undecided(), ["NEWLIB_CACHE_DIR"])
                source.unlink()
        self.package("newlib/README.md", 'Set "NEWLIB_CACHE_DIR".\n')
        self.package("newlib/data/csrc/a.cuh", "#ifndef NEWLIB_CACHE_DIR\n")
        self.assertEqual(self.undecided(), [])

    def test_reads_shared_libraries(self):
        self.package("newlib/_C.so", b"\x7fELF\0NEWLIB_CACHE_DIR\0x\0")
        self.package("newlib/lib.so.1", b"\x7fELF\0XDG_CACHE_HOME")
        self.package("newlib/b.so", b"\x7fELF\0A_CACHE_DIRECTORY\0")
        self.package("newlib/empty.so", b"")
        self.assertEqual(
            self.undecided(), ["NEWLIB_CACHE_DIR", "newlib:XDG_CACHE_HOME"]
        )

    def test_knows_the_built_in_caches_and_what_they_switch_on(self):
        self.assertEqual(
            scan.built_in(self.repo),
            {
                "KNOWN_CACHE_DIR",
                "OTHER_CACHE_DIR",
                "WITH_CACHE_DIR",
                "WITH_CACHE_ENABLED",
            },
        )

    def test_refuses_a_cache_that_is_built_in_and_left_alone(self):
        self.decide([{"reason": "Downloads.", "variables": ["KNOWN_CACHE_DIR"]}])
        status, out = self.run_scan()
        self.assertEqual(status, 1)
        self.assertIn("leaves built-in caches alone: KNOWN_CACHE_DIR", out)

    def test_refuses_a_variable_that_is_listed_twice(self):
        group = {"reason": "Downloads.", "variables": ["MODEL_CACHE_DIR"]}
        self.decide([group, group])
        with self.assertRaisesRegex(SystemExit, "lists MODEL_CACHE_DIR twice"):
            self.run_scan()

    def test_refuses_to_pass_without_a_list_or_a_runtime(self):
        self.write(self.repo / scan.CONTAINER, "package kernelcache\n")
        with self.assertRaisesRegex(SystemExit, "no runtimeCacheFolders"):
            self.run_scan()
        self.write(self.repo / scan.CONTAINER, CONTAINER)
        self.root = self.root.parent / "missing"
        self.assertEqual(self.run_scan()[0], 1)

    def test_says_when_the_runtime_is_newer_than_the_last_review(self):
        for reviewed, newer in {"1.1.9": True, "1.2.0": False, "1.10.0": False}.items():
            with self.subTest(reviewed):
                self.decide([], reviewed)
                status, out = self.run_scan()
                self.assertEqual(status, 0, out)
                self.assertIn(f"vllm 1.2.0, reviewed up to {reviewed}\n", out)
                self.assertEqual("Set reviewed.vllm to 1.2.0" in out, newer, out)


class RepositoryTest(unittest.TestCase):
    def test_reads_the_lists_of_this_repository(self):
        built_in, reasons = scan.built_in(REPO), scan.left_alone(REPO)
        self.assertIn("CUDA_CACHE_PATH", built_in)
        self.assertIn("SGLANG_CACHE_DIR", built_in)
        self.assertFalse(built_in.intersection(reasons))
        self.assertTrue(all(reasons.values()))
        self.assertEqual(set(scan.decisions(REPO)["reviewed"]), {"vllm", "sglang"})


if __name__ == "__main__":
    unittest.main()
