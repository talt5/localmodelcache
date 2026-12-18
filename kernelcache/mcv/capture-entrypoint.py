#!/usr/bin/env python3
"""Run one capture after the runtime is ready and report its result."""

import contextlib
import http.client
import json
import logging
import os
import signal
import ssl
import subprocess
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from datetime import datetime, timezone


logging.basicConfig(
    level=logging.INFO,
    format="%(levelname)s: %(message)s",
)
logger = logging.getLogger("mcv-capture")

RESULT_PATH = os.environ.get("MCV_RESULT_PATH", "/tmp/mcv/result.json")
SNAPSHOT_PATH = os.environ.get("MCV_SNAPSHOT_PATH", "/tmp/mcv/cache-snapshot.json")
DEFAULT_READINESS_TIMEOUT_SECONDS = 600
CAPTURE_CONFIG_VERSION = 1
SNAPSHOT_RETRY_ATTEMPTS = 3
SNAPSHOT_RETRY_DELAY_SECONDS = 5
COMMAND_POLL_INTERVAL_SECONDS = 0.2
COMMAND_TERMINATION_TIMEOUT_SECONDS = 10
SHUTDOWN_POLL_INTERVAL_SECONDS = 1
CREATE_RETRY_ATTEMPTS = 3
CREATE_RETRY_DELAY_SECONDS = 15
# mcv --create found files, but no cache that it can pack.
MCV_EXIT_NO_KERNELS = 5
# The most that a message in the status of the KernelCacheCapture holds.
MAX_MESSAGE_LENGTH = 1024


def env_seconds(name, default):
    try:
        value = int(os.environ.get(name, default))
    except ValueError:
        return default
    return value if value > 0 else default


# The controller grants access within seconds. Without it, no Pod can capture into this
# KernelCacheCapture, and the controller says why in its events.
ACCESS_TIMEOUT_SECONDS = env_seconds("MCV_ACCESS_TIMEOUT_SECONDS", 600)
SESSION_TEST_FAILURE_MARKERS = (
    "runtimeResult.sourcePodName is already claimed",
    "reporter identity is not authorized for this KernelCacheCapture",
)

shutdown_event = threading.Event()


class CaptureConfigurationError(RuntimeError):
    """The sidecar configuration cannot be used for capture."""


class ShutdownRequested(Exception):
    """The sidecar received a termination signal."""


class AccessUnavailable(Exception):
    """The controller did not grant the sidecar access in time."""


def parse_json_env(name):
    value = os.environ.get(name, "")
    if not value:
        return None
    try:
        parsed = json.loads(value)
    except json.JSONDecodeError as error:
        raise CaptureConfigurationError(f"{name} must contain valid JSON") from error
    if not isinstance(parsed, dict):
        raise CaptureConfigurationError(f"{name} must contain a JSON object")
    return parsed


def required_string(config, key, name):
    value = config.get(key)
    if not isinstance(value, str) or not value:
        raise CaptureConfigurationError(f"{name}.{key} is required")
    return value


def validate_capture_config(config):
    if config.get("version") != CAPTURE_CONFIG_VERSION:
        raise CaptureConfigurationError("MCV_CAPTURE_CONFIG has an unsupported version")
    required_string(config, "cacheDir", "MCV_CAPTURE_CONFIG")
    required_string(config, "targetImage", "MCV_CAPTURE_CONFIG")
    capture = config.get("capture")
    if not isinstance(capture, dict):
        raise CaptureConfigurationError("MCV_CAPTURE_CONFIG.capture must be an object")
    for key in ("name", "namespace", "sessionID"):
        required_string(capture, key, "MCV_CAPTURE_CONFIG.capture")
    cache_paths = config.get("cachePaths", [])
    if not isinstance(cache_paths, list):
        raise CaptureConfigurationError(
            "MCV_CAPTURE_CONFIG.cachePaths must be an array"
        )
    return config


