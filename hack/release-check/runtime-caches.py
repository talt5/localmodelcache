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


"""Finds the caches of an installed runtime that nobody decided on yet.

    runtime-caches.py SITE_PACKAGES [REPO_ROOT]

A kernel library places its cache with a variable. The kernel cache moves the ones that
runtimeCacheFolders in pkg/kernelcache/container.go lists, its built-in caches. This reads the
sources, in Python and in C++, and the shared libraries of vLLM or SGLang and of every package that it
installs, and prints each variable that can place a cache and is neither built in nor in
runtime-caches.json, with the lines that name it. It exits 1 when there is one. Whether such a cache
holds kernels is for a person to decide: see hack/release-check/README.md.
"""

import collections
import json
import mmap
import pathlib
import re
import sys

DECISIONS = "hack/release-check/runtime-caches.json"
CONTAINER = "pkg/kernelcache/container.go"

# The names of variables that place a cache, such as TILELANG_CACHE_DIR, CUDNN_FRONTEND_GEMM_KERNEL_CACHE
# and TRITON_HOME.
PLACES = re.compile(
    r"(?:^|_)CACHE(?:_(?:DIR|PATH|HOME|ROOT|FOLDER|BASE|LOCATION))?$"
    r"|_HOME$|_WORKSPACE_BASE$"
)
# Names that only look like it: switches, and caches of the model's keys and values.
OTHERS = re.compile(
    r"(?:^|_)(?:DISABLE|ENABLE|USE|NO|DEBUG|DUMP|EMPTY)_|(?:^|_)KV_CACHE$"
)
# The files that are read as text. FlashInfer installs the C++ of its kernels, and compiles them when a
# model needs them.
SOURCES = {
    ".py",
    ".c",
    ".cc",
    ".cpp",
    ".cu",
    ".cuh",
    ".h",
    ".hpp",
    ".inc",
    ".inl",
    ".jinja",
}
# How a source names a variable: a string, or a field of a class of variables, as SGLang has.
STRING = re.compile(r"""["']([A-Z][A-Z0-9]*(?:_[A-Z0-9]+)*)["']""")
FIELD = re.compile(
    r"^\s+([A-Z][A-Z0-9]*(?:_[A-Z0-9]+)*)\s*(?::[^=]+)?=\s*Env(?!Bool|Int|Float)\w*\("
)
# A name that starts with a value, such as f"{PACKAGE}_CACHE_DIR".
SUFFIX = re.compile(r"""\}(_[A-Z0-9_]*CACHE_(?:DIR|PATH|HOME|ROOT))["']""")
# How the names end that are looked for in shared libraries, which hold too many others.
LIBRARY_ENDS = [
    b"_CACHE_DIR",
    b"_CACHE_PATH",
    b"_CACHE_HOME",
    b"_CACHE_ROOT",
    b"_CACHE_FOLDER",
    b"_WORKSPACE_BASE",
]
NAME_BYTES = frozenset(b"ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_")
# Names that say nothing without the package that reads them.
SHARED_NAMES = {"CACHE_DIR", "CACHE_PATH", "CACHE_HOME", "XDG_CACHE_HOME"}
SKIPPED_FOLDERS = {"tests", "test", "testing"}
# It installs the runtime, and is not a part of it.
INSTALLER = "pip"


def built_in(repo):
    """The variables of the caches that the webhook moves by default."""
    text = (repo / CONTAINER).read_text()
    block = re.search(
        r"^var runtimeCacheFolders = \[\]CacheFolder\{\n(.*?)^\}", text, re.M | re.S
    )
    if block is None:
        raise SystemExit(f"{CONTAINER} has no runtimeCacheFolders")
    constants = dict(re.findall(r'^\s*(\w+)\s*=\s*"([A-Z0-9_]+)"$', text, re.M))
    names = set()
    for value in re.findall(r"\bEnv:\s*([\w\"]+)", block[1]):
        names.add(value.strip('"') if value.startswith('"') else constants[value])
    if not names:
        raise SystemExit(f"{CONTAINER}: runtimeCacheFolders lists no caches")
    names.update(re.findall(r'"([A-Z][A-Z0-9_]+)":\s*"', block[1]))
    return names


def decisions(repo):
    return json.loads((repo / DECISIONS).read_text())


