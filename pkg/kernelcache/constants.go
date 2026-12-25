/*
Copyright 2026 The KServe Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package kernelcache

const (
	// KernelCacheReasonImageNotFound says that the registry does not have the image of a KernelCache.
	KernelCacheReasonImageNotFound       = "ImageNotFound"
	KernelCacheCaptureReadyConditionType = "Ready"
	KernelCacheCaptureReasonProducerGone = "ProducerGone"
	// KernelCacheCaptureReasonFailed marks a capture that its capture container could not
	// complete, such as when its image could not be pulled or the registry did not take the
	// image.
	KernelCacheCaptureReasonFailed = "CaptureFailed"
	// KernelCacheCaptureReasonNoKernels marks a capture of a runtime that wrote no compiled kernels
	// to its cache path. It may not have compiled yet, such as when its probe passes too early.
	KernelCacheCaptureReasonNoKernels = "NoKernels"
	// KernelCacheCaptureReasonTooLarge marks a capture of a cache larger than
	// kernelcache.captureSizeLimit. Capturing it again would find as much.
	KernelCacheCaptureReasonTooLarge = "CacheTooLarge"
	// KernelCacheCaptureReasonRefused marks a capture whose capture container Kubernetes refused,
	// such as by a policy against ephemeral containers. It would refuse the capture container of
	// every Pod of the revision alike.
	KernelCacheCaptureReasonRefused = "CaptureRefused"
	// KernelCacheCaptureReasonProducerEvicted marks a capture whose Pod the kubelet evicted while it
	// ran. It needs disk space for copies of the cache, which count in the Pod's ephemeral storage,
	// so the next Pod that serves could be evicted for it as well.
	KernelCacheCaptureReasonProducerEvicted = "ProducerEvicted"

	RegistryInsecureEnv              = "MCV_REGISTRY_INSECURE"
	RuntimeResultSourcePodNameKey    = "sourcePodName"
	RuntimeResultSourcePodUIDKey     = "sourcePodUID"
	RuntimeResultCaptureSessionIDKey = "captureSessionID"
)

// CaptureCanRetry reports whether the next Pod of a revision captures again after the
// revision's capture failed for this reason. One that found no kernels pushed nothing, so trying
// again costs next to nothing, and only a Pod that captures gets the variables that move the
// runtime's caches into the cache path.
func CaptureCanRetry(reason string) bool {
	switch reason {
	case KernelCacheCaptureReasonProducerGone, KernelCacheCaptureReasonFailed, KernelCacheCaptureReasonNoKernels:
		return true
	}
	return false
}