def validate_readiness_config(config):
    url = required_string(config, "url", "MCV_READINESS_CONFIG")
    timeout = config.get(
        "mcvCaptureReadinessTimeoutSeconds", DEFAULT_READINESS_TIMEOUT_SECONDS
    )
    if isinstance(timeout, bool):
        raise CaptureConfigurationError(
            "MCV_READINESS_CONFIG.mcvCaptureReadinessTimeoutSeconds must be an integer"
        )
    try:
        timeout = int(timeout)
    except (TypeError, ValueError) as error:
        raise CaptureConfigurationError(
            "MCV_READINESS_CONFIG.mcvCaptureReadinessTimeoutSeconds must be an integer"
        ) from error
    if timeout <= 0:
        raise CaptureConfigurationError(
            "MCV_READINESS_CONFIG.mcvCaptureReadinessTimeoutSeconds must be greater than zero"
        )
    # The probe's own timeout: runtimes such as SGLang answer their health check with a
    # generation, which takes longer than a second.
    probe_timeout = config.get("probeTimeoutSeconds", 1)
    if (
        isinstance(probe_timeout, bool)
        or not isinstance(probe_timeout, (int, float))
        or probe_timeout <= 0
    ):
        probe_timeout = 1
    headers = {}
    for header in config.get("httpHeaders") or []:
        if isinstance(header, dict) and isinstance(header.get("name"), str) and header["name"]:
            headers[header["name"]] = str(header.get("value", ""))
    return {
        "url": url,
        "mcvCaptureReadinessTimeoutSeconds": timeout,
        "probeTimeoutSeconds": probe_timeout,
        "httpHeaders": headers,
    }


def validate_runtime_info(config):
    for key, value in config.items():
        if not isinstance(value, str):
            raise CaptureConfigurationError(f"MCV_RUNTIME_INFO.{key} must be a string")
    return config


def capture_config():
    config = parse_json_env("MCV_CAPTURE_CONFIG")
    if config is None:
        raise CaptureConfigurationError("MCV_CAPTURE_CONFIG is required")
    return validate_capture_config(config)


def readiness_config():
    config = parse_json_env("MCV_READINESS_CONFIG")
    if config is None:
        raise CaptureConfigurationError("MCV_READINESS_CONFIG is required")
    return validate_readiness_config(config)


def runtime_info():
    config = parse_json_env("MCV_RUNTIME_INFO")
    if config is None:
        raise CaptureConfigurationError("MCV_RUNTIME_INFO is required")
    return validate_runtime_info(config)


def reporter_access_file():
    return os.environ.get("MCV_REPORTER_ACCESS_FILE", "")


def linker_decision():
    """Return what the kernel-cache-linker init container found and did, if it is known."""
    path = os.environ.get("MCV_LINKER_DECISION_FILE", "")
    return read_json_access(path) if path else None


def reason_to_stay_idle():
    """Say why this Pod has nothing to capture, or return None when it captures.

    The webhook adds the sidecar before anyone knows the Pod's GPU. The linker compares the
    GPU with the caches, and the controller grants access by the same decision.
    """
    decision = linker_decision()
    if decision is None:
        return None
    if decision.get("kernelCache"):
        return f"the Pod loaded kernel cache {decision['kernelCache']}"
    if not decision.get("identified", True):
        return f"the GPU model is not known: {decision.get('message', '')}"
    return None


def kubernetes_ca_file():
    return os.environ.get(
        "MCV_KUBERNETES_CA_FILE",
        "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt",
    )


def registry_access_file():
    return os.environ.get("MCV_REGISTRY_ACCESS_FILE", "")


def timestamp():
    return datetime.now(timezone.utc).isoformat().replace("+00:00", "Z")


def handle_shutdown(_signum, _frame):
    shutdown_event.set()


def install_signal_handlers():
    shutdown_event.clear()
    signal.signal(signal.SIGTERM, handle_shutdown)
    signal.signal(signal.SIGINT, handle_shutdown)


def raise_if_shutdown():
    if shutdown_event.is_set():
        raise ShutdownRequested()


def wait_for_shutdown():
    while not shutdown_event.wait(SHUTDOWN_POLL_INTERVAL_SECONDS):
        pass


