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

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	cacheidentity "github.com/talt5/localmodelcache/pkg/kernelcache/identity"
	"github.com/talt5/localmodelcache/pkg/kernelcache/workload"
)

// +kubebuilder:webhook:path=/mutate-kernelcache-pods,mutating=true,failurePolicy=ignore,groups="",resources=pods,verbs=create,versions=v1,name=kernelcache-pod-mutator.webhook.local.cache.ai,reinvocationPolicy=IfNeeded

// PodMutator is the KernelCache Pod webhook entry point.
type PodMutator struct {
	Client    client.Client
	Reader    client.Reader
	Clientset kubernetes.Interface
	Decoder   admission.Decoder
	// RegistryProbe, when set, leaves out a cache whose registry does not answer.
	RegistryProbe *RegistryProbe
	// Recorder, when set, records the warnings given to the Pods of a Deployment or a
	// LeaderWorkerSet as events on it: their controllers create those Pods, so the warnings of the
	// API server reach no one else.
	Recorder events.EventRecorder
}

var logger = logf.Log.WithName("kernelcache-pod-mutator")

func (m *PodMutator) Handle(ctx context.Context, req admission.Request) admission.Response {
	var admitted admittedPod
	response := m.handle(ctx, req, &admitted)
	m.recordWarnings(req, admitted, response.Warnings)
	return response
}

// admittedPod is what handle learns about a Pod: its name, and its workload once resolved.
type admittedPod struct {
	name     string
	workload *workload.Workload
}

