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


"""Checks that a vLLM source tree still has what the kernel cache relies on.

    check-vllm-source.py VLLM_SOURCE_DIR [REPO_ROOT]

It reads the options and variables of the cache identity from
pkg/kernelcache/identity/factors.go, so the check follows the code. It prints one line for
each item and exits 1 when any is missing. A variable listed in REMOVED_UPSTREAM may be
missing, because factors.go keeps it for older releases.
"""

import pathlib
import re
import sys

# Names that kernelcache/mcv reads from vLLM's cache directory.
CACHE_LAYOUT = [
    "torch_compile_cache",
    "torch_aot_compile",
    "cache_key_factors.json",
    "vllm_compile_cache.py",
    "inductor_cache",
    "triton_cache",
    "rank_",
    "code_hash",
    "compiler_hash",
    "config_hash",
]
# Variables that kernelcache/mcv reads from a cache's key factors, and the cache root.
MCV_ENV = ["VLLM_CACHE_ROOT", "VLLM_TARGET_DEVICE", "VLLM_MAIN_CUDA_VERSION"]
# Variables that factors.go keeps for older vLLM releases after vLLM removed them, with the
# release that removed them. A variable missing from a release passes only when it is here.
REMOVED_UPSTREAM = {"VLLM_ENABLE_PREGRAD_PASSES": "0.35.0"}


def identity_items(repo):
    text = (repo / "pkg/kernelcache/identity/factors.go").read_text()
    envs = sorted(set(re.findall(r'EnvironmentName:\s*"([A-Z0-9_]+)"', text)))
    flags = []
    for aliases in re.findall(r"OptionAliases:\s*\[\]string\{([^}]*)\}", text):
        names = re.findall(r'"(--[a-z0-9-]+)"', aliases)
        if names:
            flags.append(names[0])
    return envs, flags


def main():
    src = pathlib.Path(sys.argv[1])
    repo = pathlib.Path(sys.argv[2] if len(sys.argv) > 2 else ".")
    code = "\n".join(p.read_text(errors="ignore") for p in (src / "vllm").rglob("*.py"))
    envs_py = (src / "vllm/envs.py").read_text()
    arg_utils = (src / "vllm/engine/arg_utils.py").read_text()
    envs, flags = identity_items(repo)
    missing = []

    def check(kind, name, present):
        print(f"{'ok     ' if present else 'MISSING'} {kind}: {name}")
        if not present:
            missing.append(f"{kind} {name}")

    for name in sorted(set(envs + MCV_ENV)):
        if name in REMOVED_UPSTREAM and f'"{name}"' not in envs_py:
            print(f"removed variable: {name} (in vLLM before {REMOVED_UPSTREAM[name]})")
            continue
        check("variable", name, f'"{name}"' in envs_py)
    for flag in flags:
        field = flag[2:].replace("-", "_")
        check(
            "option", flag, re.search(rf"^\s+{field}\s*:", arg_utils, re.M) is not None
        )
    for name in CACHE_LAYOUT:
        check("cache layout", name, name in code)
    check("route", "/health", re.search(r"[\"']/health[\"']", code) is not None)
    if missing:
        print(f"\n{len(missing)} missing: " + ", ".join(missing))
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