def terminate_process(process):
    if process.poll() is not None:
        return
    try:
        os.killpg(process.pid, signal.SIGTERM)
    except ProcessLookupError:
        process.wait()
        return
    except OSError:
        process.terminate()
    try:
        process.wait(timeout=COMMAND_TERMINATION_TIMEOUT_SECONDS)
    except subprocess.TimeoutExpired:
        try:
            os.killpg(process.pid, signal.SIGKILL)
        except ProcessLookupError:
            process.wait()
            return
        process.wait()


def run_command(command):
    raise_if_shutdown()
    try:
        process = subprocess.Popen(command, start_new_session=True)
    except OSError:
        if shutdown_event.is_set():
            raise ShutdownRequested()
        raise

    try:
        while True:
            returncode = process.poll()
            if returncode is not None:
                if shutdown_event.is_set():
                    raise ShutdownRequested()
                if returncode != 0:
                    raise subprocess.CalledProcessError(returncode, command)
                return
            if shutdown_event.wait(COMMAND_POLL_INTERVAL_SECONDS):
                raise ShutdownRequested()
    finally:
        if shutdown_event.is_set():
            terminate_process(process)


def run_mcv(*arguments):
    """Run mcv, which writes its result or why it failed to RESULT_PATH."""
    # An earlier attempt can have left its own.
    with contextlib.suppress(FileNotFoundError):
        os.remove(RESULT_PATH)
    run_command(["/mcv", *arguments, "--result", RESULT_PATH])


def mcv_failure(error):
    """Say why mcv failed: in its own words, unless it ended before it could write them."""
    if error.returncode == -signal.SIGKILL:
        return "mcv was killed, most likely because the capture container ran out of memory"
    if error.returncode < 0:
        return f"mcv was ended by signal {-error.returncode}"
    message = None
    with contextlib.suppress(OSError, ValueError, AttributeError):
        with open(RESULT_PATH, encoding="utf-8") as file:
            message = json.load(file).get("message")
    return message or f"mcv exit code {error.returncode}"


def wait_for_json_access(path, description, timeout=None):
    if not path:
        raise_if_shutdown()
        raise RuntimeError(f"{description} access file is required")
    logger.info("Waiting for %s access", description)
    deadline = None if timeout is None else time.monotonic() + timeout
    while True:
        raise_if_shutdown()
        access = read_json_access(path)
        if access is not None and access.get("token"):
            logger.info("%s access is available", description)
            return access
        if deadline is not None and time.monotonic() >= deadline:
            raise AccessUnavailable(
                f"{description} access was not granted within {timeout} seconds"
            )
        if shutdown_event.wait(1):
            raise ShutdownRequested()


def read_json_access(path):
    try:
        with open(path, encoding="utf-8") as file:
            access = json.load(file)
        if isinstance(access, dict):
            return access
    except (FileNotFoundError, json.JSONDecodeError):
        pass
    return None


def is_capture_session_superseded(status_code, response):
    if status_code not in (400, 403, 409, 422):
        return False

    try:
        status = json.loads(response)
    except json.JSONDecodeError:
        return False

    if not isinstance(status, dict):
        return False
    if status.get("kind") != "Status":
        return False
    if status.get("status") != "Failure":
        return False

    message = status.get("message")
    if not isinstance(message, str):
        return False
    if status_code == 422 and status.get("reason") != "Invalid":
        return False
    return any(marker in message for marker in SESSION_TEST_FAILURE_MARKERS)


def readiness_context(url):
    """Accept any certificate on an HTTPS probe, as the kubelet does.

    The probe goes to the runtime in the same Pod over the loopback address, which no
    certificate names, and the runtime's certificate is often self-signed.
    """
    if urllib.parse.urlsplit(url).scheme != "https":
        return None
    context = ssl.create_default_context()
    context.check_hostname = False
    context.verify_mode = ssl.CERT_NONE
    return context


