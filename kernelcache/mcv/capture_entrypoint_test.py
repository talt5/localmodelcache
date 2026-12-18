import contextlib
import http.client
import http.server
import importlib.util
import json
import os
import pathlib
import shutil
import signal
import ssl
import subprocess
import tempfile
import threading
import unittest
from unittest import mock


ENTRYPOINT = pathlib.Path(__file__).with_name("capture-entrypoint.py")
SPEC = importlib.util.spec_from_file_location("capture_entrypoint", ENTRYPOINT)
capture_entrypoint = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(capture_entrypoint)


GROUPED_CAPTURE_CONFIG = {
    "version": 1,
    "cacheDir": "/workspace/cache/0",
    "targetImage": "registry.example/cache:session",
    "capture": {
        "name": "capture",
        "namespace": "team",
        "sessionID": "session-id",
    },
    "cachePaths": [
        {
            "containerName": "localmodelcache-container",
            "containerPath": "/tmp/vllm",
            "ociPath": "io.vllm.cache",
        }
    ],
}
READINESS_CONFIG = {
    "url": "http://127.0.0.1:8080/health",
    "mcvCaptureReadinessTimeoutSeconds": 600,
}
RUNTIME_INFO = {
    "commandHash": "command-hash",
    "argsHash": "args-hash",
    "modelURIHash": "model-hash",
}


def grouped_environment():
    return {
        "MCV_CAPTURE_CONFIG": json.dumps(GROUPED_CAPTURE_CONFIG),
        "MCV_READINESS_CONFIG": json.dumps(READINESS_CONFIG),
        "MCV_RUNTIME_INFO": json.dumps(RUNTIME_INFO),
        "MCV_SOURCE_POD_NAME": "model-pod",
    }


class FakeHTTPResponse:
    def __init__(self, payload):
        self.payload = payload

    def __enter__(self):
        return self

    def __exit__(self, exc_type, exc_value, traceback):
        return False

    def read(self):
        return json.dumps(self.payload).encode("utf-8")


