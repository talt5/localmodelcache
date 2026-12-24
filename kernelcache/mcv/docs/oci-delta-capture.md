# OCI Image Creation and Delta Capture

MCV supports two image creation paths:

- Docker or Buildah creates a local image using the available container tool.
- The OCI builder packages the cache in-process and pushes it directly to a registry.

The OCI builder is the path used by the KernelCache capture container.

## Create an OCI image

```bash
mcv --create \
  --builder oci \
  --image quay.io/example/kernel-cache:latest \
  --dir /path/to/cache
```

The OCI builder creates a single-layer compat image and pushes it to the registry. The command does not require a local Docker or Buildah daemon.

## Capture only a baseline snapshot

```bash
mcv --snapshot \
  --dir /path/to/cache \
  --snapshot-file /tmp/mcv/cache-snapshot.json
```

The snapshot records directories and regular files below the cache root. File content is identified with a SHA-256 digest. `dummy_cache` is excluded by default. Additional directories can be excluded with repeated `--exclude-dir`
flags:

```bash
mcv --snapshot \
  --dir /path/to/cache \
  --exclude-dir dummy_cache \
  --exclude-dir temporary \
  --snapshot-file /tmp/mcv/cache-snapshot.json
```

## Create an image from changes after a snapshot

```bash
mcv --create \
  --builder oci \
  --image quay.io/example/kernel-cache:capture-1 \
  --dir /path/to/cache \
  --delta-from-snapshot \
  --snapshot-file /tmp/mcv/cache-snapshot.json \
  --result /tmp/mcv/result.json
```

The command compares the saved snapshot with the current cache. If only new or changed content is present below existing cache directories, MCV creates a directory-only OCI image. The image contains the current contents of the affected directories, not the snapshot file itself.

MCV creates a full image when a directory-only layer cannot represent the change. This includes:

- deleted files
- changes to files directly below the cache root
- an initial cache with no usable baseline content
- a legacy snapshot without file state

If there are no changes after applying exclusions, the command returns an `Unchanged` result and does not push an image.

## Create an image from changes after a time

```bash
mcv --create \
  --builder oci \
  --image quay.io/example/kernel-cache:capture-1 \
  --dir /path/to/cache \
  --changed-after 2026-12-18T10:00:00Z \
  --result /tmp/mcv/result.json
```

Instead of a saved snapshot, MCV takes as the baseline the cache as it was at that time: the files
and directories whose change time (`ctime`) is earlier. It then creates the image as it does from a
snapshot. The capture container passes the time when the Pod's init containers ended, so it needs no
snapshot taken before the runtime starts. A process cannot set `ctime` back, unlike `mtime`.

## Result file

Pass `--result` to write a JSON result after image creation:

```json
{
  "state": "Succeeded",
  "imageReference": "quay.io/example/kernel-cache@sha256:...",
  "cacheSizeBytes": 123456,
  "completedAt": "2026-09-16T12:00:00Z"
}
```

The `state` is `Succeeded`, `Unchanged` or `Failed`. `imageReference` is the
immutable digest reference for a pushed image and is empty otherwise. `message`
says why the creation failed, or which files a pushed image leaves out because
the runtime never stopped writing to them. `--snapshot` writes the file only when
it fails.

## Registry access

When no explicit credential is configured, MCV uses the default registry keychain. For workload or service-account credentials, configure the registry access before using the OCI builder:

| Variable | Purpose |
|---|---|
| `MCV_REGISTRY_ACCESS_FILE` | JSON access file containing registry, username, token, and expiry |
| `MCV_REGISTRY_ALLOWED_ENDPOINT` | Registry allowed to receive the configured credential |
| `MCV_REGISTRY_CA_FILE` | Additional CA certificate for the registry |

Credentials are checked against the target registry before a request is sent.

## Dates and modes

The files of the cache keep the time of their last change, to the nanosecond: libraries that build with
ninja, such as FlashInfer, compile a kernel again when it is older than its sources, or newer than ninja's
record of it. The files of the manifest have no date, so that pushing the same cache again makes the same
image. Everyone can read the files, and a file that its owner could run stays a program (`0755`).

## Entries that are left out

The snapshot and the image leave out, with a warning in the log of `--create`:

- symbolic links, sockets, pipes and devices
- names that start with `.wh.`, which image layers reserve
- the directories of Hugging Face's cache (`huggingface`, `models--*`, `datasets--*`, `spaces--*`), which hold downloads and not kernels
- files and directories that MCV cannot read
- files that the runtime is still writing to after a minute
- what a library writes before it renames it into its cache: folders named `.staging` or `.staging-*`, `kernel_tmp.cubin`, and names with `tmp` after a dot, such as `<key>.o.tmp.<pid>`

The OCI staging path can resolve absolute cache symlinks when `MCV_CACHE_LINK_ROOT` is set. The link target must remain inside that allowed root. Links outside the root are left out.

## Snapshot compatibility

The current snapshot format includes file state. Older directory-only snapshots are still readable, but MCV falls back to a full image when they are used for delta creation.