def wait_for_readiness():
    config = readiness_config()
    url = config.get("url", "")
    if not url:
        raise RuntimeError("MCV_READINESS_CONFIG url is required")
    context = readiness_context(url)
    timeout = config["mcvCaptureReadinessTimeoutSeconds"]
    probe_timeout = config.get("probeTimeoutSeconds", 1)
    request = urllib.request.Request(url, headers=config.get("httpHeaders") or {})
    deadline = time.monotonic() + timeout
    logger.info("Waiting for workload readiness probe")
    while True:
        raise_if_shutdown()
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise ReadinessTimeout(
                f"workload readiness probe did not succeed within {timeout} seconds"
            )
        try:
            with urllib.request.urlopen(
                request, timeout=min(probe_timeout, remaining), context=context
            ):
                logger.info("Workload readiness probe succeeded")
                return
        # A starting runtime refuses, resets or garbles connections: all mean not ready yet.
        except (OSError, http.client.HTTPException):
            if shutdown_event.wait(min(1, max(0, deadline - time.monotonic()))):
                raise ShutdownRequested()


def reporter_request(status):
    config = capture_config()
    capture = config["capture"]
    namespace = capture["namespace"]
    name = capture["name"]
    access = read_json_access(reporter_access_file())
    if access is None or not access.get("token"):
        raise RuntimeError("reporter access is not available")
    # The access names the capture for the GPU model that the Pod runs on.
    name = access.get("captureName") or name
    if not namespace or not name:
        raise RuntimeError("capture namespace and name are required")

    session_id = capture["sessionID"]
    source_pod_name = os.environ.get("MCV_SOURCE_POD_NAME", "")
    if not session_id or not source_pod_name:
        raise RuntimeError("capture session ID and source Pod name are required")

    path = "/apis/local.cache.ai/v1alpha1/namespaces/{}/kernelcachecaptures/{}/status".format(
        urllib.parse.quote(namespace, safe=""), urllib.parse.quote(name, safe="")
    )
    api_url = "https://kubernetes.default.svc" + path
    auth_headers = {"Authorization": "Bearer " + access["token"]}
    context = ssl.create_default_context(cafile=kubernetes_ca_file())
    try:
        get_request = urllib.request.Request(
            api_url, headers=auth_headers, method="GET"
        )
        with urllib.request.urlopen(
            get_request, context=context, timeout=10
        ) as response:
            capture = json.loads(response.read().decode("utf-8"))
        current_status = capture.get("status")
        if not isinstance(current_status, dict):
            current_status = {}
        active_session = current_status.get("activeSession")
        if active_session is not None and (
            not isinstance(active_session, dict)
            or active_session.get("id") != session_id
            or active_session.get("podName") != source_pod_name
        ):
            raise CaptureSessionSuperseded()
        current_result = current_status.get("runtimeResult")
        if not isinstance(current_result, dict):
            current_result = {}
        current_source = current_result.get("sourcePodName", "")
        current_session = current_result.get("captureSessionID", "")
        if (current_source or current_session) and (
            current_source != source_pod_name or current_session != session_id
        ):
            raise CaptureSessionSuperseded()

        updated_result = dict(current_result)
        updated_result.update(status)
        updated_result["sourcePodName"] = source_pod_name
        updated_result["captureSessionID"] = session_id
        current_status["runtimeResult"] = updated_result
        capture["status"] = current_status
        put_request = urllib.request.Request(
            api_url,
            data=json.dumps(capture).encode(),
            headers={**auth_headers, "Content-Type": "application/json"},
            method="PUT",
        )
        with urllib.request.urlopen(put_request, context=context, timeout=10):
            pass
    except urllib.error.HTTPError as error:
        response = error.read().decode("utf-8", errors="replace")
        if error.code in (404, 410):
            raise CaptureTargetGone() from error
        if is_capture_session_superseded(error.code, response):
            raise CaptureSessionSuperseded() from error
        raise RuntimeError(f"HTTP Error {error.code}: {response[:1024]}") from error


class CaptureSessionSuperseded(Exception):
    """The operator has selected another producer."""


class CaptureTargetGone(Exception):
    """The capture target was deleted before the report completed."""


class ReadinessTimeout(RuntimeError):
    """The workload did not become ready before the configured deadline."""


def report(status):
    logger.info(
        "Reporting KernelCacheCapture state: %s", status.get("state", "unknown")
    )
    attempt = 0
    while True:
        attempt += 1
        raise_if_shutdown()
        try:
            reporter_request(status)
            logger.info(
                "KernelCacheCapture state reported: %s", status.get("state", "unknown")
            )
            return
        except CaptureConfigurationError as error:
            logger.error("KernelCacheCapture configuration is invalid: %s", error)
            return
        except (
            OSError,
            urllib.error.URLError,
            urllib.error.HTTPError,
            RuntimeError,
        ) as error:
            if attempt == 1 or attempt % 12 == 0:
                logger.warning(
                    "KernelCacheCapture state report failed; retrying: %s", error
                )
            if shutdown_event.wait(5):
                raise ShutdownRequested()


