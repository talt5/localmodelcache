#!/usr/bin/env python3
"""Capture what the runtime compiled, push it, and write the result to the termination message.

The kernel cache controller adds this program to a Pod as an ephemeral container once the
runtime is ready. It packs what changed in the runtime's cache folder since the runtime started,
pushes the image, writes the result to its termination message and exits. It has no resources of
its own, so it gives way to the runtime: it runs at the lowest CPU priority, and the kernel ends
it before the runtime when the Pod runs out of memory.
"""

import contextlib
import json
import logging
import os
import signal
import subprocess
import time
from datetime import datetime, timezone


logging.basicConfig(level=logging.INFO, format="%(levelname)s: %(message)s")
logger = logging.getLogger("mcv-capture")

RESULT_PATH = os.environ.get("MCV_RESULT_PATH", "/tmp/mcv/result.json")
TERMINATION_LOG = os.environ.get("MCV_TERMINATION_LOG", "/dev/termination-log")
CAPTURE_CONFIG_VERSION = 2
CREATE_RETRY_ATTEMPTS = 3
CREATE_RETRY_DELAY_SECONDS = 15
COMMAND_TERMINATION_TIMEOUT_SECONDS = 10
# mcv --create found files, but no cache that it can pack.
MCV_EXIT_NO_KERNELS = 5
# mcv --create found more than --size-limit to pack.
MCV_EXIT_TOO_LARGE = 6
# The most that a message in the status of the KernelCacheCapture holds.
MAX_MESSAGE_LENGTH = 1024
# The kubelet keeps at most 4096 bytes of a termination message.
MAX_TERMINATION_MESSAGE_BYTES = 4096


def env_seconds(name, default):
    try:
        value = int(os.environ.get(name, default))
    except ValueError:
        return default
    return value if value > 0 else default


# The controller gives up on a capture after an hour. The program ends before, and says why.
DEADLINE_SECONDS = env_seconds("MCV_CAPTURE_DEADLINE_SECONDS", 50 * 60)
# The kubelet copies the registry access that the controller wrote into the Pod's volume within
# about a minute.
ACCESS_TIMEOUT_SECONDS = env_seconds("MCV_ACCESS_TIMEOUT_SECONDS", 5 * 60)


class CaptureConfigurationError(RuntimeError):
    """The configuration cannot be used for capture."""


class DeadlineExceeded(RuntimeError):
    """The capture did not finish in time."""


class Stopped(Exception):
    """The container was asked to stop, as when its Pod is deleted."""


def timestamp():
    return datetime.now(timezone.utc).isoformat().replace("+00:00", "Z")


def lower_priority():
    """Give way to the runtime, which shares the Pod's CPU and memory with this container."""
    with contextlib.suppress(OSError):
        os.nice(19)
    # Raising one's own score needs no privilege.
    with contextlib.suppress(OSError):
        with open("/proc/self/oom_score_adj", "w", encoding="utf-8") as file:
            file.write("1000")


def capture_config():
    value = os.environ.get("MCV_CAPTURE_CONFIG", "")
    if not value:
        raise CaptureConfigurationError("MCV_CAPTURE_CONFIG is required")
    try:
        config = json.loads(value)
    except json.JSONDecodeError as error:
        raise CaptureConfigurationError("MCV_CAPTURE_CONFIG must contain valid JSON") from error
    if not isinstance(config, dict):
        raise CaptureConfigurationError("MCV_CAPTURE_CONFIG must contain a JSON object")
    if config.get("version") != CAPTURE_CONFIG_VERSION:
        raise CaptureConfigurationError("MCV_CAPTURE_CONFIG has an unsupported version")
    for key in ("cacheDir", "targetImage", "changedAfter"):
        value = config.get(key)
        if not isinstance(value, str) or not value:
            raise CaptureConfigurationError(f"MCV_CAPTURE_CONFIG.{key} is required")
    if not isinstance(config.get("cachePaths", []), list):
        raise CaptureConfigurationError("MCV_CAPTURE_CONFIG.cachePaths must be an array")
    return config


def runtime_cache_path(config):
    """Return the cache path in the runtime's container, which users know, unlike this one's."""
    cache_paths = config.get("cachePaths") or [{}]
    path = cache_paths[0].get("containerPath") if isinstance(cache_paths[0], dict) else None
    return path or config.get("cacheDir", "")


def remaining(deadline):
    left = deadline - time.monotonic()
    if left <= 0:
        raise DeadlineExceeded(f"the capture did not finish in {DEADLINE_SECONDS} seconds")
    return left


def handle_stop(signum, _frame):
    raise Stopped(signum)