// handle admits a Pod, and fills in admitted as it learns about it.
func (m *PodMutator) handle(ctx context.Context, req admission.Request, admitted *admittedPod) admission.Response {
	pod := &corev1.Pod{}
	if err := m.Decoder.Decode(req, pod); err != nil {
		logger.Error(err, "Failed to decode Pod")
		return admission.Errored(http.StatusBadRequest, err)
	}
	admitted.name = pod.Name

	// Pods opt in through their template with the kernelcache-supported annotation.
	supported, valid := parseAnnotationBool(pod.Annotations, constants.KernelCacheSupportedAnnotationKey)
	if !valid {
		return skipped(fmt.Errorf("%s must be true or false, got %q", constants.KernelCacheSupportedAnnotationKey, pod.Annotations[constants.KernelCacheSupportedAnnotationKey]))
	}
	if !supported {
		return admission.ValidationResponse(true, "")
	}
	logger.Info("Mutating Pod for KernelCache", "pod", pod.GenerateName, "namespace", req.Namespace)

	// Load kernelcache configuration
	pod.Namespace = req.Namespace
	// The identity of the Pod's caches comes from the Pod as it was admitted.
	asAdmitted := pod.DeepCopy()
	// The kernel cache only saves time, so problems with it never refuse the Pod.
	kernelCacheConfig, err := m.getKernelCacheConfig(ctx)
	if err != nil {
		logger.Error(err, "Failed to load kernelcache configuration")
		// The warning is also recorded on the workload, when there is one.
		admitted.workload, _ = workload.Resolve(ctx, m.reader(), pod)
		return skipped(err)
	}
	if !kernelCacheConfig.Enabled {
		return admission.ValidationResponse(true, "")
	}

	// Kernel caches are captured per revision of a workload, so the Pod must belong to a
	// Deployment or a LeaderWorkerSet. Record it on the Pod for the controllers that map Pods to
	// workloads, and record the Pod's place in its group, which selects caches of its own.
	resolved, err := workload.Resolve(ctx, m.reader(), pod)
	admitted.workload = resolved
	if err != nil {
		logger.Error(err, "Failed to resolve the Pod's workload")
		return skipped(err)
	}
	if resolved == nil {
		return skipped(errors.New("the Pod is not owned by a Deployment or a LeaderWorkerSet"))
	}
	runtime, err := runtimeContainerForPod(pod)
	if err != nil {
		return skipped(err)
	}
	if findContainerIndex(pod.Spec.InitContainers, kernelCacheLinkerName) >= 0 {
		// Another webhook changed the Pod, and the API server calls this one again.
		return admission.ValidationResponse(true, "")
	}
	group, err := groupRecord(pod, runtime, resolved, kernelCacheConfig.CacheFolders())
	if err != nil {
		return skipped(err)
	}
	workload.Record(pod, resolved.Name)
	if err := workload.RecordGroup(pod, group); err != nil {
		return skipped(err)
	}

	sidecarInjection := kernelCacheConfig.DefaultSidecarInjection
	if value := pod.Annotations[constants.KernelCacheSidecarInjectionAnnotationKey]; strings.TrimSpace(value) != "" {
		parsed, valid := parseAnnotationBool(pod.Annotations, constants.KernelCacheSidecarInjectionAnnotationKey)
		if !valid {
			return skipped(fmt.Errorf("%s must be true or false, got %q", constants.KernelCacheSidecarInjectionAnnotationKey, value))
		}
		sidecarInjection = parsed
	}
	// Both change the Pod only when they succeed.
	var warnings []string
	if modelURI := strings.TrimSpace(pod.Annotations[constants.KernelCacheModelURIAnnotationKey]); modelURI == "" || cacheidentity.ModelURIHash(modelURI) == "" {
		warnings = append(warnings, fmt.Sprintf("kernel cache skipped: the Pod needs a valid %s annotation, which names the model that its caches are kept for", constants.KernelCacheModelURIAnnotationKey))
	}
	if warning := offlineModelWarning(runtime); warning != "" {
		warnings = append(warnings, warning)
	}
	gpus, err := m.gpusOfPod(ctx, pod, runtime)
	if err != nil {
		// The linker still checks the GPU on the node.
		logger.Error(err, "Cannot tell which GPU models the Pod can land on", "pod", pod.GenerateName, "namespace", req.Namespace)
	}
	mounted, err := m.injectKernelCacheArtifact(ctx, pod, kernelCacheConfig, gpus)
	if err != nil {
		logger.Error(err, "Kernel cache mount skipped", "pod", pod.GenerateName, "namespace", req.Namespace)
		warnings = append(warnings, "kernel cache mount skipped: "+err.Error())
	}
	if err == nil && sidecarInjection {
		if problem := leaderReadinessProblem(resolved); problem != nil {
			warnings = append(warnings, "kernel cache capture skipped: "+problem.Error())
		} else if err := m.prepareCapture(ctx, pod, kernelCacheConfig, gpus, mounted, asAdmitted); err != nil {
			logger.Error(err, "Kernel cache capture skipped", "pod", pod.GenerateName, "namespace", req.Namespace)
			warnings = append(warnings, "kernel cache capture skipped: "+err.Error())
		}
	}
	if err := m.setLinkerUser(ctx, pod); err != nil {
		return skipped(err)
	}
	// The mounts replaced the Pod's containers.
	admittedIndex, index := findContainerIndex(asAdmitted.Spec.Containers, runtime.Name), findContainerIndex(pod.Spec.Containers, runtime.Name)
	if admittedIndex >= 0 && index >= 0 {
		if warning := envFromWarning(&asAdmitted.Spec.Containers[admittedIndex], &pod.Spec.Containers[index]); warning != "" {
			warnings = append(warnings, warning)
		}
	}
	logger.Info("KernelCache mutation completed", "pod", pod.Name, "namespace", req.Namespace)

	patchedPod, err := json.Marshal(pod)
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	return admission.PatchResponseFromRaw(req.Object.Raw, patchedPod).WithWarnings(warnings...)
}

// parseAnnotationBool reads a true or false annotation, in any case. A missing or empty one is
// false; valid is false for any other value.
func parseAnnotationBool(annotations map[string]string, key string) (value, valid bool) {
	switch strings.ToLower(strings.TrimSpace(annotations[key])) {
	case "true":
		return true, true
	case "false", "":
		return false, true
	default:
		return false, false
	}
}

// skipped admits a Pod unchanged and tells its creator why.
func skipped(reason error) admission.Response {
	return admission.Allowed("").WithWarnings("kernel cache skipped: " + reason.Error())
}

func (m *PodMutator) getKernelCacheConfig(ctx context.Context) (*kernelcacheconfig.KernelCacheConfig, error) {
	configMap, err := m.Clientset.CoreV1().ConfigMaps(constants.SystemNamespace).Get(ctx, constants.LocalModelConfigMapName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return kernelcacheconfig.NewKernelCacheConfig(configMap)
}

// reader returns the uncached reader for owner lookups, falling back to the client in tests.
func (m *PodMutator) reader() client.Reader {
	if m.Reader != nil {
		return m.Reader
	}
	return m.Client
}