def capture_result():
    config = capture_config()
    with open(RESULT_PATH, encoding="utf-8") as file:
        result = json.load(file)
    if not isinstance(result, dict):
        raise RuntimeError("MCV create result must be a JSON object")
    result = {
        key: json.dumps(value, separators=(",", ":"))
        if isinstance(value, (dict, list))
        else str(value)
        for key, value in result.items()
        if value is not None
    }
    result["cachePaths"] = json.dumps(
        config.get("cachePaths", []), separators=(",", ":")
    )
    runtime_metadata = runtime_info()
    if runtime_metadata:
        result["runtimeInfo"] = json.dumps(
            runtime_metadata, separators=(",", ":"), sort_keys=True
        )
    result["sourcePodName"] = os.environ.get("MCV_SOURCE_POD_NAME", "")
    result["captureSessionID"] = config["capture"]["sessionID"]
    result.setdefault("capturedAt", timestamp())
    if "message" in result:
        result["message"] = result["message"][:MAX_MESSAGE_LENGTH]
    return result


def failure_result(reason, message):
    try:
        config = capture_config()
    except RuntimeError:
        config = {"capture": {}}
    return {
        "state": "Failed",
        "reason": reason,
        "message": message[:MAX_MESSAGE_LENGTH],
        "completedAt": timestamp(),
        "sourcePodName": os.environ.get("MCV_SOURCE_POD_NAME", ""),
        "captureSessionID": config["capture"].get("sessionID", ""),
    }


def wait_for_registry_access():
    access_file = registry_access_file()
    if access_file:
        logger.info("Waiting for registry access")
        try:
            wait_for_json_access(access_file, "registry", ACCESS_TIMEOUT_SECONDS)
        except AccessUnavailable as error:
            raise RuntimeError(str(error)) from error


def create_image(config, cache_dir, target_image):
    arguments = [
        "--create",
        "--builder",
        "oci",
        "--image",
        target_image,
        "--dir",
        cache_dir,
        "--delta-from-snapshot",
        "--snapshot-file",
        SNAPSHOT_PATH,
    ]
    # Pods look for the cache where the capture says it is, whatever the runtime compiled.
    cache_paths = config.get("cachePaths") or [{}]
    if isinstance(cache_paths[0], dict) and cache_paths[0].get("ociPath"):
        arguments += ["--oci-path", cache_paths[0]["ociPath"]]
    for attempt in range(1, CREATE_RETRY_ATTEMPTS + 1):
        try:
            run_mcv(*arguments)
            return
        except subprocess.CalledProcessError as error:
            # A registry can be down for a moment.
            if error.returncode == MCV_EXIT_NO_KERNELS or attempt == CREATE_RETRY_ATTEMPTS:
                raise
            logger.warning(
                "OCI cache image creation failed; retrying (%s/%s): %s",
                attempt,
                CREATE_RETRY_ATTEMPTS,
                mcv_failure(error),
            )
            if shutdown_event.wait(CREATE_RETRY_DELAY_SECONDS * attempt):
                raise ShutdownRequested()


def runtime_cache_path(config):
    """Return the cache path in the runtime's container, which users know, unlike the sidecar's."""
    cache_paths = config.get("cachePaths") or [{}]
    path = cache_paths[0].get("containerPath") if isinstance(cache_paths[0], dict) else None
    return path or config.get("cacheDir", "")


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
    return f"the runtime added no kernels under {runtime_path} after the Pod started"