def run_command(command, deadline):
    """Run a command in its own process group, and end the group when the capture must stop."""
    process = subprocess.Popen(command, start_new_session=True)
    try:
        returncode = process.wait(timeout=remaining(deadline))
    except subprocess.TimeoutExpired as error:
        terminate_process(process)
        raise DeadlineExceeded(f"the capture did not finish in {DEADLINE_SECONDS} seconds") from error
    except BaseException:
        terminate_process(process)
        raise
    if returncode != 0:
        raise subprocess.CalledProcessError(returncode, command)


def terminate_process(process):
    if process.poll() is not None:
        return
    with contextlib.suppress(ProcessLookupError):
        os.killpg(process.pid, signal.SIGTERM)
    try:
        process.wait(timeout=COMMAND_TERMINATION_TIMEOUT_SECONDS)
    except subprocess.TimeoutExpired:
        with contextlib.suppress(ProcessLookupError):
            os.killpg(process.pid, signal.SIGKILL)
        process.wait()


def run_mcv(arguments, deadline):
    """Run mcv, which writes its result or why it failed to RESULT_PATH."""
    # An earlier attempt can have left its own.
    with contextlib.suppress(FileNotFoundError):
        os.remove(RESULT_PATH)
    run_command(["/mcv", *arguments, "--result", RESULT_PATH], deadline)


def mcv_failure(error):
    """Say why mcv failed: in its own words, unless it ended before it could write them."""
    if error.returncode == -signal.SIGKILL:
        return "mcv was killed, most likely because the Pod ran out of memory"
    if error.returncode < 0:
        return f"mcv was ended by signal {-error.returncode}"
    message = None
    with contextlib.suppress(OSError, ValueError, AttributeError):
        with open(RESULT_PATH, encoding="utf-8") as file:
            message = json.load(file).get("message")
    return message or f"mcv exit code {error.returncode}"


def read_json(path):
    with contextlib.suppress(OSError, json.JSONDecodeError):
        with open(path, encoding="utf-8") as file:
            value = json.load(file)
        if isinstance(value, dict):
            return value
    return None


def wait_for_registry_access(deadline):
    """Wait until the registry token that the controller issued reaches this container."""
    path = os.environ.get("MCV_REGISTRY_ACCESS_FILE", "")
    if not path:
        return
    until = min(deadline, time.monotonic() + ACCESS_TIMEOUT_SECONDS)
    while True:
        access = read_json(path)
        if access is not None and access.get("token"):
            return
        if time.monotonic() >= until:
            raise RuntimeError(
                f"registry access did not arrive in {ACCESS_TIMEOUT_SECONDS} seconds; "
                "the events of the KernelCacheCapture say why"
            )
        time.sleep(2)


def create_image(config, deadline):
    arguments = [
        "--create",
        "--builder",
        "oci",
        "--image",
        config["targetImage"],
        "--dir",
        config["cacheDir"],
        "--changed-after",
        config["changedAfter"],
    ]
    # Pods look for the cache where the capture says it is, whatever the runtime compiled.
    cache_paths = config.get("cachePaths") or [{}]
    if isinstance(cache_paths[0], dict) and cache_paths[0].get("ociPath"):
        arguments += ["--oci-path", cache_paths[0]["ociPath"]]
    size_limit = config.get("sizeLimitBytes")
    if isinstance(size_limit, int) and not isinstance(size_limit, bool) and size_limit > 0:
        arguments += ["--size-limit", str(size_limit)]
    for attempt in range(1, CREATE_RETRY_ATTEMPTS + 1):
        try:
            run_mcv(arguments, deadline)
            return
        except subprocess.CalledProcessError as error:
            # A registry can be down for a moment.
            if (
                error.returncode in (MCV_EXIT_NO_KERNELS, MCV_EXIT_TOO_LARGE)
                or attempt == CREATE_RETRY_ATTEMPTS
            ):
                raise
            logger.warning(
                "Creating or pushing the cache image failed; retrying (%s/%s): %s",
                attempt,
                CREATE_RETRY_ATTEMPTS,
                mcv_failure(error),
            )
            time.sleep(min(CREATE_RETRY_DELAY_SECONDS * attempt, remaining(deadline)))


def unchanged_message(cache_dir, runtime_path):
    try:
        with os.scandir(cache_dir) as entries:
            empty = next(entries, None) is None
    except OSError:
        empty = False
    if empty:
        return (
            f"the runtime wrote nothing under {runtime_path}: its container was ready before the "
            "runtime started, or the runtime does not use the cache variables of its container, "
            "such as VLLM_CACHE_ROOT, for example because its start script sets others"
        )
    return f"the runtime added no kernels under {runtime_path} after it started"