def left_alone(repo):
    """The other variables that were decided on, with the reason to leave each alone."""
    reasons = {}
    for group in decisions(repo)["leftAlone"]:
        for name in group["variables"]:
            if name in reasons:
                raise SystemExit(f"{DECISIONS} lists {name} twice")
            reasons[name] = group["reason"]
    return reasons


def newer_than_reviewed(root, reviewed):
    """Yields each installed runtime whose version is newer than the one last reviewed."""
    for runtime, last in reviewed.items():
        for info in root.glob(f"{runtime}-*.dist-info"):
            version = info.name.removeprefix(f"{runtime}-").removesuffix(".dist-info")
            print(f"runtime:   {runtime} {version}, reviewed up to {last}")
            if numbers(version) > numbers(last):
                yield runtime, version


def numbers(version):
    return [int(number) for number in re.findall(r"\d+", version)]


def places_cache(name):
    return bool(PLACES.search(name)) and not OTHERS.search(name) and "_" in name


def key(name, package):
    if name in SHARED_NAMES or name.startswith("_"):
        return f"{package}:{name}"
    return name


def in_source(path):
    """Yields the variables that a source names, with the line."""
    for number, line in enumerate(path.read_text(errors="ignore").splitlines(), 1):
        if "CACHE" not in line and "_HOME" not in line and "WORKSPACE_BASE" not in line:
            continue
        for match in STRING.finditer(line):
            if places_cache(match[1]):
                yield match[1], number, line.strip()
        field = FIELD.match(line)
        if field and places_cache(field[1]):
            yield field[1], number, line.strip()
        for match in SUFFIX.finditer(line):
            yield match[1], number, line.strip()


def in_library(path):
    """Returns the variables that a shared library names."""
    names = set()
    with (
        open(path, "rb") as file,
        mmap.mmap(file.fileno(), 0, access=mmap.ACCESS_READ) as data,
    ):
        for ending in LIBRARY_ENDS:
            position = data.find(ending)
            while position >= 0:
                start, end = position, position + len(ending)
                while start > 0 and data[start - 1] in NAME_BYTES:
                    start -= 1
                if end == len(data) or data[end] not in NAME_BYTES:
                    names.add(data[start:end].decode())
                position = data.find(ending, end)
    return names


def scan(root):
    """Returns the uses of each variable in the packages of a site-packages folder."""
    uses = collections.defaultdict(list)
    for path in sorted(root.rglob("*")):
        relative = path.relative_to(root)
        if (
            relative.parts[0] == INSTALLER
            or SKIPPED_FOLDERS.intersection(relative.parts)
            or path.is_symlink()
            or not path.is_file()
        ):
            continue
        package = relative.parts[0].removesuffix(".py")
        if path.suffix in SOURCES:
            for name, number, line in in_source(path):
                uses[key(name, package)].append(f"{relative}:{number}: {line[:150]}")
        elif re.search(r"\.so(\.|$)", path.name) and path.stat().st_size:
            for name in in_library(path):
                uses[key(name, package)].append(f"{relative}: in the library")
    return uses


def main():
    root = pathlib.Path(sys.argv[1])
    repo = pathlib.Path(sys.argv[2] if len(sys.argv) > 2 else ".")
    moved, reasons = built_in(repo), left_alone(repo)
    if twice := sorted(moved.intersection(reasons)):
        print(f"{DECISIONS} leaves built-in caches alone: {', '.join(twice)}")
        return 1
    uses = scan(root)
    if not uses:
        print(f"no variable found under {root}: is it a site-packages folder?")
        return 1
    newer = list(newer_than_reviewed(root, decisions(repo)["reviewed"]))
    print("built in:  " + ", ".join(sorted(moved.intersection(uses))))
    print(f"decided:   {len(set(reasons).intersection(uses))} others in {DECISIONS}")
    undecided = sorted(set(uses) - moved - set(reasons))
    for name in undecided:
        print(f"\nUNDECIDED {name}")
        for use in uses[name][:4]:
            print(f"  {use}")
        if len(uses[name]) > 4:
            print(f"  and {len(uses[name]) - 4} more")
    if undecided:
        print(f"\n{len(undecided)} undecided: {', '.join(undecided)}")
        return 1
    print("undecided: none")
    for runtime, version in newer:
        print(f"Set reviewed.{runtime} to {version} in {DECISIONS}.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