def create_snapshot(cache_dir):
    logger.info("Creating baseline cache directory snapshot")
    for attempt in range(1, SNAPSHOT_RETRY_ATTEMPTS + 1):
        try:
            run_mcv("--snapshot", "--dir", cache_dir, "--snapshot-file", SNAPSHOT_PATH)
            logger.info("Baseline cache directory snapshot created")
            return
        except subprocess.CalledProcessError as error:
            if attempt == SNAPSHOT_RETRY_ATTEMPTS:
                raise RuntimeError(
                    f"MCV cache snapshot failed after {attempt} attempts: {mcv_failure(error)}"
                ) from error
            logger.warning(
                "MCV cache snapshot failed; retrying (%s/%s): %s",
                attempt,
                SNAPSHOT_RETRY_ATTEMPTS,
                mcv_failure(error),
            )
            if shutdown_event.wait(SNAPSHOT_RETRY_DELAY_SECONDS):
                raise ShutdownRequested()


def main():
    logger.info("KernelCache capture sidecar started")
    install_signal_handlers()
    runtime_path = ""
    try:
        config = capture_config()
        runtime_path = runtime_cache_path(config)
        cache_dir = config.get("cacheDir", "")
        if not cache_dir:
            raise RuntimeError("MCV_CAPTURE_CONFIG cacheDir is required for capture")
        idle_reason = reason_to_stay_idle()
        if idle_reason:
            logger.info("Nothing to capture: %s; the sidecar is idle", idle_reason)
            wait_for_shutdown()
            return
        create_snapshot(cache_dir)
        access = wait_for_json_access(
            reporter_access_file(), "reporter", ACCESS_TIMEOUT_SECONDS
        )
        capture_session_id = config["capture"]["sessionID"]
        report(
            {
                "state": "WaitingForWorkload",
                "capturedAt": timestamp(),
                "sourcePodName": os.environ.get("MCV_SOURCE_POD_NAME", ""),
                "captureSessionID": capture_session_id,
            }
        )
        wait_for_readiness()
        report(
            {
                "state": "Capturing",
                "capturedAt": timestamp(),
                "sourcePodName": os.environ.get("MCV_SOURCE_POD_NAME", ""),
                "captureSessionID": capture_session_id,
            }
        )
        wait_for_registry_access()

        target_image = access.get("targetImage") or config["targetImage"]
        logger.info("Starting OCI cache image creation")
        create_image(config, cache_dir, target_image)
        result = capture_result()
        if result.get("state") == "Unchanged":
            result.setdefault("message", unchanged_message(cache_dir, runtime_path))
            logger.info("No new cache directories found; OCI image creation skipped")
        else:
            logger.info("OCI cache image creation completed")
        report(result)
    except ShutdownRequested:
        logger.info("Shutdown requested; stopping capture sidecar")
        return
    except AccessUnavailable as error:
        # Without reporter access the sidecar cannot report either.
        logger.error(
            "KernelCache capture stopped: %s; the events of the KernelCacheCapture say why",
            error,
        )
    except subprocess.CalledProcessError as error:
        if error.returncode == MCV_EXIT_NO_KERNELS:
            message = f"nothing to capture under {runtime_path}: {mcv_failure(error)}"
            logger.error("KernelCache capture found no kernels: %s", message)
            report(failure_result("NoKernels", message))
        else:
            message = (
                f"creating or pushing the cache image failed {CREATE_RETRY_ATTEMPTS} times, "
                "and the next Pod of the revision captures again; the last failure: "
                f"{mcv_failure(error)}"
            )
            logger.error("KernelCache capture failed: %s", message)
            report(failure_result("CaptureFailed", message))
    except ReadinessTimeout as error:
        logger.error("KernelCache readiness wait failed: %s", error)
        report(failure_result("CaptureFailed", str(error)))
    except (OSError, RuntimeError, json.JSONDecodeError) as error:
        logger.error("KernelCache capture failed: %s", error)
        report(failure_result("CaptureFailed", f"KernelCache capture failed: {error}"))

    logger.info("KernelCache capture sidecar is idle")
    wait_for_shutdown()


if __name__ == "__main__":
    try:
        main()
    except CaptureSessionSuperseded:
        logger.info("Capture session superseded; sidecar is idle")
        wait_for_shutdown()
    except CaptureTargetGone:
        logger.info("KernelCacheCapture no longer exists; sidecar is idle")
        wait_for_shutdown()
    except ShutdownRequested:
        logger.info("Shutdown requested; stopping capture sidecar")
