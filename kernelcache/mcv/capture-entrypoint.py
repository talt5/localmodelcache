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
    for attempt in range(1, CREATE_RETRY_ATTEMPTS + 1):
        try:
            run_mcv(arguments, deadline)
            return
        except subprocess.CalledProcessError as error:
            # A registry can be down for a moment.
            if error.returncode == MCV_EXIT_NO_KERNELS or attempt == CREATE_RETRY_ATTEMPTS:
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
            f"the runtime wrote nothing under {runtime_path}; check that it keeps its "
            "compile caches there, for example with VLLM_CACHE_ROOT or TRITON_CACHE_DIR"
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
    return 0 if result.get("state") in ("Succeeded", "Unchanged") else 1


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
        return failure_result(
            "CaptureFailed",
            f"creating or pushing the cache image failed {CREATE_RETRY_ATTEMPTS} times, and "
            f"another Pod of the revision captures again; the last failure: {mcv_failure(error)}",
        )
    except Stopped:
        return failure_result("CaptureFailed", "the capture container was stopped")
    except (OSError, RuntimeError, ValueError) as error:
        return failure_result("CaptureFailed", f"KernelCache capture failed: {error}")


def main():
    lower_priority()
    signal.signal(signal.SIGTERM, handle_stop)
    signal.signal(signal.SIGINT, handle_stop)
    logger.info("KernelCache capture started")
    return finish(capture())


if __name__ == "__main__":
    raise SystemExit(main())
