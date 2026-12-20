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

"""Asks an installed vLLM which options change the hash of its compiled models.

    python -I check-vllm-hash.py MODEL_DIR [REPO_ROOT]

The cache identity leaves out the options in serveOnlyFlags
(pkg/kernelcache/identity/runtime.go), and leaves out the factors of
pkg/kernelcache/identity/factors.go when they are set to their Default. Both are
safe only while vLLM agrees. For each serve-only option that this vLLM has, it
builds vLLM's configuration as `vllm serve` does, with the option set to a value
other than its default, or to each of its choices, and compares vLLM's own config
hash with the one built without it. For each factor with a Default, an option or
an environment variable, it compares that Default with vLLM's. It prints one line
for each and exits 1 when an option changes the hash or a default differs, and
when it finds none of them in the code.

It needs no GPU: without one it pretends to have an NVIDIA GPU of compute
capability 12.0, which only decides defaults that depend on the GPU.
"""

import argparse
import contextlib
import io
import os
import pathlib
import re
import sys

# Values for options whose default cannot be told apart from a value, or that need one
# of a certain form. Every other option gets a value from its type and default.
VALUES = {
    "--served-model-name": ["lmc-check", "lmc-check-alias"],
    "--chat-template": ["{{ messages }}"],
    "--download-dir": ["/tmp/lmc-check-download"],
    "--hf-token": ["lmc-check"],
    "--host": ["127.0.0.2"],
    "--port": ["8123"],
    "--root-path": ["/lmc-check"],
    "--api-key": ["lmc-check"],
    "--response-role": ["lmc-check"],
    "--allowed-origins": ['["https://example.com"]'],
    "--allowed-methods": ['["GET"]'],
    "--allowed-headers": ['["X-Lmc-Check"]'],
    "--uds": ["/tmp/lmc-check.sock"],
    "--api-server-count": ["2"],
    "--max-log-len": ["16"],
    "--gpu-memory-utilization": ["0.5"],
    "--swap-space": ["1"],
    "--reasoning-parser": ["deepseek_r1"],
}


def repo_items(repo):
    runtime = (repo / "pkg/kernelcache/identity/runtime.go").read_text()
    block = re.search(
        r"var serveOnlyFlags = map\[string\]int\{(.*?)\n\}", runtime, re.S
    )
    serve_only = (
        re.findall(r'"(--[a-z0-9-]+)":\s*-?\d', block.group(1)) if block else []
    )
    factors_go = (repo / "pkg/kernelcache/identity/factors.go").read_text()
    defaults = []
    for aliases, default in re.findall(
        r'OptionAliases:\s*\[\]string\{([^}]*)\}[^\n]*?Default:\s*"([^"]*)"', factors_go
    ):
        defaults.append((re.findall(r'"(--[a-z0-9-]+)"', aliases)[0], default))
    env_defaults = re.findall(
        r'EnvironmentName:\s*"([A-Z0-9_]+)"[^\n]*?Default:\s*"([^"]*)"', factors_go
    )
    # A check that finds nothing to ask passes whatever vLLM does: the code it reads moved.
    for found, what in (
        (serve_only, "serve-only options in runtime.go"),
        (defaults, "option defaults in factors.go"),
        (env_defaults, "environment defaults in factors.go"),
    ):
        if not found:
            sys.exit(f"found no {what}: update repo_items to the code")
    return serve_only, defaults, env_defaults


def env_default(name):
    """Returns vLLM's value of an environment variable that is not set, or MISSING."""
    import vllm.envs

    getter = vllm.envs.environment_variables.get(name)
    if getter is None:
        return MISSING
    saved = os.environ.pop(name, None)
    try:
        return getter()
    finally:
        if saved is not None:
            os.environ[name] = saved


MISSING = object()


def pretend_gpu():
    import torch

    if torch.cuda.is_available():
        return False
    import vllm.platforms

    # Without a driver, vLLM's CUDA extension loads only with lazy binding, against a
    # stand-in libcuda.so.1 on LD_LIBRARY_PATH: nothing here calls the driver.
    sys.setdlopenflags(os.RTLD_LAZY | os.RTLD_GLOBAL)
    from vllm.platforms.cuda import CudaPlatform
    from vllm.platforms.interface import DeviceCapability

    class CheckPlatform(CudaPlatform):
        @classmethod
        def get_device_capability(cls, device_id=0):
            return DeviceCapability(major=12, minor=0)

        @classmethod
        def get_device_name(cls, device_id=0):
            return "NVIDIA RTX PRO 4500 Blackwell Server Edition"

        @classmethod
        def get_device_total_memory(cls, device_id=0):
            return 32 << 30

        @classmethod
        def is_fully_connected(cls, physical_device_ids):
            return True

        @classmethod
        def get_device_uuid(cls, device_id=0):
            return "GPU-00000000-0000-0000-0000-000000000000"

    vllm.platforms.current_platform = CheckPlatform()
    return True


def serve_parser():
    # `vllm serve` builds its parser with make_arg_parser, whose module moves between releases.
    from vllm.entrypoints.cli.serve import make_arg_parser

    try:
        from vllm.utils.argparse_utils import FlexibleArgumentParser
    except ImportError:
        from vllm.utils import FlexibleArgumentParser
    return make_arg_parser(FlexibleArgumentParser())


