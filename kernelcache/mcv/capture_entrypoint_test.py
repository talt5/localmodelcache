import contextlib
import importlib.util
import json
import os
import pathlib
import signal
import subprocess
import sys
import tempfile
import time
import unittest
from unittest import mock


ENTRYPOINT = pathlib.Path(__file__).with_name("capture-entrypoint.py")
SPEC = importlib.util.spec_from_file_location("capture_entrypoint", ENTRYPOINT)
capture_entrypoint = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(capture_entrypoint)


CAPTURE_CONFIG = {
    "version": 2,
    "cacheDir": "/workspace/cache/0",
    "targetImage": "registry.example/team/cache:rev-tesla-t4",
    "capture": {"name": "capture", "namespace": "team", "sessionID": "session-id"},
    "cachePaths": [
        {"containerName": "vllm", "containerPath": "/tmp/vllm", "ociPath": "io.vllm.cache"}
    ],
    "changedAfter": "2026-12-18T10:00:00Z",
}


def environment(**config):
    return {"MCV_CAPTURE_CONFIG": json.dumps({**CAPTURE_CONFIG, **config})}


class CaptureEntrypointTest(unittest.TestCase):
    def test_configuration_is_read(self):
        with mock.patch.dict(os.environ, environment()):
            self.assertEqual(CAPTURE_CONFIG, capture_entrypoint.capture_config())

    def test_configuration_is_checked(self):
        cases = {
            "": "MCV_CAPTURE_CONFIG is required",
            "{": "valid JSON",
            "[]": "JSON object",
            json.dumps({**CAPTURE_CONFIG, "version": 1}): "unsupported version",
            json.dumps({**CAPTURE_CONFIG, "cacheDir": ""}): "cacheDir is required",
            json.dumps({**CAPTURE_CONFIG, "targetImage": None}): "targetImage is required",
            json.dumps({k: v for k, v in CAPTURE_CONFIG.items() if k != "changedAfter"}): (
                "changedAfter is required"
            ),
            json.dumps({**CAPTURE_CONFIG, "cachePaths": "x"}): "must be an array",
        }
        for value, message in cases.items():
            with self.subTest(value=value), mock.patch.dict(
                os.environ, {"MCV_CAPTURE_CONFIG": value}
            ):
                with self.assertRaisesRegex(capture_entrypoint.CaptureConfigurationError, message):
                    capture_entrypoint.capture_config()

    def test_messages_name_the_cache_path_of_the_runtime(self):
        path = capture_entrypoint.runtime_cache_path
        self.assertEqual("/tmp/vllm", path(CAPTURE_CONFIG))
        for cache_paths in ([], [{}], ["/tmp/vllm"], None):
            config = {"cacheDir": "/workspace/cache/0", "cachePaths": cache_paths}
            self.assertEqual("/workspace/cache/0", path(config))

    def test_unchanged_message_says_when_the_runtime_wrote_nothing(self):
        with tempfile.TemporaryDirectory() as directory:
            message = capture_entrypoint.unchanged_message(directory, "/tmp/vllm")
            self.assertIn("wrote nothing under /tmp/vllm", message)
            os.mkdir(os.path.join(directory, "torch_compile_cache"))
            message = capture_entrypoint.unchanged_message(directory, "/tmp/vllm")
            self.assertIn("added no kernels under /tmp/vllm", message)

    @contextlib.contextmanager
    def capture_of(self, *runs, **config):
        """Run a capture, with the given behaviours of mcv --create, and yield its result."""
        commands = []
        with tempfile.TemporaryDirectory() as directory:
            result_path = os.path.join(directory, "result.json")
            creates = iter(runs)

            def mcv(command, deadline):
                self.assertEqual(result_path, command[command.index("--result") + 1])
                self.assertFalse(os.path.exists(result_path), "an earlier result is left")
                self.assertGreater(deadline, time.monotonic())
                commands.append(command)
                next(creates)(result_path)

            with (
                mock.patch.dict(os.environ, environment(**config)),
                mock.patch.object(capture_entrypoint, "RESULT_PATH", result_path),
                mock.patch.object(capture_entrypoint, "CREATE_RETRY_DELAY_SECONDS", 0),
                mock.patch.object(capture_entrypoint, "run_command", side_effect=mcv),
            ):
                result = capture_entrypoint.capture()
            self.assertIsNone(next(creates, None), "mcv did not run as often as expected")
        self.commands = commands
        yield result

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

    def test_capture_packs_what_changed_after_the_runtime_started(self):
        with self.capture_of(self.mcv_creates(cacheSizeBytes=12, completedAt="now")) as result:
            self.assertEqual(
                {
                    "state": "Succeeded",
                    "imageReference": "a@sha256:b",
                    "cacheSizeBytes": 12,
                    "completedAt": "now",
                },
                result,
            )
        command = self.commands[0]
        self.assertEqual("/mcv", command[0])
        for flag, value in {
            "--builder": "oci",
            "--image": CAPTURE_CONFIG["targetImage"],
            "--dir": "/workspace/cache/0",
            "--changed-after": "2026-12-18T10:00:00Z",
            # Pods look for the cache where the capture says it is.
            "--oci-path": "io.vllm.cache",
        }.items():
            self.assertEqual(value, command[command.index(flag) + 1], flag)
        self.assertIn("--create", command)
        self.assertNotIn("--delta-from-snapshot", command)
        self.assertNotIn("--size-limit", command, "a capture without a limit has none")

    def test_capture_passes_the_size_limit(self):
        with self.capture_of(self.mcv_creates(), sizeLimitBytes=8 << 30) as result:
            self.assertEqual("Succeeded", result["state"])
        command = self.commands[0]
        self.assertEqual(str(8 << 30), command[command.index("--size-limit") + 1])
        for limit in (0, -1, "8Gi", True):
            with self.capture_of(self.mcv_creates(), sizeLimitBytes=limit):
                pass
            self.assertNotIn("--size-limit", self.commands[0], limit)

    def test_capture_of_a_cache_that_is_too_large_is_not_retried(self):
        with self.capture_of(
            self.mcv_fails(
                capture_entrypoint.MCV_EXIT_TOO_LARGE,
                "the cache is larger than the capture size limit of 8Gi",
            ),
            sizeLimitBytes=8 << 30,
        ) as result:
            self.assertEqual("Failed", result["state"])
            self.assertEqual("CacheTooLarge", result["reason"])
            self.assertIn("/tmp/vllm", result["message"])
            self.assertIn("size limit of 8Gi", result["message"])
        self.assertEqual(1, len(self.commands))

    def test_create_retries_a_failed_push(self):
        with self.capture_of(self.mcv_fails(1, "push failed"), self.mcv_creates()) as result:
            self.assertEqual("Succeeded", result["state"])
        self.assertEqual(2, len(self.commands))

    def test_failed_capture_reports_what_mcv_says(self):
        unauthorized = "push OCI image registry.example/cache: 401 Unauthorized"
        with self.capture_of(
            self.mcv_fails(1, "first"), self.mcv_fails(1, "second"), self.mcv_fails(1, unauthorized)
        ) as result:
            self.assertEqual("Failed", result["state"])
            self.assertEqual("CaptureFailed", result["reason"])
            self.assertIn(unauthorized, result["message"])
            self.assertIn("another Pod of the revision captures again", result["message"])

    def test_failed_capture_never_reports_an_earlier_attempt(self):
        with self.capture_of(
            self.mcv_fails(1, "first"), self.mcv_fails(1, "second"), self.mcv_fails(-signal.SIGKILL)
        ) as result:
            self.assertIn("ran out of memory", result["message"])
            self.assertNotIn("second", result["message"])
        with self.capture_of(
            self.mcv_fails(1, "first"), self.mcv_fails(1, "second"), self.mcv_fails(3)
        ) as result:
            self.assertIn("mcv exit code 3", result["message"])
            self.assertNotIn("second", result["message"])
        with self.capture_of(*[self.mcv_fails(-signal.SIGSEGV)] * 3) as result:
            self.assertIn("signal 11", result["message"])

    def test_capture_without_kernels_is_not_retried_and_names_the_path(self):
        with self.capture_of(
            self.mcv_fails(
                capture_entrypoint.MCV_EXIT_NO_KERNELS,
                "no compiled kernels found: no compiled file among modelinfos",
            )
        ) as result:
            self.assertEqual("NoKernels", result["reason"])
            self.assertIn("/tmp/vllm", result["message"])
            self.assertIn("among modelinfos", result["message"])
        self.assertEqual(1, len(self.commands))

    def test_unchanged_capture_names_the_path_of_the_runtime(self):
        with tempfile.TemporaryDirectory() as directory:
            with self.capture_of(self.mcv_creates(state="Unchanged"), cacheDir=directory) as result:
                self.assertEqual("Unchanged", result["state"])
                self.assertIn("wrote nothing under /tmp/vllm", result["message"])

    def test_a_capture_without_a_result_fails(self):
        with self.capture_of(lambda result_path: None) as result:
            self.assertEqual("Failed", result["state"])
            self.assertIn("mcv wrote no result", result["message"])

    def test_a_capture_with_a_bad_configuration_fails(self):
        with mock.patch.dict(os.environ, {"MCV_CAPTURE_CONFIG": "{"}):
            result = capture_entrypoint.capture()
        self.assertEqual("Failed", result["state"])
        self.assertIn("valid JSON", result["message"])

    def test_a_stopped_capture_fails(self):
        def stop(command, deadline):
            raise capture_entrypoint.Stopped(signal.SIGTERM)

        with (
            mock.patch.dict(os.environ, environment()),
            mock.patch.object(capture_entrypoint, "run_command", side_effect=stop),
        ):
            result = capture_entrypoint.capture()
        self.assertEqual("Failed", result["state"])
        self.assertIn("stopped", result["message"])

    def test_registry_access_wait(self):
        with tempfile.TemporaryDirectory() as directory:
            access = os.path.join(directory, "access.json")
            with mock.patch.dict(os.environ, {"MCV_REGISTRY_ACCESS_FILE": ""}):
                capture_entrypoint.wait_for_registry_access(time.monotonic() + 1)
            sleeps = []

            def kubelet_writes_the_access(seconds):
                sleeps.append(seconds)
                with open(access, "w", encoding="utf-8") as file:
                    json.dump({"token": "t"}, file)

            with (
                mock.patch.dict(os.environ, {"MCV_REGISTRY_ACCESS_FILE": access}),
                mock.patch.object(capture_entrypoint.time, "sleep", side_effect=kubelet_writes_the_access),
            ):
                capture_entrypoint.wait_for_registry_access(time.monotonic() + 60)
            self.assertEqual(1, len(sleeps))

            os.remove(access)
            with (
                mock.patch.dict(os.environ, {"MCV_REGISTRY_ACCESS_FILE": access}),
                mock.patch.object(capture_entrypoint, "ACCESS_TIMEOUT_SECONDS", 0),
            ):
                with self.assertRaisesRegex(RuntimeError, "registry access did not arrive"):
                    capture_entrypoint.wait_for_registry_access(time.monotonic() + 60)

    def test_command_ends_at_the_deadline_with_its_process_group(self):
        with tempfile.TemporaryDirectory() as directory:
            marker = os.path.join(directory, "child")
            # The shell starts a child that would outlive it.
            command = ["/bin/sh", "-c", f"sleep 30 & echo $! > {marker}; wait"]
            started = time.monotonic()
            with self.assertRaises(capture_entrypoint.DeadlineExceeded):
                capture_entrypoint.run_command(command, time.monotonic() + 0.5)
            self.assertLess(time.monotonic() - started, 10)
            with open(marker, encoding="utf-8") as file:
                child = int(file.read())
            time.sleep(0.1)
            with self.assertRaises(ProcessLookupError):
                os.kill(child, 0)

    def test_command_failure_and_success(self):
        capture_entrypoint.run_command(["true"], time.monotonic() + 10)
        with self.assertRaises(subprocess.CalledProcessError) as raised:
            capture_entrypoint.run_command(["sh", "-c", "exit 3"], time.monotonic() + 10)
        self.assertEqual(3, raised.exception.returncode)

    def test_termination_message_fits(self):
        for message in ("x" * 5000, "é" * 5000, '"' * 5000):
            with self.subTest(character=message[0]):
                data = capture_entrypoint.termination_message(
                    {"state": "Failed", "reason": "CaptureFailed", "message": message}
                )
                self.assertLessEqual(len(data.encode("utf-8")), 4096)
                result = json.loads(data)
                self.assertLessEqual(len(result["message"]), 1024)
                self.assertTrue(message.startswith(result["message"]))

    def test_finish_writes_the_result_and_returns_the_exit_code(self):
        with tempfile.TemporaryDirectory() as directory:
            log = os.path.join(directory, "termination-log")
            with mock.patch.object(capture_entrypoint, "TERMINATION_LOG", log):
                for state, code in (("Succeeded", 0), ("Unchanged", 0), ("Failed", 1)):
                    self.assertEqual(code, capture_entrypoint.finish({"state": state}))
                    with open(log, encoding="utf-8") as file:
                        self.assertEqual({"state": state}, json.load(file))
            unwritable = os.path.join(directory, "missing", "termination-log")
            with mock.patch.object(capture_entrypoint, "TERMINATION_LOG", unwritable):
                self.assertEqual(1, capture_entrypoint.finish({"state": "Failed"}))

    def test_capture_gives_way_to_the_runtime(self):
        opened = mock.mock_open()
        with (
            mock.patch.object(capture_entrypoint.os, "nice") as nice,
            mock.patch("builtins.open", opened),
        ):
            capture_entrypoint.lower_priority()
        nice.assert_called_once_with(19)
        opened.assert_called_once_with("/proc/self/oom_score_adj", "w", encoding="utf-8")
        opened().write.assert_called_once_with("1000")
        with (
            mock.patch.object(capture_entrypoint.os, "nice", side_effect=OSError),
            mock.patch("builtins.open", side_effect=OSError),
        ):
            capture_entrypoint.lower_priority()

    def test_program_exits_with_the_result(self):
        """Run the program as the container does, with a fake mcv."""
        with tempfile.TemporaryDirectory() as directory:
            fake = os.path.join(directory, "mcv")
            log = os.path.join(directory, "termination-log")
            with open(fake, "w", encoding="utf-8") as file:
                file.write(
                    "#!/bin/sh\n"
                    'while [ "$1" != --result ]; do shift; done\n'
                    'echo \'{"state":"Succeeded","imageReference":"a@sha256:b"}\' > "$2"\n'
                )
            os.chmod(fake, 0o755)
            program = ENTRYPOINT.read_text(encoding="utf-8").replace('"/mcv"', repr(fake))
            script = os.path.join(directory, "capture.py")
            with open(script, "w", encoding="utf-8") as file:
                file.write(program)
            env = {
                **os.environ,
                **environment(),
                "MCV_RESULT_PATH": os.path.join(directory, "result.json"),
                "MCV_TERMINATION_LOG": log,
            }
            completed = subprocess.run(
                [sys.executable, "-I", script], env=env, capture_output=True, timeout=60
            )
            self.assertEqual(0, completed.returncode, completed.stderr)
            with open(log, encoding="utf-8") as file:
                self.assertEqual(
                    {"state": "Succeeded", "imageReference": "a@sha256:b"}, json.load(file)
                )