class CaptureEntrypointTest(unittest.TestCase):
    def setUp(self):
        capture_entrypoint.shutdown_event.clear()

    def tearDown(self):
        capture_entrypoint.shutdown_event.clear()

    def test_grouped_configuration_is_read(self):
        with mock.patch.dict(os.environ, grouped_environment(), clear=True):
            self.assertEqual(
                GROUPED_CAPTURE_CONFIG,
                capture_entrypoint.capture_config(),
            )
            self.assertEqual(
                {**READINESS_CONFIG, "probeTimeoutSeconds": 1, "httpHeaders": {}},
                capture_entrypoint.readiness_config(),
            )
            self.assertEqual(RUNTIME_INFO, capture_entrypoint.runtime_info())

    def test_grouped_configuration_is_required(self):
        for name, reader in (
            ("MCV_CAPTURE_CONFIG", capture_entrypoint.capture_config),
            ("MCV_READINESS_CONFIG", capture_entrypoint.readiness_config),
            ("MCV_RUNTIME_INFO", capture_entrypoint.runtime_info),
        ):
            with self.subTest(name=name), mock.patch.dict(os.environ, {}, clear=True):
                with self.assertRaisesRegex(
                    capture_entrypoint.CaptureConfigurationError, f"{name} is required"
                ):
                    reader()

    def test_invalid_capture_configuration_is_rejected(self):
        invalid_values = (
            "not-json",
            json.dumps({"version": 2}),
            json.dumps({**GROUPED_CAPTURE_CONFIG, "capture": "invalid"}),
        )
        for value in invalid_values:
            with (
                self.subTest(value=value),
                mock.patch.dict(
                    os.environ,
                    {"MCV_CAPTURE_CONFIG": value},
                    clear=True,
                ),
            ):
                with self.assertRaises(capture_entrypoint.CaptureConfigurationError):
                    capture_entrypoint.capture_config()

    def test_invalid_readiness_configuration_is_rejected(self):
        invalid_values = (
            {"url": 123},
            {**READINESS_CONFIG, "mcvCaptureReadinessTimeoutSeconds": 0},
        )
        for invalid in invalid_values:
            with (
                self.subTest(invalid=invalid),
                mock.patch.dict(
                    os.environ,
                    {"MCV_READINESS_CONFIG": json.dumps(invalid)},
                    clear=True,
                ),
            ):
                with self.assertRaises(capture_entrypoint.CaptureConfigurationError):
                    capture_entrypoint.readiness_config()

    def test_readiness_wait_stops_at_configured_timeout(self):
        with (
            mock.patch.dict(
                os.environ,
                {"MCV_READINESS_CONFIG": json.dumps(READINESS_CONFIG)},
                clear=True,
            ),
            mock.patch.object(
                capture_entrypoint.time, "monotonic", side_effect=[0, 601]
            ),
            mock.patch.object(capture_entrypoint.urllib.request, "urlopen") as urlopen,
        ):
            with self.assertRaises(capture_entrypoint.ReadinessTimeout):
                capture_entrypoint.wait_for_readiness()

        urlopen.assert_not_called()

    def readiness_environment(self, url):
        config = dict(READINESS_CONFIG, url=url)
        return mock.patch.dict(
            os.environ, {"MCV_READINESS_CONFIG": json.dumps(config)}, clear=True
        )

    def test_readiness_does_not_verify_https_certificates(self):
        # The kubelet does not verify the certificate of an HTTPS probe, and 127.0.0.1 is in no
        # certificate's names.
        with (
            self.readiness_environment("https://127.0.0.1:8443/health"),
            mock.patch.object(
                capture_entrypoint.urllib.request,
                "urlopen",
                return_value=FakeHTTPResponse({}),
            ) as urlopen,
        ):
            capture_entrypoint.wait_for_readiness()

        context = urlopen.call_args.kwargs["context"]
        self.assertEqual(context.verify_mode, ssl.CERT_NONE)
        self.assertFalse(context.check_hostname)

    @unittest.skipUnless(shutil.which("openssl"), "needs openssl to make a certificate")
    def test_readiness_accepts_a_self_signed_https_server(self):
        with tempfile.TemporaryDirectory() as directory:
            certificate = os.path.join(directory, "cert.pem")
            key = os.path.join(directory, "key.pem")
            subprocess.run(
                ["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
                 "-subj", "/CN=runtime", "-keyout", key, "-out", certificate],
                check=True,
                capture_output=True,
            )
            server = http.server.HTTPServer(("127.0.0.1", 0), http.server.SimpleHTTPRequestHandler)
            context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
            context.load_cert_chain(certificate, key)
            server.socket = context.wrap_socket(server.socket, server_side=True)
            thread = threading.Thread(target=server.serve_forever, daemon=True)
            thread.start()
            try:
                with self.readiness_environment(f"https://127.0.0.1:{server.server_port}/"):
                    capture_entrypoint.wait_for_readiness()
            finally:
                server.shutdown()
                server.server_close()

    def test_readiness_uses_the_probe_timeout_and_headers(self):
        config = {
            "url": "http://127.0.0.1:8080/health",
            "mcvCaptureReadinessTimeoutSeconds": 60,
            "probeTimeoutSeconds": 5,
            "httpHeaders": [{"name": "Authorization", "value": "Bearer key"}],
        }
        with (
            mock.patch.dict(
                os.environ, {"MCV_READINESS_CONFIG": json.dumps(config)}, clear=True
            ),
            mock.patch.object(
                capture_entrypoint.urllib.request,
                "urlopen",
                return_value=FakeHTTPResponse({}),
            ) as urlopen,
        ):
            capture_entrypoint.wait_for_readiness()

        request = urlopen.call_args.args[0]
        self.assertEqual(request.full_url, config["url"])
        self.assertEqual(request.get_header("Authorization"), "Bearer key")
        self.assertEqual(urlopen.call_args.kwargs["timeout"], 5)

    def test_access_wait_stops_at_its_timeout(self):
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaisesRegex(
                capture_entrypoint.AccessUnavailable,
                "reporter access was not granted within 0 seconds",
            ):
                capture_entrypoint.wait_for_json_access(
                    os.path.join(directory, "access.json"), "reporter", 0
                )

    def run_main(self, decision=None, access=None):
        """Run the sidecar with stand-ins for everything outside of it, until it is idle."""
        with tempfile.TemporaryDirectory() as directory:
            environment = grouped_environment()
            if decision is not None:
                path = pathlib.Path(directory, "decision.json")
                path.write_text(json.dumps(decision), encoding="utf-8")
                environment["MCV_LINKER_DECISION_FILE"] = str(path)
            path = pathlib.Path(directory, "access.json")
            path.write_text(
                json.dumps({"token": "token", **(access or {})}), encoding="utf-8"
            )
            environment["MCV_REPORTER_ACCESS_FILE"] = str(path)
            with (
                mock.patch.dict(os.environ, environment, clear=True),
                mock.patch.object(capture_entrypoint, "install_signal_handlers"),
                mock.patch.object(capture_entrypoint, "create_snapshot") as snapshot,
                mock.patch.object(capture_entrypoint, "wait_for_readiness"),
                mock.patch.object(
                    capture_entrypoint, "capture_result", return_value={"state": "Pushed"}
                ),
                mock.patch.object(capture_entrypoint, "create_image") as create,
                mock.patch.object(capture_entrypoint, "report") as report,
                mock.patch.object(capture_entrypoint, "wait_for_shutdown") as idle,
            ):
                capture_entrypoint.main()
        idle.assert_called_once()
        return snapshot, create, report

    def test_sidecar_is_idle_when_the_linker_rules_out_a_capture(self):
        for decision in (
            {
                "gpuModel": "Tesla T4",
                "identified": True,
                "kernelCache": "team/cache",
                "message": "",
            },
            {
                "gpuModel": "",
                "identified": False,
                "kernelCache": "",
                "message": "several GPU models",
            },
        ):
            with self.subTest(decision=decision):
                for step in self.run_main(decision):
                    step.assert_not_called()

    def test_sidecar_captures_for_the_gpu_model_of_the_access(self):
        decision = {
            "gpuModel": "NVIDIA L4",
            "identified": True,
            "kernelCache": "",
            "message": "no kernel cache for NVIDIA L4",
        }
        snapshot, create, _ = self.run_main(
            decision, {"captureName": "capture-l4", "targetImage": "registry/cache:l4"}
        )
        snapshot.assert_called_once()
        self.assertEqual("registry/cache:l4", create.call_args.args[2])

    def test_sidecar_waits_for_access_when_the_decision_is_missing(self):
        # The controller reads the decision from the status of the Pod.
        _, create, _ = self.run_main()
        self.assertEqual(
            GROUPED_CAPTURE_CONFIG["targetImage"], create.call_args.args[2]
        )

    def test_reporter_request_updates_the_capture_of_the_access(self):
        requests = []

        def urlopen(request, **_):
            requests.append(request.full_url)
            return FakeHTTPResponse({"status": {}})

        access = {"token": "token", "captureName": "capture-l4"}
        with (
            mock.patch.dict(os.environ, grouped_environment(), clear=True),
            mock.patch.object(
                capture_entrypoint, "read_json_access", return_value=access
            ),
            mock.patch.object(capture_entrypoint.ssl, "create_default_context"),
            mock.patch.object(
                capture_entrypoint.urllib.request, "urlopen", side_effect=urlopen
            ),
        ):
            capture_entrypoint.reporter_request({"state": "Capturing"})
        self.assertEqual(2, len(requests))
        for url in requests:
            self.assertTrue(
                url.endswith("/kernelcachecaptures/capture-l4/status"), url
            )

    def test_create_packs_into_the_capture_oci_path_and_retries(self):
        failure = subprocess.CalledProcessError(1, ["/mcv"])
        with (
            mock.patch.object(capture_entrypoint, "CREATE_RETRY_DELAY_SECONDS", 0),
            mock.patch.object(
                capture_entrypoint, "run_command", side_effect=[failure, None]
            ) as run_command,
        ):
            capture_entrypoint.create_image(
                GROUPED_CAPTURE_CONFIG, "/workspace/cache/0", "registry.example/cache:session"
            )

        self.assertEqual(run_command.call_count, 2)
        command = run_command.call_args.args[0]
        self.assertEqual(
            command[command.index("--oci-path") + 1],
            GROUPED_CAPTURE_CONFIG["cachePaths"][0]["ociPath"],
        )

    def test_create_does_not_retry_a_cache_without_kernels(self):
        failure = subprocess.CalledProcessError(
            capture_entrypoint.MCV_EXIT_NO_KERNELS, ["/mcv"]
        )
        with (
            mock.patch.object(capture_entrypoint, "CREATE_RETRY_DELAY_SECONDS", 0),
            mock.patch.object(
                capture_entrypoint, "run_command", side_effect=failure
            ) as run_command,
            self.assertRaises(subprocess.CalledProcessError),
        ):
            capture_entrypoint.create_image(
                GROUPED_CAPTURE_CONFIG, "/workspace/cache/0", "registry.example/cache:session"
            )
        self.assertEqual(run_command.call_count, 1)

    def test_unchanged_message_says_when_the_runtime_wrote_nothing(self):
        with tempfile.TemporaryDirectory() as directory:
            message = capture_entrypoint.unchanged_message(directory, "/tmp/vllm")
            self.assertIn("wrote nothing under /tmp/vllm", message)
            os.mkdir(os.path.join(directory, "torch_compile_cache"))
            message = capture_entrypoint.unchanged_message(directory, "/tmp/vllm")
            self.assertIn("added no kernels under /tmp/vllm", message)

    def test_messages_name_the_cache_path_of_the_runtime(self):
        path = capture_entrypoint.runtime_cache_path
        self.assertEqual("/tmp/vllm", path(GROUPED_CAPTURE_CONFIG))
        for cache_paths in ([], [{}], ["/tmp/vllm"], None):
            config = {"cacheDir": "/workspace/cache/0", "cachePaths": cache_paths}
            self.assertEqual("/workspace/cache/0", path(config))

    @contextlib.contextmanager
    def capture_of(self, *runs):
        """Run the program on a ready workload, with the given behaviours of mcv --create."""
        reports = []
        with tempfile.TemporaryDirectory() as directory:
            result_path = os.path.join(directory, "result.json")
            creates = iter(runs)

            def mcv(command):
                self.assertEqual(result_path, command[command.index("--result") + 1])
                self.assertFalse(os.path.exists(result_path), "an earlier result is left")
                if "--create" in command:
                    next(creates)(result_path)

            with (
                mock.patch.dict(os.environ, grouped_environment()),
                mock.patch.object(capture_entrypoint, "RESULT_PATH", result_path),
                mock.patch.object(capture_entrypoint, "CREATE_RETRY_DELAY_SECONDS", 0),
                mock.patch.object(capture_entrypoint, "run_command", side_effect=mcv),
                mock.patch.object(capture_entrypoint, "install_signal_handlers"),
                mock.patch.object(
                    capture_entrypoint, "wait_for_json_access", return_value={"token": "t"}
                ),
                mock.patch.object(capture_entrypoint, "wait_for_readiness"),
                mock.patch.object(capture_entrypoint, "wait_for_shutdown"),
                mock.patch.object(capture_entrypoint, "report", side_effect=reports.append),
            ):
                capture_entrypoint.main()
            self.assertIsNone(next(creates, None), "mcv did not run as often as expected")
        self.assertEqual(
            ["WaitingForWorkload", "Capturing"], [report["state"] for report in reports[:-1]]
        )
        yield reports[-1]

    @staticmethod
    def mcv_fails(returncode, message=None):
        def run(result_path):
            if message is not None:
                with open(result_path, "w", encoding="utf-8") as file:
                    json.dump({"state": "Failed", "message": message}, file)
            raise subprocess.CalledProcessError(returncode, ["/mcv"])

        return run

    @staticmethod
    def mcv_creates(**result):
        def run(result_path):
            with open(result_path, "w", encoding="utf-8") as file:
                json.dump({"state": "Succeeded", "imageReference": "a@sha256:b", **result}, file)

        return run

    def test_failed_capture_reports_what_mcv_says(self):
        unauthorized = "push OCI image registry.example/cache: 401 Unauthorized"
        with self.capture_of(
            self.mcv_fails(1, "first"), self.mcv_fails(1, "second"), self.mcv_fails(1, unauthorized)
        ) as report:
            self.assertEqual("Failed", report["state"])
            self.assertEqual("CaptureFailed", report["reason"])
            self.assertIn(unauthorized, report["message"])
            self.assertIn("the next Pod of the revision captures again", report["message"])

    def test_failed_capture_never_reports_an_earlier_attempt(self):
        with self.capture_of(
            self.mcv_fails(1, "first"), self.mcv_fails(1, "second"), self.mcv_fails(-signal.SIGKILL)
        ) as report:
            self.assertIn("ran out of memory", report["message"])
            self.assertNotIn("second", report["message"])
        with self.capture_of(
            self.mcv_fails(1, "first"), self.mcv_fails(1, "second"), self.mcv_fails(3)
        ) as report:
            self.assertIn("mcv exit code 3", report["message"])
            self.assertNotIn("second", report["message"])
        with self.capture_of(*[self.mcv_fails(-signal.SIGSEGV)] * 3) as report:
            self.assertIn("signal 11", report["message"])

    def test_capture_without_kernels_names_the_files_and_the_path(self):
        with self.capture_of(
            self.mcv_fails(
                capture_entrypoint.MCV_EXIT_NO_KERNELS,
                "no compiled kernels found: no vLLM, Triton or Habana cache among modelinfos",
            )
        ) as report:
            self.assertEqual("NoKernels", report["reason"])
            self.assertIn("/tmp/vllm", report["message"])
            self.assertIn("among modelinfos", report["message"])

    def test_successful_capture_reports_what_the_image_leaves_out(self):
        with self.capture_of(self.mcv_creates()) as report:
            self.assertEqual("Succeeded", report["state"])
            self.assertNotIn("message", report)
        with self.capture_of(self.mcv_creates(message="leaves out runtime.log")) as report:
            self.assertEqual("leaves out runtime.log", report["message"])
        with self.capture_of(self.mcv_creates(message="x" * 5000)) as report:
            self.assertEqual(1024, len(report["message"]))

    def test_unchanged_capture_names_the_path_of_the_runtime(self):
        with self.capture_of(self.mcv_creates(state="Unchanged")) as report:
            self.assertEqual("Unchanged", report["state"])
            self.assertIn("/tmp/vllm", report["message"])

    def test_readiness_retries_when_the_runtime_drops_the_connection(self):
        responses = [
            ConnectionResetError("reset by peer"),
            http.client.RemoteDisconnected("closed"),
            http.client.BadStatusLine("garbage"),
            FakeHTTPResponse({}),
        ]
        with (
            self.readiness_environment("http://127.0.0.1:8080/health"),
            mock.patch.object(
                capture_entrypoint.urllib.request, "urlopen", side_effect=responses
            ) as urlopen,
            mock.patch.object(capture_entrypoint.shutdown_event, "wait", return_value=False),
        ):
            capture_entrypoint.wait_for_readiness()

        self.assertEqual(urlopen.call_count, 4)

    def test_snapshot_retries_after_transient_failure(self):
        failed_process = mock.Mock()
        failed_process.poll.return_value = 4
        successful_process = mock.Mock()
        successful_process.poll.return_value = 0
        with (
            mock.patch.object(
                capture_entrypoint.subprocess,
                "Popen",
                side_effect=[failed_process, successful_process],
            ) as run,
            mock.patch.object(
                capture_entrypoint.shutdown_event, "wait", return_value=False
            ) as wait,
        ):
            capture_entrypoint.create_snapshot("/workspace/cache/0")

        self.assertEqual(2, run.call_count)
        wait.assert_called_once_with(capture_entrypoint.SNAPSHOT_RETRY_DELAY_SECONDS)

    def test_snapshot_fails_after_retry_limit(self):
        with tempfile.TemporaryDirectory() as directory:
            result_path = os.path.join(directory, "result.json")
            with (
                mock.patch.object(capture_entrypoint, "RESULT_PATH", result_path),
                mock.patch.object(
                    capture_entrypoint,
                    "run_command",
                    side_effect=lambda _: self.mcv_fails(4, "read kernel.bin: input/output error")(
                        result_path
                    ),
                ) as run,
                mock.patch.object(
                    capture_entrypoint.shutdown_event, "wait", return_value=False
                ) as wait,
            ):
                with self.assertRaisesRegex(
                    RuntimeError,
                    f"after {capture_entrypoint.SNAPSHOT_RETRY_ATTEMPTS} attempts: "
                    "read kernel.bin: input/output error",
                ):
                    capture_entrypoint.create_snapshot("/workspace/cache/0")

        self.assertEqual(capture_entrypoint.SNAPSHOT_RETRY_ATTEMPTS, run.call_count)
        self.assertEqual(
            capture_entrypoint.SNAPSHOT_RETRY_ATTEMPTS - 1,
            wait.call_count,
        )

    def test_idle_wait_stops_when_shutdown_is_requested(self):
        with mock.patch.object(
            capture_entrypoint.shutdown_event, "wait", return_value=True
        ) as wait:
            capture_entrypoint.wait_for_shutdown()

        wait.assert_called_once_with(capture_entrypoint.SHUTDOWN_POLL_INTERVAL_SECONDS)

    def test_shutdown_signal_sets_event(self):
        capture_entrypoint.handle_shutdown(signal.SIGTERM, None)

        self.assertTrue(capture_entrypoint.shutdown_event.is_set())

    def test_command_is_terminated_as_a_process_group(self):
        process = mock.Mock(pid=1234)
        process.poll.side_effect = [None, None]

        def request_shutdown(_timeout):
            capture_entrypoint.shutdown_event.set()
            return True

        with (
            mock.patch.object(
                capture_entrypoint.subprocess, "Popen", return_value=process
            ) as popen,
            mock.patch.object(
                capture_entrypoint.shutdown_event, "wait", side_effect=request_shutdown
            ),
            mock.patch.object(capture_entrypoint.os, "killpg") as killpg,
        ):
            with self.assertRaises(capture_entrypoint.ShutdownRequested):
                capture_entrypoint.run_command(["/mcv", "--create"])

        popen.assert_called_once_with(["/mcv", "--create"], start_new_session=True)
        killpg.assert_called_once_with(1234, signal.SIGTERM)
        process.wait.assert_called_once_with(
            timeout=capture_entrypoint.COMMAND_TERMINATION_TIMEOUT_SECONDS
        )

    def test_capture_result_uses_grouped_metadata(self):
        with tempfile.NamedTemporaryFile(mode="w", encoding="utf-8") as file:
            json.dump({"state": "Succeeded"}, file)
            file.flush()
            with (
                mock.patch.dict(os.environ, grouped_environment(), clear=True),
                mock.patch.object(capture_entrypoint, "RESULT_PATH", file.name),
            ):
                result = capture_entrypoint.capture_result()

        self.assertEqual(
            json.dumps(GROUPED_CAPTURE_CONFIG["cachePaths"], separators=(",", ":")),
            result["cachePaths"],
        )
        self.assertEqual(
            json.dumps(RUNTIME_INFO, separators=(",", ":"), sort_keys=True),
            result["runtimeInfo"],
        )
        self.assertEqual("model-pod", result["sourcePodName"])
        self.assertEqual("session-id", result["captureSessionID"])

    def test_reporter_request_allows_same_pod_and_session_after_restart(self):
        requests = []
        current_result = {
            "state": "Capturing",
            "sourcePodName": "model-pod",
            "captureSessionID": "session-id",
        }

        def urlopen(request, **_kwargs):
            requests.append(request)
            if request.get_method() == "GET":
                return FakeHTTPResponse(
                    {
                        "status": {
                            "activeSession": {
                                "id": "session-id",
                                "podName": "model-pod",
                            },
                            "runtimeResult": current_result,
                        }
                    }
                )
            return FakeHTTPResponse({})

        with (
            mock.patch.dict(os.environ, grouped_environment(), clear=True),
            mock.patch.object(
                capture_entrypoint, "read_json_access", return_value={"token": "token"}
            ),
            mock.patch.object(
                capture_entrypoint.ssl,
                "create_default_context",
                return_value=mock.Mock(),
            ),
            mock.patch.object(
                capture_entrypoint.urllib.request, "urlopen", side_effect=urlopen
            ),
        ):
            capture_entrypoint.reporter_request({"state": "Capturing"})

        self.assertEqual(2, len(requests))
        self.assertEqual("PUT", requests[1].get_method())
        body = json.loads(requests[1].data.decode("utf-8"))
        self.assertEqual("model-pod", body["status"]["runtimeResult"]["sourcePodName"])
        self.assertEqual(
            "session-id", body["status"]["runtimeResult"]["captureSessionID"]
        )

    def test_reporter_request_rejects_different_pod_or_session(self):
        for source_pod_name, session_id in (
            ("other-pod", "session-id"),
            ("model-pod", "other-session"),
        ):
            with self.subTest(source_pod_name=source_pod_name, session_id=session_id):
                current_result = {
                    "state": "Capturing",
                    "sourcePodName": source_pod_name,
                    "captureSessionID": session_id,
                }
                requests = []

                def urlopen(
                    request,
                    _requests=requests,
                    _current_result=current_result,
                    **_kwargs,
                ):
                    _requests.append(request)
                    return FakeHTTPResponse(
                        {
                            "status": {
                                "activeSession": {
                                    "id": "session-id",
                                    "podName": "model-pod",
                                },
                                "runtimeResult": _current_result,
                            }
                        }
                    )

                with (
                    mock.patch.dict(os.environ, grouped_environment(), clear=True),
                    mock.patch.object(
                        capture_entrypoint,
                        "read_json_access",
                        return_value={"token": "token"},
                    ),
                    mock.patch.object(
                        capture_entrypoint.ssl,
                        "create_default_context",
                        return_value=mock.Mock(),
                    ),
                    mock.patch.object(
                        capture_entrypoint.urllib.request,
                        "urlopen",
                        side_effect=urlopen,
                    ),
                ):
                    with self.assertRaises(capture_entrypoint.CaptureSessionSuperseded):
                        capture_entrypoint.reporter_request({"state": "Capturing"})

                self.assertEqual(1, len(requests))

    def test_reporter_request_rejects_different_active_session_before_first_result(
        self,
    ):
        for pod_name, session_id in (
            ("other-pod", "session-id"),
            ("model-pod", "other-session"),
        ):
            with self.subTest(pod_name=pod_name, session_id=session_id):
                requests = []

                def urlopen(
                    request,
                    _requests=requests,
                    _session_id=session_id,
                    _pod_name=pod_name,
                    **_kwargs,
                ):
                    _requests.append(request)
                    return FakeHTTPResponse(
                        {
                            "status": {
                                "activeSession": {
                                    "id": _session_id,
                                    "podName": _pod_name,
                                }
                            }
                        }
                    )

                with (
                    mock.patch.dict(os.environ, grouped_environment(), clear=True),
                    mock.patch.object(
                        capture_entrypoint,
                        "read_json_access",
                        return_value={"token": "token"},
                    ),
                    mock.patch.object(
                        capture_entrypoint.ssl,
                        "create_default_context",
                        return_value=mock.Mock(),
                    ),
                    mock.patch.object(
                        capture_entrypoint.urllib.request,
                        "urlopen",
                        side_effect=urlopen,
                    ),
                ):
                    with self.assertRaises(capture_entrypoint.CaptureSessionSuperseded):
                        capture_entrypoint.reporter_request({"state": "Capturing"})

                self.assertEqual(1, len(requests))

    def test_reporter_request_allows_first_result_without_active_session(self):
        requests = []

        def urlopen(request, **_kwargs):
            requests.append(request)
            if request.get_method() == "GET":
                return FakeHTTPResponse({"status": {}})
            return FakeHTTPResponse({})

        with (
            mock.patch.dict(os.environ, grouped_environment(), clear=True),
            mock.patch.object(
                capture_entrypoint, "read_json_access", return_value={"token": "token"}
            ),
            mock.patch.object(
                capture_entrypoint.ssl,
                "create_default_context",
                return_value=mock.Mock(),
            ),
            mock.patch.object(
                capture_entrypoint.urllib.request, "urlopen", side_effect=urlopen
            ),
        ):
            capture_entrypoint.reporter_request({"state": "Capturing"})

        self.assertEqual(2, len(requests))
        self.assertEqual("PUT", requests[1].get_method())

    def test_reporter_request_allows_first_result_with_active_session(self):
        requests = []

        def urlopen(request, **_kwargs):
            requests.append(request)
            if request.get_method() == "GET":
                return FakeHTTPResponse(
                    {
                        "status": {
                            "activeSession": {
                                "id": "session-id",
                                "podName": "model-pod",
                            }
                        }
                    }
                )
            return FakeHTTPResponse({})

        with (
            mock.patch.dict(os.environ, grouped_environment(), clear=True),
            mock.patch.object(
                capture_entrypoint, "read_json_access", return_value={"token": "token"}
            ),
            mock.patch.object(
                capture_entrypoint.ssl,
                "create_default_context",
                return_value=mock.Mock(),
            ),
            mock.patch.object(
                capture_entrypoint.urllib.request, "urlopen", side_effect=urlopen
            ),
        ):
            capture_entrypoint.reporter_request({"state": "Capturing"})

        self.assertEqual(2, len(requests))
        self.assertEqual("PUT", requests[1].get_method())

    def test_report_does_not_retry_configuration_errors(self):
        with mock.patch.object(
            capture_entrypoint,
            "reporter_request",
            side_effect=capture_entrypoint.CaptureConfigurationError("invalid"),
        ) as reporter_request:
            capture_entrypoint.report({"state": "Failed"})

        reporter_request.assert_called_once_with({"state": "Failed"})

    def test_capture_session_superseded_detection_requires_claim_marker(self):
        cases = (
            (
                400,
                {
                    "kind": "Status",
                    "status": "Failure",
                    "reason": "BadRequest",
                    "code": 400,
                    "message": "runtimeResult.sourcePodName is already claimed",
                },
                True,
            ),
            (
                403,
                {
                    "kind": "Status",
                    "status": "Failure",
                    "reason": "Forbidden",
                    "code": 403,
                    "message": "reporter identity is not authorized for this KernelCacheCapture",
                },
                True,
            ),
            (
                409,
                {
                    "kind": "Status",
                    "status": "Failure",
                    "reason": "Conflict",
                    "code": 409,
                    "message": "runtimeResult.sourcePodName is already claimed",
                },
                True,
            ),
            (
                422,
                {
                    "kind": "Status",
                    "status": "Failure",
                    "reason": "Invalid",
                    "code": 422,
                    "message": "reporter identity is not authorized for this KernelCacheCapture",
                },
                True,
            ),
            (
                422,
                {
                    "kind": "Status",
                    "status": "Failure",
                    "reason": "Invalid",
                    "code": 422,
                    "message": "admission webhook rejected request: test failed",
                },
                False,
            ),
            (422, "not-json", False),
        )
        for status_code, response, expected in cases:
            with self.subTest(status_code=status_code, response=response):
                body = response if isinstance(response, str) else json.dumps(response)
                self.assertEqual(
                    expected,
                    capture_entrypoint.is_capture_session_superseded(status_code, body),
                )

    def test_report_stops_when_capture_session_is_superseded(self):
        with mock.patch.object(
            capture_entrypoint,
            "reporter_request",
            side_effect=capture_entrypoint.CaptureSessionSuperseded(),
        ):
            with self.assertRaises(capture_entrypoint.CaptureSessionSuperseded):
                capture_entrypoint.report({"state": "Capturing"})

    def test_report_stops_when_capture_target_is_deleted(self):
        with mock.patch.object(
            capture_entrypoint,
            "reporter_request",
            side_effect=capture_entrypoint.CaptureTargetGone(),
        ):
            with self.assertRaises(capture_entrypoint.CaptureTargetGone):
                capture_entrypoint.report({"state": "Capturing"})


if __name__ == "__main__":
    unittest.main()
