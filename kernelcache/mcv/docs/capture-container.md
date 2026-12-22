# MCV Capture Container Contract

The kernel cache controller adds the MCV image to a model workload's Pod as an ephemeral container once
the runtime is ready. `capture-entrypoint.py` packs the files of the runtime's cache that changed after
the runtime started, pushes the image, writes the result to the container's termination message, and
exits.

## Capture flow

1. Lower its own CPU priority (`nice` 19) and raise its OOM score to 1000, so that the runtime, which
   shares the Pod's CPU and memory, comes first.
2. Read `MCV_CAPTURE_CONFIG`.
3. Wait for the registry token when `MCV_REGISTRY_ACCESS_FILE` is set (up to five minutes).
4. Run `mcv --create --builder oci --changed-after <time>`, up to three times when the push fails.
5. Write the result to `/dev/termination-log` and exit: 0 for `Succeeded` and `Unchanged`, 1 for
   `Failed`.

The program ends itself after 50 minutes. The controller gives a session an hour.

## `MCV_CAPTURE_CONFIG`

```json
{
  "version": 2,
  "cacheDir": "/workspace/cache/0",
  "targetImage": "quay.io/example/kernel-cache:capture-1",
  "capture": {
    "name": "kernel-cache-capture",
    "namespace": "default",
    "sessionID": "capture-session-id"
  },
  "cachePaths": [
    {
      "containerName": "vllm",
      "containerPath": "/var/cache/vllm",
      "ociPath": "io.vllm.cache"
    }
  ],
  "changedAfter": "2026-12-18T10:00:00Z"
}
```

`cacheDir`, `targetImage` and `changedAfter` are required. `cacheDir` is the runtime's cache volume,
mounted read-only. `changedAfter` is when the Pod's init containers ended: what changed after it is the
runtime's. `cachePaths` names the cache in the runtime container for messages and the image's OCI path.

## Result

The termination message is the JSON that `mcv --result` writes, at most 4096 bytes, with a message of
at most 1024 characters:

```json
{"state": "Succeeded", "imageReference": "quay.io/example/kernel-cache@sha256:...", "cacheSizeBytes": 123, "completedAt": "...", "kernels": "tilelang 10, triton 28"}
```

| `state` | `reason` | Meaning |
| --- | --- | --- |
| `Succeeded` | | The image was pushed. |
| `Unchanged` | | Nothing changed after `changedAfter`. |
| `Failed` | `NoKernels` | No file is a compiled kernel. Not tried again in this container. |
| `Failed` | `CaptureFailed` | The push failed three times, the configuration is invalid, the registry token did not arrive, or the deadline passed. |

## Registry access

- `MCV_REGISTRY_ACCESS_FILE` is the registry token that the controller renews in the Pod's projected
  volume while the capture runs.
- `MCV_REGISTRY_ALLOWED_ENDPOINT` limits the token to the target registry.
- `MCV_REGISTRY_CA_FILE` and `MCV_REGISTRY_INSECURE` control TLS to the registry.