def capture_result(config):
    result = read_json(RESULT_PATH)
    if result is None:
        raise RuntimeError("mcv wrote no result")
    result = {key: value for key, value in result.items() if value is not None}
    if result.get("state") == "Unchanged":
        result.setdefault(
            "message", unchanged_message(config["cacheDir"], runtime_cache_path(config))
        )
    return result


def failure_result(reason, message):
    return {"state": "Failed", "reason": reason, "message": message, "completedAt": timestamp()}


def termination_message(result):
    """Return the result as the termination message, which holds at most 4096 bytes."""
    result = dict(result)
    if isinstance(result.get("message"), str):
        result["message"] = result["message"][:MAX_MESSAGE_LENGTH]
    data = json.dumps(result, separators=(",", ":"))
    while len(data.encode("utf-8")) > MAX_TERMINATION_MESSAGE_BYTES and result.get("message"):
        result["message"] = result["message"][: len(result["message"]) // 2]
        data = json.dumps(result, separators=(",", ":"))
    return data


def finish(result):
    """Write the result to the termination message, and return the exit code."""
    message = termination_message(result)
    try:
        with open(TERMINATION_LOG, "w", encoding="utf-8") as file:
            file.write(message)
    except OSError as error:
        # The kubelet takes the end of the log instead.
        logger.error("Cannot write the termination message: %s", error)
    logger.info("Result: %s", message)
    return 0 if result.get("state") in ("Succeeded", "Unchanged", "Used", "Ignored") else 1


def capture():
    """Run the capture and return its result."""
    deadline = time.monotonic() + DEADLINE_SECONDS
    runtime_path = ""
    try:
        config = capture_config()
        runtime_path = runtime_cache_path(config)
        logger.info(
            "Capturing what changed under %s after %s into %s",
            runtime_path,
            config["changedAfter"],
            config["targetImage"],
        )
        wait_for_registry_access(deadline)
        create_image(config, deadline)
        return capture_result(config)
    except subprocess.CalledProcessError as error:
        if error.returncode == MCV_EXIT_NO_KERNELS:
            return failure_result(
                "NoKernels", f"nothing to capture under {runtime_path}: {mcv_failure(error)}"
            )
        if error.returncode == MCV_EXIT_TOO_LARGE:
            return failure_result(
                "CacheTooLarge",
                f"the cache under {runtime_path} was not captured: {mcv_failure(error)}",
            )
        return failure_result(
            "CaptureFailed",
            f"creating or pushing the cache image failed {CREATE_RETRY_ATTEMPTS} times, and "
            f"another Pod of the revision captures again; the last failure: {mcv_failure(error)}",
        )
    except Stopped:
        return failure_result("CaptureFailed", "the capture container was stopped")
    except (OSError, RuntimeError, ValueError) as error:
        return failure_result("CaptureFailed", f"KernelCache capture failed: {error}")


CHECK_CONFIG_VERSION = 1
# The folder in which vLLM keeps what torch.compile made, under its cache folder.
COMPILE_CACHE = "torch_compile_cache"
# The folder in it for ahead-of-time compiled models, each in a folder of its own.
AOT_COMPILE_CACHE = "torch_aot_compile"
# The check names this many new folders at most, and counts the others.
MAX_NAMED_FOLDERS = 5
# The CUDA driver's JIT cache, which the driver fills on each start whatever the runtime loaded.
DRIVER_CACHE = "nv"
# What the files start with that compilers of kernels write. pkg/cache/kernels.go has the same list,
# for the capture.
KERNEL_SIGNATURES = (
    b"\x7fELF",  # shared libraries, cubins and AMD's code objects
    b"\x50\xed\x55\xba",  # NVIDIA's fat binaries
    b"__CLANG_OFFLOAD_BUNDLE__",  # AMD's fat binaries
    b"ML\xef\x52",  # MLIR bytecode, which CuTeDSL keeps
)


def check_config():
    value = os.environ.get("MCV_CHECK_CONFIG", "")
    try:
        config = json.loads(value)
    except json.JSONDecodeError as error:
        raise CaptureConfigurationError("MCV_CHECK_CONFIG must contain valid JSON") from error
    if not isinstance(config, dict) or config.get("version") != CHECK_CONFIG_VERSION:
        raise CaptureConfigurationError("MCV_CHECK_CONFIG has an unsupported version")
    for key in ("cacheDir", "sourceDir"):
        if not isinstance(config.get(key), str) or not config[key]:
            raise CaptureConfigurationError(f"MCV_CHECK_CONFIG.{key} is required")
    return config


def subfolders(path):
    with os.scandir(path) as entries:
        return [entry.name for entry in entries if entry.is_dir()]


def compile_folders(root):
    """Return the folders of what vLLM compiled under its cache folder: one for each configuration
    of the model, and in it one for each rank. Others, such as the CUDA driver's cache in nv/, which
    the driver fills on each start, say nothing about the cache."""
    if not os.path.isdir(root):
        raise FileNotFoundError(f"the folder {root} is missing")
    folders = set()
    parents = [COMPILE_CACHE]
    if os.path.isdir(os.path.join(root, COMPILE_CACHE, AOT_COMPILE_CACHE)):
        parents.append(f"{COMPILE_CACHE}/{AOT_COMPILE_CACHE}")
    for parent in parents:
        if not os.path.isdir(os.path.join(root, parent)):
            continue
        for name in subfolders(os.path.join(root, parent)):
            if parent == COMPILE_CACHE and name == AOT_COMPILE_CACHE:
                continue
            folder = f"{parent}/{name}"
            folders.add(folder)
            folders.update(f"{folder}/{rank}" for rank in subfolders(os.path.join(root, folder)))
    return folders


def is_kernel(path):
    """Tell whether a file starts as a compiled kernel does. One that is gone, or that only the
    runtime can read, is none."""
    try:
        with open(path, "rb") as file:
            return file.read(max(map(len, KERNEL_SIGNATURES))).startswith(KERNEL_SIGNATURES)
    except OSError:
        return False


def library_kernels(root, known=frozenset()):
    """Return the compiled files in the folder of each library in a cache, but those that are known:
    {"tilelang": {"tilelang/0.1.12/kernels/1/executable.so"}}. The folders of vLLM's compiled models
    are compared as such, and the cache of the CUDA driver says nothing."""
    kernels = {}
    for library in subfolders(root):
        if library in (COMPILE_CACHE, DRIVER_CACHE):
            continue
        for folder, _, names in os.walk(os.path.join(root, library)):
            for name in names:
                path = os.path.join(folder, name)
                relative = os.path.relpath(path, root)
                # The linker links the large files of the cache, and copies the small ones.
                if relative in known or os.path.islink(path) or not is_kernel(path):
                    continue
                kernels.setdefault(library, set()).add(relative)
    return kernels


def describe_kernels(kernels):
    return ", ".join(f"{library} {len(files)}" for library, files in sorted(kernels.items()))


def check_cache(cache_dir, source_dir):
    """Tell whether the runtime compiled its kernels again although the linker gave it the cache in
    source_dir: it did when its cache folder has compile folders that the cache does not have. A cache
    that has none itself, of a model that runs without torch.compile, is judged by its libraries: the
    runtime made as many new compiled files of one as the cache holds of it. A runtime that found the
    cache fitting writes few or none, so the cache does not fit it."""
    try:
        models = compile_folders(source_dir)
        new = compile_folders(cache_dir) - models
        cached = library_kernels(source_dir)
        compiled = library_kernels(cache_dir, frozenset().union(*cached.values()))
    except OSError as error:
        return {"state": "Failed", "message": f"the check could not read the caches: {error}"}
    # A new folder of a configuration holds new folders of ranks, which need no name of their own.
    named = sorted(folder for folder in new if folder.rsplit("/", 1)[0] not in new)
    if not models:
        named += [
            f"{library} ({len(files)} new compiled files, and the cache has {len(cached[library])})"
            for library, files in sorted(compiled.items())
            if library in cached and len(files) >= len(cached[library])
        ]
    if named:
        message = "the runtime compiled again: " + ", ".join(named[:MAX_NAMED_FOLDERS])
        if len(named) > MAX_NAMED_FOLDERS:
            message += f", and {len(named) - MAX_NAMED_FOLDERS} more"
        return {"state": "Ignored", "message": message}
    message = f"new compiled files: {describe_kernels(compiled) or 'none'}"
    if cached:
        message = f"compiled files in the cache: {describe_kernels(cached)}; {message}"
    return {"state": "Used", "message": message}


def check():
    """Run the check and return its result."""
    try:
        config = check_config()
    except CaptureConfigurationError as error:
        return {"state": "Failed", "message": str(error)}
    return check_cache(config["cacheDir"], config["sourceDir"])


def main():
    lower_priority()
    signal.signal(signal.SIGTERM, handle_stop)
    signal.signal(signal.SIGINT, handle_stop)
    if os.environ.get("MCV_CHECK_MODE") == "true":
        logger.info("KernelCache check started")
        return finish(check())
    logger.info("KernelCache capture started")
    return finish(capture())


if __name__ == "__main__":
    raise SystemExit(main())
