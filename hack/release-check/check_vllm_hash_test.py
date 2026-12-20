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

"""Tests of check-vllm-hash.py that need no vLLM: python3 -m unittest check_vllm_hash_test"""

import argparse
import contextlib
import importlib.util
import io
import pathlib
import sys
import types
import unittest
from unittest import mock

CHECK = pathlib.Path(__file__).with_name("check-vllm-hash.py")
SPEC = importlib.util.spec_from_file_location("check_vllm_hash", CHECK)
check = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(check)

DTYPES = ["auto", "half", "float16", "bfloat16", "float", "float32"]


def action(*args, **kwargs):
    return argparse.ArgumentParser().add_argument(*args, **kwargs)


def hashes_only(*values):
    """A stand-in for vLLM's hash check: only these values change the hash."""
    return lambda argv: " ".join(argv[1:]) in values


class ValuesTest(unittest.TestCase):
    def test_an_option_with_choices_gets_each_choice_but_its_default(self):
        self.assertEqual(
            check.values_for(
                "--dtype", action("--dtype", choices=DTYPES, default="auto")
            ),
            [["--dtype", choice] for choice in DTYPES[1:]],
        )

    def test_other_options_get_one_value(self):
        for name, option, want in [
            (
                "a value of its own",
                action("--served-model-name"),
                [["--served-model-name", "lmc-check", "lmc-check-alias"]],
            ),
            (
                "a flag",
                action("--enforce-eager", action="store_true"),
                [["--enforce-eager"]],
            ),
            (
                "a flag that is on",
                action(
                    "--prefix-caching",
                    action=argparse.BooleanOptionalAction,
                    default=True,
                ),
                [["--no-prefix-caching"]],
            ),
            (
                "a flag that is on for good",
                action("--always", action="store_const", const=True, default=True),
                [],
            ),
            (
                "a number",
                action("--max-num-seqs", type=int, default=256),
                [["--max-num-seqs", "257"]],
            ),
            (
                "a fraction",
                action("--fraction", type=float, default=0.9),
                [["--fraction", "0.45"]],
            ),
            ("text", action("--host"), [["--host", "127.0.0.2"]]),
            ("other text", action("--root"), [["--root", "lmc-check"]]),
        ]:
            with self.subTest(name):
                self.assertEqual(
                    check.values_for(option.option_strings[0], option), want
                )

    def test_a_choice_that_resolves_to_the_default_does_not_hide_one_that_changes_the_hash(
        self,
    ):
        # tiny-qwen3 is a bfloat16 model, so --dtype bfloat16 hashes as auto does.
        values = check.values_for(
            "--dtype", action("--dtype", choices=DTYPES, default="auto")
        )
        changes = lambda argv: argv[1] != "bfloat16"  # noqa: E731
        state, detail = check.probe(values, changes)
        self.assertEqual(state, "HASHED")
        self.assertEqual(detail, "half, float16, float, float32")


class ConfigHashTest(unittest.TestCase):
    def test_what_vllm_prints_while_it_builds_a_configuration_stays_out_of_the_report(
        self,
    ):
        # vLLM logs at the level of --log-level while it builds the configuration.
        class Config:
            def compute_hash(self):
                return "hash"

        class AsyncEngineArgs:
            @classmethod
            def from_cli_args(cls, args):
                return cls()

            def create_engine_config(self):
                print("DEBUG building")
                print("INFO building", file=sys.stderr)
                return Config()

        arg_utils = types.ModuleType("vllm.engine.arg_utils")
        arg_utils.AsyncEngineArgs = AsyncEngineArgs
        modules = {
            "vllm": types.ModuleType("vllm"),
            "vllm.engine": types.ModuleType("vllm.engine"),
            "vllm.engine.arg_utils": arg_utils,
        }
        report = io.StringIO()
        with (
            mock.patch.dict(sys.modules, modules),
            contextlib.redirect_stdout(report),
            contextlib.redirect_stderr(report),
        ):
            got = check.config_hash(argparse.ArgumentParser(), [])
        self.assertEqual(got, "hash")
        self.assertEqual(report.getvalue(), "")


class ProbeTest(unittest.TestCase):
    VALUES = [["--option", "a"], ["--option", "b"], ["--option", "c"]]

    def test_states(self):
        def refuse(values):
            def changes(argv):
                if argv[1] in values:
                    raise SystemExit(2)
                return False

            return changes

        def fail(values):
            def changes(argv):
                if argv[1] in values:
                    raise ValueError("not for this model")
                return False

            return changes

        for name, changes, want in [
            ("no value changes the hash", hashes_only(), ("ok", "a, b, c")),
            ("the last value changes the hash", hashes_only("c"), ("HASHED", "c")),
            ("two values change the hash", hashes_only("a", "c"), ("HASHED", "a, c")),
            ("vLLM refuses a value", refuse({"b"}), ("REFUSED", "vLLM refused b")),
            (
                "vLLM cannot check a value",
                fail({"b"}),
                ("ok", "a, c; untested b: ValueError('not for this model')"),
            ),
            (
                "vLLM can check no value",
                fail({"a", "b", "c"}),
                (
                    "untested",
                    "a: ValueError('not for this model'); b: ValueError('not for this model'); "
                    "c: ValueError('not for this model')",
                ),
            ),
        ]:
            with self.subTest(name):
                self.assertEqual(check.probe(self.VALUES, changes), want)

    def test_a_refused_value_does_not_hide_one_that_changes_the_hash(self):
        def changes(argv):
            if argv[1] == "a":
                raise SystemExit(2)
            return argv[1] == "c"

        self.assertEqual(check.probe(self.VALUES, changes), ("HASHED", "c"))

    def test_a_flag_shows_no_value(self):
        self.assertEqual(
            check.probe([["--enforce-eager"]], hashes_only("")), ("HASHED", "")
        )


if __name__ == "__main__":
    unittest.main()
