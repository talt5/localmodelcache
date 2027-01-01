# LocalModelCache

Caches models and compiled GPU kernels on Kubernetes nodes for any workload. It does not serve models. It is a fork of KServe trimmed to model management: InferenceService and LLMInferenceService are gone, so do not reintroduce them or their names (`TestNoUpstreamNames` fails). The Go code implements custom controllers with controller-runtime. The API group is `local.cache.ai/v1alpha1`.

The target platform is OpenShift 4.22 (Kubernetes 1.35), often air-gapped. Plain Kubernetes is supported too.

## Constraints

- **Generated files are read-only.** `make precommit` overwrites them. Edit the source instead:

  | Generated | Source |
  | --- | --- |
  | `config/crd/{full,minimal}/*/local.cache.ai_*.yaml`, `charts/localmodelcache-crd*/templates/`, `test/crds/`, `zz_generated.deepcopy.go` | Go types in `pkg/apis/cache/v1alpha1` |
  | `config/rbac/{localmodel,localmodelnode,kernelcache,kernelcachenode}/role.yaml` | RBAC markers in the controllers |
  | `charts/localmodelcache/files/resources.yaml` | `config/` |
  | `charts/localmodelcache/values.yaml` | `charts/_common/*.yaml` |
  | `charts/localmodelcache/templates/_utils.tpl`, `_resources.tpl` | `charts/_common/*.tpl` |
  | `charts/*/README.md` | values comments and `README.md.gotmpl` |
  | `images.sh` | `images.env` |

  The other files in `charts/localmodelcache/files/` (`*-patch.yaml`), `templates/` and `values.schema.json` are written by hand.
- **CEL rules in kubebuilder markers**: write a rule that contains `''` as a backtick string with `""` instead, since gofmt turns `''` in a doc comment into `”`. A rule over a list or string needs `maxItems`/`maxLength` there, or the API server refuses the CRD for its estimated cost.
- **The Makefile is the source of truth.** Read `Makefile`, its `Makefile.*.mk` includes and `deps.env` (tool and release versions) before running or modifying build steps. GNU make 4 and GNU sed are required. On macOS, put Homebrew's `make` and `gnu-sed` `gnubin` folders first on `PATH`.
- **`make go-lint` rewrites code.** It runs `golangci-lint --fix`, whose `dupword` check has deleted words from string constants: a repeated `fi` in the embedded linker script, and a word of an expected event message. Run `make precommit` before testing on a cluster, or diff the tree after it and test again what it changed.
- **Two Go modules.** `kernelcache/mcv` has its own `go.mod` and needs gpgme and other CGO libraries. Where they are missing, `make vet` and `make go-lint` skip it and `make test` never runs it; the `mcv-build-test` workflow does. Without them, test it with `GOFLAGS="-tags=containers_image_openpgp,exclude_graphdriver_btrfs" go test -timeout 120s ./pkg/... ./cmd/...` in `kernelcache/mcv`. Change Go and shared dependency versions in both modules.
- **`go.sum` picks up stray lines** when you `go build` or `go run` a tool inside the repository, and sometimes from `make test-focus`. Run `git checkout go.sum` before precommit if you did not change dependencies.
- `kernelcache/mcv/mcv.Dockerfile` has CRLF line endings. Keep them.
- **Platform hooks.** `//go:build !distro` guards `pkg/controller/v1alpha1/localmodelnode/platform_default.go` and `pkg/testing/ctrl_default.go`. Distributions replace `cmd/*/main_start_default.go` instead. `GOTAGS` sets the tags.
- **Image names** must agree in `charts/_common`, `images.env` and the publishing workflows (`TestChartImagesArePublished`).
- **`make precommit` before committing.** It handles formatting, linting, code generation and manifest sync in the right order. When local Go is newer than `go.mod`, `verify-module-size` downloads the pinned toolchain into a temporary module cache and can fail to delete it. Then run the other precommit targets, commit, and run `make GOTOOLCHAIN=local verify-module-size`, which checks `HEAD`. Never run the whole precommit with `GOTOOLCHAIN=local`: golangci-lint then fails on the newer standard library.
- Keep `The KServe Authors` copyright headers. New files get `The LocalModelCache Authors`.

## Project Structure