def config_hash(parser, argv):
    from vllm.engine.arg_utils import AsyncEngineArgs

    # Argparse prints what it refuses, and vLLM logs while it builds the configuration, at
    # the level of the --log-level it is given: none of it belongs in the report.
    quiet = io.StringIO()
    with contextlib.redirect_stdout(quiet), contextlib.redirect_stderr(quiet):
        args = parser.parse_args(argv)
        config = AsyncEngineArgs.from_cli_args(args).create_engine_config()
    if hasattr(config, "compile_factors"):
        from vllm.config.utils import hash_factors

        return hash_factors(config.compile_factors())
    return config.compute_hash()


def option_actions(parser):
    actions = {}
    for action in parser._actions:
        for option in action.option_strings:
            actions[option] = action
    return actions


def values_for(flag, action):
    """Returns the arguments that set the option to each value to try other than its default."""
    if flag in VALUES:
        return [[flag] + VALUES[flag]]
    if action.nargs == 0:
        if action.default is True:
            negative = [o for o in action.option_strings if o.startswith("--no-")]
            return [negative[:1]] if negative else []
        return [[flag]]
    if action.choices:
        # Each of them: one can resolve to the default, as --dtype bfloat16 does for a
        # bfloat16 model, and hide another that changes the hash.
        return [[flag, str(c)] for c in action.choices if c != action.default]
    if isinstance(action.default, bool):
        return [[flag, str(not action.default).lower()]]
    if isinstance(action.default, int) or action.type is int:
        return [[flag, str((action.default or 6) + 1)]]
    if isinstance(action.default, float) or action.type is float:
        return [[flag, str((action.default or 1.0) / 2)]]
    return [[flag, "lmc-check"]]


def probe(values, changes_hash):
    """Tries an option with each of its values. Returns the state to report and its detail:
    HASHED with the values that change the hash, REFUSED with those that vLLM refuses, ok
    with those it hashes as the default, and untested when it can check none of them."""
    hashed, refused, same, untested = [], [], [], []
    for argv in values:
        value = " ".join(argv[1:])
        try:
            (hashed if changes_hash(argv) else same).append(value)
        except SystemExit:
            # The option takes values of another kind now: give it one in VALUES.
            refused.append(value)
        except Exception as error:
            # vLLM checks some values against the model, such as a reasoning parser's
            # tokens: tiny-qwen3's tokenizer has those of deepseek_r1.
            untested.append(f"{value}: {error!r}"[:160])
    if hashed:
        return "HASHED", ", ".join(hashed)
    if refused:
        return "REFUSED", "vLLM refused " + ", ".join(refused)
    if same:
        detail = ", ".join(same)
        return "ok", detail + ("; untested " + "; ".join(untested) if untested else "")
    return "untested", "; ".join(untested)


def same_default(ours, theirs):
    if isinstance(theirs, bool):
        return ours == str(theirs).lower()
    if theirs is None:
        return ours == ""
    return ours == str(theirs)


def main():
    cli = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    cli.add_argument(
        "model", help="a model folder, such as hack/release-check/tiny-qwen3"
    )
    cli.add_argument("repo", nargs="?", default=".")
    opts = cli.parse_args()
    serve_only, defaults, env_defaults = repo_items(pathlib.Path(opts.repo))

    os.environ.setdefault("VLLM_LOGGING_LEVEL", "ERROR")
    import vllm

    pretended = pretend_gpu()
    print(
        f"vLLM {vllm.__version__}" + (", pretending to have a GPU" if pretended else "")
    )
    parser = serve_parser()
    actions = option_actions(parser)
    base = ["--model", opts.model]
    base_hash = config_hash(parser, base)
    if config_hash(parser, base) != base_hash:
        print("FAILED the config hash differs between two identical configurations")
        return 1
    problems = []

    def report(state, kind, name, detail=""):
        print(f"{state:9} {kind}: {name}" + (f" ({detail})" if detail else ""))
        if state in ("HASHED", "DIFFERENT", "REFUSED"):
            problems.append(f"{kind} {name}")

    for flag in serve_only:
        action = actions.get(flag)
        if action is None:
            report("absent", "serve-only option", flag)
            continue
        values = values_for(flag, action)
        if not values:
            report(
                "skipped", "serve-only option", flag, "no value other than its default"
            )
            continue
        state, detail = probe(
            values, lambda argv: config_hash(parser, base + argv) != base_hash
        )
        report(state, "serve-only option", flag, detail)
    for flag, ours in defaults:
        action = actions.get(flag)
        if action is None:
            report("absent", "factor default", flag)
            continue
        state = "ok" if same_default(ours, action.default) else "DIFFERENT"
        report(state, "factor default", flag, f"ours {ours!r}, vLLM {action.default!r}")
    for name, ours in env_defaults:
        theirs = env_default(name)
        if theirs is MISSING:
            report("absent", "factor default", name)
            continue
        state = "ok" if same_default(ours, theirs) else "DIFFERENT"
        report(state, "factor default", name, f"ours {ours!r}, vLLM {theirs!r}")
    if problems:
        print(f"\n{len(problems)} problems: " + ", ".join(problems))
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