def make_folders(root, *folders, files=()):
    for folder in folders:
        os.makedirs(os.path.join(root, folder), exist_ok=True)
    for file in files:
        os.makedirs(os.path.dirname(os.path.join(root, file)), exist_ok=True)
        with open(os.path.join(root, file), "w", encoding="utf-8") as handle:
            handle.write("x")


# What vLLM keeps of one compiled model: a folder per configuration and one per rank in each.
VLLM_CACHE = (
    "torch_compile_cache/812060ef78/rank_0_0/backbone",
    "torch_compile_cache/torch_aot_compile/" + "a" * 64 + "/rank_0_0",
)


class CheckTest(unittest.TestCase):
    """The check tells whether the runtime compiled its kernels again although it got a cache."""

    def check(self, cache, source):
        with tempfile.TemporaryDirectory() as directory:
            runtime_dir = os.path.join(directory, "runtime")
            source_dir = os.path.join(directory, "source")
            for root, folders in ((runtime_dir, cache), (source_dir, source)):
                if folders is not None:
                    make_folders(root, *folders)
            return capture_entrypoint.check_cache(runtime_dir, source_dir)

    def test_a_runtime_that_used_the_cache_compiled_nothing_new(self):
        result = self.check(VLLM_CACHE, VLLM_CACHE)
        self.assertEqual("Used", result["state"], result)

    def test_the_cache_of_the_cuda_driver_does_not_count(self):
        # The driver compiles PTX for the GPU on each start, whatever vLLM loaded.
        result = self.check(VLLM_CACHE + ("nv/ComputeCache/a/b",), VLLM_CACHE)
        self.assertEqual("Used", result["state"], result)

    def test_a_runtime_that_compiled_again_ignored_the_cache(self):
        compiled = (
            "torch_compile_cache/5d1c0b9e2a/rank_0_0/backbone",
            "torch_compile_cache/torch_aot_compile/" + "b" * 64 + "/rank_0_0",
        )
        result = self.check(VLLM_CACHE + compiled, VLLM_CACHE)
        self.assertEqual("Ignored", result["state"], result)
        self.assertEqual(
            "the runtime compiled again: torch_compile_cache/5d1c0b9e2a, "
            "torch_compile_cache/torch_aot_compile/" + "b" * 64,
            result["message"],
        )

    def test_a_rank_that_the_cache_lacks_was_compiled_again(self):
        result = self.check(
            VLLM_CACHE + ("torch_compile_cache/812060ef78/rank_1_0",), VLLM_CACHE
        )
        self.assertEqual("Ignored", result["state"], result)
        self.assertEqual(
            "the runtime compiled again: torch_compile_cache/812060ef78/rank_1_0",
            result["message"],
        )

    def test_the_folder_of_ahead_of_time_compiled_models_is_none_itself(self):
        cache = ("torch_compile_cache/812060ef78/rank_0_0",)
        result = self.check(cache + ("torch_compile_cache/torch_aot_compile",), cache)
        self.assertEqual("Used", result["state"], result)

    def test_a_runtime_that_compiles_nothing_ignored_nothing(self):
        result = self.check(("nv/ComputeCache",), VLLM_CACHE)
        self.assertEqual("Used", result["state"], result)

    def check_files(self, runtime, source, links=()):
        """Check caches of files, given as {path: content}. links are files of the cache that the
        linker linked rather than copied."""
        with tempfile.TemporaryDirectory() as directory:
            runtime_dir = os.path.join(directory, "runtime")
            source_dir = os.path.join(directory, "source")
            for root, files in ((runtime_dir, runtime), (source_dir, source)):
                os.makedirs(root)
                for path, content in files.items():
                    os.makedirs(os.path.dirname(os.path.join(root, path)), exist_ok=True)
                    with open(os.path.join(root, path), "wb") as file:
                        file.write(content)
            for path in links:
                os.makedirs(os.path.dirname(os.path.join(runtime_dir, path)), exist_ok=True)
                os.symlink(f"/not/in/this/container/{path}", os.path.join(runtime_dir, path))
            return capture_entrypoint.check_cache(runtime_dir, source_dir)

    def tilelang(self, *keys):
        return {
            f"tilelang/0.1.12/linux-x86_64/kernels/{key}/{name}": content
            for key in keys
            for name, content in (("executable.so", b"\x7fELF"), ("device_kernel.cu", b"void f();"))
        }

    def test_the_kernels_of_a_library_count(self):
        # vLLM runs DeepSeek V4.1 without torch.compile: only the caches of libraries tell.
        triton = {"triton/K/kernel.cubin": b"\x7fELF"}
        cache = {**self.tilelang("a", "b", "c"), **triton}
        result = self.check_files(cache, cache)
        self.assertEqual("Used", result["state"], result)
        self.assertEqual(
            "compiled files in the cache: tilelang 3, triton 1; new compiled files: none",
            result["message"],
        )
        result = self.check_files({**cache, **self.tilelang("d", "e", "f")}, cache)
        self.assertEqual("Ignored", result["state"], result)
        self.assertEqual(
            "the runtime compiled again: tilelang (3 new compiled files, and the cache has 3)",
            result["message"],
        )

    def test_a_few_more_kernels_do_not_mean_that_the_cache_was_ignored(self):
        cache = self.tilelang("a", "b", "c")
        newlib = {"newlib/k.so": b"\x7fELF", "newlib/k.json": b"{}"}
        result = self.check_files({**cache, **self.tilelang("d"), **newlib}, cache)
        self.assertEqual("Used", result["state"], result)
        self.assertEqual(
            "compiled files in the cache: tilelang 3; new compiled files: newlib 1, tilelang 1",
            result["message"],
        )

    def test_a_cache_of_compiled_models_is_judged_by_them(self):
        # The runtime loaded its model from the cache, even though a library compiled its kernels
        # again: to capture another cache would not change that.
        model = "torch_compile_cache/torch_aot_compile/" + "a" * 64
        cache = {f"{model}/rank_0_0/model": b"x", "triton/K/launcher.so": b"\x7fELF"}
        again = {f"triton/{key}/k.cubin": b"\x7fELF" for key in range(28)}
        result = self.check_files({**cache, **again}, cache)
        self.assertEqual("Used", result["state"], result)
        self.assertEqual(
            "compiled files in the cache: triton 1; new compiled files: triton 28",
            result["message"],
        )
        # One that compiled its model again did not use the cache, whatever the libraries say.
        other = {"torch_compile_cache/torch_aot_compile/" + "b" * 64 + "/rank_0_0/model": b"x"}
        result = self.check_files({**cache, **again, **other}, cache)
        self.assertEqual("Ignored", result["state"], result)
        self.assertEqual(
            "the runtime compiled again: torch_compile_cache/torch_aot_compile/" + "b" * 64,
            result["message"],
        )

    def test_linked_files_are_the_caches_own(self):
        cache = self.tilelang("a")
        result = self.check_files({}, cache, links=[*cache, "tilelang/dangling.so"])
        self.assertEqual("Used", result["state"], result)

    def test_the_driver_and_files_that_are_no_kernels_do_not_count(self):
        cache = self.tilelang("a")
        runtime = {**cache, "nv/ComputeCache/a": b"\x7fELF", "modelinfos/m.json": b"{}"}
        self.assertEqual("Used", self.check_files(runtime, cache)["state"])

    def test_many_folders_are_counted_rather_than_named(self):
        compiled = tuple(f"torch_compile_cache/{index:010d}/rank_0_0" for index in range(8))
        result = self.check(compiled, VLLM_CACHE)
        self.assertEqual("Ignored", result["state"], result)
        self.assertTrue(result["message"].endswith(", and 3 more"), result["message"])

    def test_a_missing_folder_is_a_failure_not_a_verdict(self):
        for name, cache, source in (
            ("runtime", None, VLLM_CACHE),
            ("source", VLLM_CACHE, None),
        ):
            with self.subTest(name):
                result = self.check(cache, source)
                self.assertEqual("Failed", result["state"], result)

    def test_configuration_is_checked(self):
        for value in (
            "",
            "{",
            json.dumps({"version": 2, "cacheDir": "/a", "sourceDir": "/b"}),
            json.dumps({"version": 1, "cacheDir": "/a"}),
        ):
            with self.subTest(value), mock.patch.dict(os.environ, {"MCV_CHECK_CONFIG": value}):
                result = capture_entrypoint.check()
                self.assertEqual("Failed", result["state"], result)

    def test_the_check_reports_in_its_termination_message(self):
        with tempfile.TemporaryDirectory() as directory:
            runtime_dir = os.path.join(directory, "runtime")
            source_dir = os.path.join(directory, "source")
            make_folders(source_dir, *VLLM_CACHE)
            make_folders(runtime_dir, *VLLM_CACHE, "torch_compile_cache/5d1c0b9e2a/rank_0_0")
            log = os.path.join(directory, "termination-log")
            env = {
                **os.environ,
                "MCV_CHECK_MODE": "true",
                "MCV_CHECK_CONFIG": json.dumps(
                    {"version": 1, "cacheDir": runtime_dir, "sourceDir": source_dir}
                ),
                "MCV_TERMINATION_LOG": log,
            }
            completed = subprocess.run(
                [sys.executable, "-I", str(ENTRYPOINT)], env=env, capture_output=True, timeout=60
            )
            self.assertEqual(0, completed.returncode, completed.stderr)
            with open(log, encoding="utf-8") as file:
                reported = json.load(file)
            self.assertEqual("Ignored", reported["state"])
            self.assertIn("torch_compile_cache/5d1c0b9e2a", reported["message"])


if __name__ == "__main__":
    unittest.main()