- API types: `pkg/apis/cache/v1alpha1`
- Controllers: `pkg/controller/v1alpha1/{localmodel,localmodelnode,kernelcache,kernelcachenode}`
- Webhooks: `pkg/webhook/admission/{localmodelcache,localmodelnamespacecache,kernelcache}`
- Binaries: `cmd/localmodel` (controller and webhooks), `cmd/localmodelnode` and `cmd/kernelcachenode` (node agents), `cmd/crd-gen` (minimal CRDs)
- Settings: the `localmodelcache-config` ConfigMap, parsed by `pkg/localmodelcache/config.go`, `pkg/credentials` and `pkg/kernelcache/config`
- Model download image: `python/storage` (library) and `python/storage-initializer` (entrypoint)
- Kernel capture image: `kernelcache/mcv`
- Manifests: `config/` (kustomize) and `charts/` (Helm)
- Air-gapped bundle: `hack/airgapped`
- User documentation: `README.md` is the overview and the details are in `docs/`. The tests read `docs/model-cache.md` and `docs/samples`, and the bundle ships `docs/upgrade.md` and the site as a ZIM file (`hack/airgapped/build-docs.sh`)

## Design

Read this before changing the controllers:

- `NodeModelsReconciler` is the only writer of `LocalModelNode.spec`. It rebuilds it from all caches.
- A cache's folder on a node is keyed by its source: `sourceModelUri` and `storage.parameters`. Caches with the same source share it, and it is deleted with the last of them. A node that leaves its group keeps its files until then, and `placeModels` drops the models that it does not have and that no Pod there needs: the volume of the group lets no download run there.
- The claim `<cache>-<node group>` is rooted at the model's folder, so workloads need no `subPath`. Shared-PVC caches (`pvcRef`) do, from `status.subPath`.
- Volumes behind these claims are always `hostPath`. The kubelet relabels and re-owns `local` volumes for the first Pod, which locks out the others. For the same reason, workloads mount claims with `readOnly: true`.
- A `LocalModelCache` creates these claims in the namespaces of its `namespaceSelector` (by default those labelled `local.cache.ai/models: enabled`, see `WorkloadNamespaceSelector`), never in the job namespace, where the download claim has that name. Their volumes have a hash of namespace and claim in their name (`ClusterCacheVolumeName`), which keeps them apart from all others.
- Volumes carry a label with the cache UID, and orphans are deleted by it: Kubernetes ignores a finalizer added to an object that is being deleted.
- The node agent deletes model folders that it does not know, before it starts downloads, but never one that a Pod on its node uses, and none while it cannot tell which models all those Pods use. Downloads write to `<root>/.partial/<storage key>`, which the node agent renames to the model's folder once the Job succeeds, so a Pod never mounts a model that is half downloaded: its `hostPath` volume has type `Directory`, and the kubelet retries the mount until the folder exists. A model folder is therefore complete, even when the status of its download is lost, and a staging folder that no Job vouches for is removed. The agent also moves a folder there before it deletes it (`removedModel`), so that a deletion that fails halfway leaves nothing that passes for a model. The agent deletes a download Pod that writes nothing to its staging folder for `downloadStallTimeoutSeconds`, so that its Job retries it there and a download that always hangs fails the Job.
- On a new LocalModelNode, as after a node registered again, the node agent reports the folders it finds that the spec does not list in `status.foundModels`, and the controller takes back those of the caches of the node's groups. It evicts none of them while the agent reports them, which the agent stops once it sees the spec list them: the agent keeps a found folder that the spec drops, and a download would fill the disk next to it. The others go ten minutes after they were found (`foundModelGracePeriod`).
- With `requireMountedHostPath`, the node agent looks at each pass whether the `hostPath` is on a disk of its own (`findModelDisk`, from the root and device of its mount in `mountinfo`, which need no access to the host), before it touches a file there. While it is not, `waitForDisk` runs instead of the rest of the pass: the folder is that of another disk, so nothing in it may pass for the node's models, or their absence for a deletion. It keeps `modelStatus` and `foundModels`, unsets `usageObservedTime` so that nothing is evicted, and deletes all download Jobs, since one that succeeded on the node's own disk would vouch for an unfinished staging folder on the disk that returns. A container keeps the mounts it started with, so what the agent sees can be old: each download Pod checks its own mount in the init container `model-disk-check`, which fails the Job through its `podFailurePolicy` (the agent knows such a Job by that reason, so give download Jobs no other rule), and the agent restarts every ten minutes while the disk is missing. `mountPropagation: HostToContainer` shows it only a disk mounted at the `hostPath` itself.
- Each node holds the models of caches labelled `local.cache.ai/pinned` and the models that Pods on it use or used. `NodeModelsReconciler` decides with `localmodelcache.PlanNode`, per node and node group: `storageLimit` caps each node, and a model that needs room evicts the models that no Pod on the node uses and no cache pins, by the group's policy, or waits. A cache counts in the first of its groups that the node is in. The webhooks refuse only what can never fit: pinned models that exceed the limit together, or a model too large to fit next to them. A pin that leaves other models too little room is allowed, with a warning that names them.
- A model is in use on a node while a Pod there that has not finished mounts a claim of a volume of its folder. The node agent watches the Pods of its own node (a `spec.nodeName` field selector), maps their claims to folders with live reads, and reports `LocalModelNode.status.modelUsage`. The controller never caches Pods other than kernel cache Pods, and evicts nothing from a node while its agent has not set `usageObservedTime`. The agent unsets it while it cannot read the claim of a Pod, and then drops no count. `pendingPods` counts the Pods that have not started: a model that only they use is held for a Pod that may wait for another model. The agent records a `ModelDownloadError` Warning event on each of them that waits for a model folder whose download failed, once for each cause, since the kubelet's events only say that the folder is missing.
- `NodeGroupReconciler` is the only writer of `LocalModelNodeGroup.status`: the space each node uses, from the LocalModelNodes.
- `NodeAgentReconciler` is the only writer of the node selector, node affinity and tolerations of the node agent's DaemonSet, as `KernelCacheNodeReconciler` is for the kernel cache agent. It runs the agent on the nodes of all node groups: one list of node selector terms, without those that the API server would refuse, or a term that matches no node. The agent also stays on a node that left its groups, selected by name and with tolerations for the taints of that node, until it reports no models there (`agentHasWork`), since only it deletes them, so it drops the status of a model, or a found folder, only once the folder is gone. Each change of the template restarts every agent, so the same groups must give the same template. The chart sets neither affinity nor tolerations, or a Helm upgrade would reset them, and sets a node selector only until the controller has taken over, from a `lookup` of the DaemonSet, so that the agent does not run on every node meanwhile. The controller watches the DaemonSet, because a Helm rollback can still reset it.
- The node agent and its download Jobs have the tolerations of the settings and of all node groups (`NodeAgentTolerations`). One term or toleration that the API server refuses would stop the agent's placement and every download, so `validateTerm` and `validateToleration` must refuse at least what the API server does (the spec `Should leave out everything that the API server refuses`). The owner of the group gets an event. The same goes for the kernel cache agent, its prefetch Jobs and the `KernelCacheNodeGroup`s (`listNodeGroups`).
- Both download paths (node Jobs and shared-PVC imports) get their container, URI, env and fallback credential service account from `jobs.ResolveDownload`, and the settings of `storageInitializer`, such as `allowedPrivateHosts`, from `jobs.ApplySettings`. A `targetPrefix` changes only the URI the container receives: the folder stays keyed by the cache's `sourceModelUri`. Jobs record `Download.Spec`, the settings of the matching `ClusterStorageContainer` (node Jobs in an annotation, imports in their spec hash), so that a failed or unstarted download is replaced when it changes.
- Download Pods on the nodes run as the node agent's own UID (`downloadUser`), so that it can delete what any image writes. Shared-PVC imports do not: OpenShift gives them a UID from their namespace's range.
- The controller reads Secrets without the cache (`clientOptions` in `cmd/localmodel/cache.go`), since its RBAC has `get` only. It caches only kernel cache Pods, its own ConfigMap and the DaemonSet of the node agent (`cacheOptions`): read others with `APIReader`.
- A `KernelCache` that passed the check of its signature stays verified: its image is named by digest and cannot change, while certificates expire, CAs are renewed and registries go down. The verifier also trusts the CA in the signing Secret, which still has the old certificate of a renewed CA.
- The controller signs, with each captured image, what it was captured for: its GPU model, CPU model and compatibility footprint (`artifactClaims`, in the optional part of the cosign payload). A `KernelCache` passes its check only when a valid signature claims what its `spec.artifact` says, otherwise it fails with `TargetMismatch`, as does one whose signature has no claims.
- Once the runtime of a Pod that loaded a cache is ready, `KernelCacheCheckReconciler` adds the ephemeral container `kernel-cache-check`, the capture image in check mode, from the check settings that the webhook writes into the linker for each cache it mounts (`captureconfig.Check`). It lists the vLLM compile folders that the runtime made and the cache lacks, and counts the new compiled files of each library, which decide only for a cache without compile folders. The `KernelCache` reconciler reports a Pod whose runtime compiled again in `status.ignoredBy` and with `KernelCacheIgnored` events, and replaces nothing. `KernelCacheLinkerReconciler` records `KernelCacheUsed` on the Pod for a runtime that did not.
- Deployments and LeaderWorkerSets opt into the kernel cache with Pod template annotations. The Pod webhook must never hold up a Pod: without a usable cache the Pod starts without it, with a warning. The API server returns the warnings to the ReplicaSet or LWS, so the webhook also records them as Warning events on the workload (`KernelCacheSkipped`, or `KernelCacheWarning` when the Pod keeps its cache), one event per reason.
- No problem with the kernel cache may keep a Pod from starting. `KernelCacheBlockedPodReconciler` replaces a Pod that does not start for a reason in `pkg/kernelcache/blocked`: the linker or an image volume of the webhook fails for a minute, the node's agent says that it cannot get the cache, or the runtime crashes four times. `blocked.Memory`, which it shares with the webhook in the same process, then keeps the kernel cache out of the Pods of the revision for ten minutes. So the reconciler runs in every replica, whether it leads or not. The webhook also leaves a Pod alone after the API server refused the last one of its revision: a ReplicaSet says why in its `ReplicaFailure` condition, and a StatefulSet does not, so there the webhook remembers the Pods that it admitted and that nobody saw since. Whatever the webhook adds to a Pod must be covered by one of these. The linker's script always ends with exit code 0, and empties the cache path when it fails halfway. Its exit code counts only until somebody deletes its Pod, since the kubelet stops it then. An image that it waits for counts either way. `Handle` recovers from panics and never denies.
- A cache that fits a Pod and is left out, for whatever reason, gets a warning (`cachesOfPod`). `registry.Probe` asks the registry for the image of a cache before a Pod mounts it, and only a 404 from the configured registry, with credentials, counts as a deleted image: other registries answer 404 to hide what one may not read.
- client-go's recorder keeps the first note of a series of events with the same objects, reason and action. Where the note of one reason varies, pass `utils.EventAction(action, note)`, or the second problem shows the text of the first.
- A kernel cache loads only on the GPU model in its `spec.artifact.gpuModel`, the name in `/proc/driver/nvidia/gpus/*/information`, which torch compares too. Only the node knows it, so the Pod webhook mounts the best cache of each model the Pod can land on, and the init container `kernel-cache-linker` links the one that is equal. Its termination message is a `gpumodel.Decision`: the controller and the usage count follow it. The linker's script and `gpumodel.Detect` must read the driver's files alike (`TestKernelCacheLinkerLoadsOnlyTheCacheOfTheGPU` runs both, and needs GNU tools). Never add a node selector, an affinity or a GPU request: KAI Scheduler places the Pods.
- A cache made without an NVIDIA GPU loads only on the CPU model in its `spec.artifact.cpuModel`, the `model name` in `/proc/cpuinfo` (on arm64 the implementer and part): inductor compiles CPU kernels with `-march=native`, which crash on a CPU that lacks an instruction. What a cache is for is a `gpumodel.Target`: the GPU model, or without one the CPU model, never both. The linker's script and `cpumodel.Detect` must read cpuinfo alike (`TestKernelCacheLinkerLoadsOnlyTheCacheOfTheCPU`), and the script forks nothing per line, since large nodes have thousands. A cache that names neither model loads on no node.
- Each GPU model, and each CPU model of nodes without an NVIDIA GPU, has its own `KernelCacheCapture` per revision (`KernelCacheCaptureRevisionName`). The Pod webhook adds no capture container: it puts the capture plan (`captureconfig.Plan`) on the linker and a writable volume at the cache path. Once the linker is done and the runtime is ready, the controller claims the capture for the Pod with one status update and adds the ephemeral container `kernel-cache-capture-<session>`. It packs the files that changed after the init containers ended, pushes, and ends with its result in its termination message, which the controller records in `status.runtimeResult`. Ephemeral containers have no resources and never restart, so the controller fails a session whose container does not start in five minutes or does not end in an hour, and the next Pod of the revision claims the capture. A Pod captures once (its capture container stays in its spec), so the Pods of a revision never take turns, and a capture container that Kubernetes refuses (`CaptureRefused`) is not tried in other Pods. The controller tells Pods apart by UID (`producedBy`), since the Pods of a LeaderWorkerSet keep their names when their group restarts. A capture that is being deleted, as after its Deployment was deleted and created again, counts as gone, and a Pod waits until its image is deleted before it gets one of its own. A complete capture is captured again by a Pod that loaded no cache when its `KernelCache` was deleted (once the deletion is done, since it deletes the image), or when the identity of the cache that the Pod's plan captures (`captureconfig.RuntimeInfo.Identity`) is not the artifact's, such as after an upgrade that changed what the identity counts. The identity comes from the plan, image included, never from the running Pod: policy engines change Pods after the webhook, such as a tag to its digest. The webhook checks the same, so that a Pod whose cache only is not ready yet gets no capture plan. After a failure that another Pod would repeat (`CacheTooLarge`, `CaptureRefused`, `ProducerEvicted`) no Pod captures, and the webhook warns each. After any other (`CaptureCanRetry`) the next Pod does, also after `NoKernels`: the runtime may not have compiled yet, and a Pod without a capture plan or a cache does not get the variables that move its caches. The name of a captured `KernelCache` has a hash of the whole artifact (`capturedKernelCacheName`): two identities can have the same image, and a complete capture that gets no `KernelCache` is never captured again.
- Each place in a group of a LeaderWorkerSet (leader 0, workers 1 to size-1) has its own captures and caches, since each node compiles its own ranks: `spec.group` and the factors `group.size`, `group.workerIndex` and `group.leaderRuntimeHash`, which Deployments never get. `workload.Resolve` follows controller references with UID checks (leader: StatefulSet, or with hash identity ReplicaSet and Deployment, to the LWS; worker: StatefulSet to its leader Pod) and reads the LWS as unstructured, from what a Pod has when admitted, since the webhook of LWS may run later. The webhook records the group on each Pod (`internal.local.cache.ai/kernelcache-group`), with the hash of the leader's runtime, which workers read from their leader: Ray workers compile the leader's configuration. Workers serve nothing, so they capture and are checked once their leader is ready, and a leader's status change wakes its group (matched by `group-key`). Captures are owned by the LWS, which keeps no old revisions. Ray workers of groups of 3 or more are skipped: Ray orders the nodes after the leader's by random IDs, so their ranks change at each start. LWS creates the Pods, so the webhook also records its warnings for them as `KernelCacheSkipped` events on the LWS (a Pod has no UID when admitted), with the Pod as the related object, since the recorder counts events that share objects, reason and action as one series; a dry run records none.
- The cache path of a container that sets `HOME` and no `VLLM_CACHE_ROOT` is `.cache/vllm` in it (`homeCacheOf` in the Pod webhook), but only where the mount takes nothing from the runtime. The container runtime makes the missing parents of a mount as root, so a mount there locks a non-root user out of the rest of `.cache`, and the webhook sees neither the image's user nor its files. It follows for `runAsUser: 0`, next to another mount in `.cache`, and in an `emptyDir` at or above `.cache`, whose `.cache` the kubelet makes for a `subPath` mount of the linker. It never mounts an `emptyDir` at `.cache` itself, which would hide a model in the image, and never goes into a volume that outlives the Pod. Otherwise the path stays `/var/cache/vllm`, with a warning only where a volume of the container would hold it, since nobody looks for it in `HOME` elsewhere. A cache stays at the path in its `spec.artifact.cachePaths`. The captures that the controller made resolve the path anew for each Pod, so their `spec.cachePaths` can differ from the artifact's.
- A `KernelCache` that the controller captured (it has the node group selection annotation) carries `local.cache.ai/kernelcache-image-finalizer` while `kernelcache.registry.imagePolicy` is `delete`. On deletion the controller deletes its signature, then its image, by digest, unless another `KernelCache` or a capture without one yet has the same image, and only in the configured registry. It retries an unreachable or failing registry for ten minutes after the deletion and gives up at once on a refusal or without the registry's CA, with a Warning event and a log line, since a namespace that is being deleted takes no events and has lost its ConfigMaps. Meanwhile the Pod webhook and the node agents ignore the `KernelCache`. A complete capture without a `KernelCache` holds its image in the same way (`holdsImage`), and loses the finalizer once a `KernelCache` has the image. Both finalizers follow the policy also while the kernel cache is turned off or the workload is gone, since whoever goes back to an earlier release waits until they are gone.
- The webhook points the runtime's other caches (`runtimeCacheFolders`, such as the CUDA driver's, Triton's and SGLang's) into folders of the vLLM cache path, with variables that the container does not set (`kernelcache.PinCacheEnvironment`). It turns a cache that its library keeps off by default on (`CacheFolder.Set`) only where it also places it. It leaves SGLang's alone when the container turns its FA3 kernels off, and SGLang's own kernels when it may not compile them (`sglangSwitches`). Which caches it moves, and where (`kernelcache.RuntimeCacheFolders`), counts in `RuntimeEnvHash`, which comes from the Pod as admitted like the rest of the identity: a cache captured before a change of them lacks folders, and its revision captures again. Triton's is placed by `TRITON_CACHE_DIR`, not `TRITON_HOME`: while the former is unset, torch moves Triton's cache into the folder of a model that it compiles, but not when vLLM loads that model later, which then compiled its sampler's kernels at every start. Never set `FLASHINFER_CUBIN_DIR` (it replaces the image's cubins), `XDG_CACHE_HOME` (it brings in Hugging Face's downloads) or `HOME` (it hides them). The capture takes a cache path that holds any compiled file, known by how it starts (`kernelSignatures` in `kernelcache/mcv/pkg/cache/kernels.go`, and the same list in `capture-entrypoint.py` for the check), so a new library needs only a line in `runtimeCacheFolders`, or on a cluster an entry in the values (`kernelcache.runtimeCaches`, which `ResolveCacheFolders` puts together with them). An entry that cannot work is left out, with a `KernelCacheWarning`, so that it does not stop the kernel cache for the cluster. The chart refuses the same entries (`values.schema.json`, and `localmodelcache.runtimeCaches` in `_helpers.tpl`). The defaults stay in the code and out of the values, so that no upgrade with old values holds new ones back. Each release adds the caches that new vLLM and SGLang brought in: `hack/release-check/runtime-caches.py` finds them, and `runtime-caches.json` says why the others are left alone. The capture leaves out SGLang's data folders and model weights at any depth (`snapshot.LeftOut`), and stops copying past `kernelcache.captureSizeLimit` with `CacheTooLarge`.
- The linker links the files of a cache into the read-only image volume, and copies only what a runtime writes to in place: files up to 1 MiB, databases (`*.db*`), the index of the graphs that vLLM and SGLang compiled (`*_compile_cache.py`), and everything next to a `build.ninja`. FlashInfer runs ninja there at each start, on paths that it resolves, so a link would lead ninja into the image volume, where it fails with EROFS and stops vLLM. Ninja compiles again when a file's date is older than its inputs' or newer than the one that it recorded, so every copy from the runtime to the Pod keeps the dates to the nanosecond: `cache.KeepMetadata` in `mcv`, PAX headers in the layer (a plain tar header rounds to a second) and `cp --preserve=timestamps` in the linker. The manifest gets no dates, so that a push that is tried again makes the same layer. Programs stay executable, since Humming can keep the program that runs its compiler in its cache. When a new library fails only from the cache, run it under `strace` and look for `EROFS`.

## Commands

`make help` lists the targets you run directly, when to run each and what it rewrites or needs.

```
make test                       # full Go test suite (downloads envtest assets)
make precommit                  # formatting, linting, codegen, manifest sync
make deploy-helm                # install the charts from this checkout (needs cert-manager)
make airgapped-bundle           # build the air-gapped bundle (needs Docker, Helm and network)
```

To iterate, run a subset with `make test-focus`. It uses the envtest assets of `make test` but skips its `fmt`, `vet` and `manifests` steps, and it fails when no test or spec ran:

```
make test-focus PKG=./pkg/localmodelcache RUN='^TestGetStorageInitializerConfigs$'
make test-focus PKG=./pkg/controller/v1alpha1/localmodel FOCUS='own namespace'
```

`PKG` takes package patterns, `RUN` a `go test -run` regex and `FOCUS` a Ginkgo focus regex. With `FOCUS`, packages without a Ginkgo suite are skipped. A Ginkgo suite runs from one `Test*` function, so naming it in `RUN` skips the plain tests in the same package. After an API type change, run `make manifests` first: envtest loads the CRDs from `test/crds/`. envtest suites pass only through `make test` and `make test-focus`, which set up the assets, not through a plain `go test`.

The tests that run the kernel cache linker script need GNU `cp` and `find`, and `dash`, so they skip on macOS. Run them in Linux, for example:

```
GOOS=linux GOARCH=$(go env GOARCH) CGO_ENABLED=0 go test -c -o /tmp/kc/webhook.test ./pkg/webhook/admission/kernelcache
docker run --rm -v /tmp/kc:/t:ro debian:bookworm-slim /t/webhook.test -test.run Linker -test.v
```

## Testing

- Tests live next to the code they test, in the same package for controllers
- Prefer table-driven tests for pure logic. Use envtest for the wiring of the localmodel and localmodelnode controllers, and `fake.NewClientBuilder` for reconcilers, as the kernel cache ones do
- The fake client ignores RBAC and admission. After changing RBAC, also test on a cluster
- `pkg/testing` has the tests of the whole repository: names, charts, images and RBAC. Chart tests are skipped without Helm
- Python: `.github/workflows/python-test.yml` has the commands
- Check that a new test bites: break the code it covers on purpose and watch it fail, then restore the code
- Statuses and object metadata store times in whole seconds. Objects that a spec orders by creation time must be created in different seconds (same-second caches are peers), and a grace period in a spec must be at least two seconds
- Bound what a test writes and always pass `-timeout` to `go test`. A runaway test once wrote a 51 GB log and filled the disk
- Behaviour changes also run on real clusters before the PR: kind for plain Kubernetes and several nodes, OpenShift (OpenShift Local works) for SCCs, SELinux and the upgrade from the last release, and a cloud GPU VM for anything GPU-specific. envtest and the fake client have no kubelet, scheduler, garbage collector or admission plugins. Recipes are in `.claude/skills/localmodelcache-dev/references/`. For the kernel cache, the live test suite in `references/live-tests.md` lists the cases to run (Deployments with vLLM and SGLang, LeaderWorkerSets with and without Ray, tensor, pipeline and data parallel across nodes) and `scripts/live/` runs them

### envtest

envtest runs a real API server and etcd but NOT built-in controllers (Deployment, ReplicaSet, etc.) or garbage collection. Simulate the status updates they would perform with helper functions.

- Suites use Ginkgo/Gomega. Set them up with `pkgtest.NewEnvTest()` from `pkg/testing/`, not raw `envtest.Environment{}`. The returned `*pkgtest.Client` wraps the Kubernetes client, environment and cleanup
- Check `pkg/testing/` for existing Gomega matchers (`BeOwnedBy`, `BeControlledBy`, etc.) before writing new ones
- Each test creates its own namespace, and cleans up with `defer` or `DeferCleanup` immediately after creation
- Use `retry.RetryOnConflict` when updating resources the controller is also reconciling
- Use `Eventually`/`Consistently`, never `time.Sleep`

## Development Workflow

1. **Analyze** - understand the task, identify affected controllers/types, search for reusable patterns
2. **Test first** - write the test before implementation code
3. **Implement** - minimal, focused changes following existing project patterns
4. **Verify** - run selective tests, then `make precommit` before committing
5. **Document** - update `docs/` and the samples when behaviour or settings change

## Working with the maintainer

- **The maintainer merges every PR and publishes every release.** Never merge a PR, push to `master` or push a release tag unless asked to for that PR or release.
- **One change per PR, branched from an updated `origin/master`**: `git fetch && git switch -c <type>/<topic> origin/master`. Never base a PR on another PR's branch: PRs are merged by click, branches are not deleted, and stacked PRs have lost commits here. To work on several fixes at once, give each its own git worktree, and test them together on a throwaway merge branch that is never pushed.
- **Plan behaviour and API changes first.** Show the YAML users write and see, a table of cases (default, empty, edge cases, deletion, upgrade), the files to change and how you will verify it. Offer candidate names for a new field with a short snippet and let the maintainer pick. Name status values and reasons after their subject: `ModelDownloaded`, not `NodeDownloaded`. Prefer the most Kubernetes-native design.
- **Production context:** mostly vLLM (SGLang second), on air-gapped OpenShift, with KAI Scheduler placing GPU Pods. A Deployment's GPU or CPU type can change between Pods. Support vLLM first for engine features.
- **After a review,** list the findings numbered, with their severity, and ask which to fix. Fix exactly those. Never narrow a request silently: say what a limit forced you to leave out.
- **Secrets:** never print or commit a pull secret, a cluster password (`crc start` prints the kubeadmin password, so never save its output), cloud keys or tokens. Do not send the maintainer's personal details to outside services.
- **Paid cloud resources** (GPU VMs) need the maintainer's approval and budget, and so does any quota increase. Tag every resource, keep a cost ledger, delete everything at the end and check that the lists are empty.
- **Reports** are plain and short: what changed, what ran where (envtest, kind, OpenShift, which GPU and runtime version), and what was not tested. Back claims with an experiment, and write a "Correction:" line when something you said earlier was wrong.

## Pull requests and releases

Before you write a PR title or description, read `.github/PULL_REQUEST_TEMPLATE.md`. Its comments are the rules: follow them, then delete every one. `.github/PR_DESCRIPTION_EXAMPLES.md` shows the right size.

Sign off commits (`git commit -s`). Releases follow [docs/development.md](docs/development.md#release). Tag only a commit that is on `master`, and publish the draft only after every image of the chart can be pulled. The version PR updates `## Compatibility` in `README.md` for that release only, with the versions really tested.

CI:

- `PR Style Check` fails while the description has `<!--` or `-->`, and checks the title (`type(scope): lowercase subject`, at most 75 characters). After fixing them, edit the PR: a re-run reuses the old text.
- A workflow that fails to start does not show in `gh pr checks`. Look at `gh run list` too.
- Known flakes: the MCV image build when Ubuntu mirrors lag (`kernelcache/mcv/apt-retry.sh` retries), and `proxy.golang.org` dropping a module download. Re-run the failed jobs. CI tests each PR merged with `master`, so a fix on `master` helps open PRs after a re-run.
- `runtime-release-test.yml` runs on a GPU only while the repository variable `GPU_RUNNER_LABEL` names a self-hosted runner.

## Controller-Runtime Patterns

New code follows these. Some older code does not.

### Reconcile Loop

- Reconcile must be **idempotent** - same input run N times produces the same result
- Propagate `context.Context` via function arguments, avoid `context.Background()`
- Handle `NotFound` as success for deleted objects
- Use `Patch` with `MergeFrom` for updates to reduce conflicts
- Return errors for failures (controller-runtime handles backoff), also for conflicts: `logging.Quiet` logs those as information. Wrap `logging.ErrBeingDeleted` in the error for an object that is being deleted. Use `RequeueAfter` for delays and for work in progress that no watch reports
- Short-circuit when no-op - already-compliant objects should reconcile with no API calls

### Status and Conditions

- `spec` is user-owned (desired state), `status` is controller-owned (observed state) - never write both in a single API call. The specs of `LocalModelNode` and of captured kernel caches are controller-owned
- Use conditions with CamelCase types and positive polarity for new status: `Ready`, `Available`, etc. The kernel cache kinds also have a `state` or `phase` field
- Always include `observedGeneration` in conditions - without it, `Ready: True` may reflect a previous spec generation
- Change conditions through typed `Mark*` helpers, never on the slice. See `local_model_cache_lifecycle.go` as the reference pattern
- Guard status writes with deep-equal checks - skip when nothing changed to avoid watch churn and infinite reconcile loops
- `reason` is CamelCase and part of the API contract. `lastTransitionTime` updates only when `status` (True/False/Unknown) changes, not on reason/message changes
- For composite conditions, surface the first failing sub-condition's Reason/Message in the parent
- Remove conditions that no longer apply rather than leaving stale values

### Watches and Caching

- Use predicates to drop irrelevant events early
- Prefer `Owns()` and targeted watches over broad `Watches()`
- Avoid expensive list+filter patterns
- Use `APIReader` only when cache staleness causes real correctness issues
- Cached client has no read-your-write consistency - writes hit the API server but are not instantly visible in cache
