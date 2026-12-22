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

// Package jobs holds download-Job building blocks shared by the node-agent (per-node hostPath
// fan-out) and the manager (shared-PVC import) paths: download-container resolution and
// credential construction. Keeping these in one leaf package avoids duplicating the container
// and credential wiring across the two reconcilers.
package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	"github.com/talt5/localmodelcache/pkg/credentials"
	pkgtypes "github.com/talt5/localmodelcache/pkg/types"
	"github.com/talt5/localmodelcache/pkg/utils"
)

const (
	// DownloadContainerName is the name of the model download container.
	DownloadContainerName = "localmodelcache-download"
	// DefaultJobImage is used when no StorageInitializerConfig image is set.
	DefaultJobImage = "ghcr.io/talt5/localmodelcache-storage-initializer:latest"
)

// LabelValue returns the name of an object as a label value. A name can have 253 characters and a
// label value only 63, so a longer name is cut and gets a hash to keep it unique.
func LabelValue(name string) string {
	if len(name) <= validation.LabelValueMaxLength {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	hash := hex.EncodeToString(sum[:])[:16]
	return name[:validation.LabelValueMaxLength-len(hash)-1] + "-" + hash
}

// Download says how a download Job gets a model: the container, the URI that the container
// receives, and what the matching ClusterStorageContainer adds for that URI.
type Download struct {
	Container *corev1.Container
	// URI is the source URI with the target prefix in place of the matched prefix, and OCI
	// URIs in the oci:// form.
	URI string
	// Env is applied last, by ApplySettings.
	Env []corev1.EnvVar
	// ServiceAccountName gives the credentials when the cache names none.
	ServiceAccountName string
	// Spec identifies the settings that the matching ClusterStorageContainer gives, and is empty
	// when none matches. A download that failed with other settings is tried again.
	Spec string
}

// CredentialServiceAccount returns the service account whose credentials the Job gets: the cache's
// own, or else the one of the URI format.
func (d *Download) CredentialServiceAccount(cacheServiceAccount string) string {
	if cacheServiceAccount != "" {
		return cacheServiceAccount
	}
	return d.ServiceAccountName
}

// ResolveDownload returns how to download a source URI. It uses the first enabled
// ClusterStorageContainer, by name, with workload type LocalModelDownloadJob and a URI format
// that matches, and falls back to the StorageInitializerConfig container otherwise.
func ResolveDownload(ctx context.Context, cl client.Client, config *pkgtypes.StorageInitializerConfig, sourceModelUri string) (*Download, error) {
	download, err := downloadFromStorageContainers(ctx, cl, config, sourceModelUri)
	if err != nil {
		return nil, err
	}
	if download == nil {
		download = &Download{Container: ContainerFromConfig(config), URI: sourceModelUri}
	}
	if _, normalized, isOci := utils.ParseOciScheme(download.URI); isOci {
		download.URI = normalized
	}
	return download, nil
}

// ApplyEnv sets the variables on the container, replacing every variable of the same name.
func ApplyEnv(container *corev1.Container, env []corev1.EnvVar) {
	if len(env) == 0 {
		return
	}
	names := make(map[string]struct{}, len(env))
	for _, variable := range env {
		names[variable.Name] = struct{}{}
	}
	kept := make([]corev1.EnvVar, 0, len(container.Env)+len(env))
	for _, variable := range container.Env {
		if _, ok := names[variable.Name]; !ok {
			kept = append(kept, variable)
		}
	}
	kept = append(kept, env...)
	container.Env = kept
}

// ApplySettings gives a download container the settings that say how it may reach its source. The
// variables of the URI format come last, since they win.
func ApplySettings(config *pkgtypes.StorageInitializerConfig, download *Download, container *corev1.Container, volumes *[]corev1.Volume) {
	if config != nil {
		if _, _, isOci := utils.ParseOciScheme(download.URI); isOci && config.OciInsecureRegistry {
			credentials.SetOciInsecureRegistryEnv(container)
		}
		if len(config.AllowedPrivateHosts) > 0 {
			ApplyEnv(container, []corev1.EnvVar{{
				Name: constants.AllowedPrivateHostsEnvVarKey, Value: strings.Join(config.AllowedPrivateHosts, ","),
			}})
		}
	}
	credentials.MountCaBundle(config, container, volumes)
	ApplyEnv(container, download.Env)
}

// ContainerFromConfig returns the fallback download container built from the
// StorageInitializerConfig image and resources, or the default image when unset.
func ContainerFromConfig(config *pkgtypes.StorageInitializerConfig) *corev1.Container {
	image := DefaultJobImage
	if config != nil && config.Image != "" {
		image = config.Image
	}
	return &corev1.Container{
		Name:                     DownloadContainerName,
		Image:                    image,
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		Resources:                resourcesFromConfig(config),
	}
}

// resourcesFromConfig leaves out values that are unset or not valid quantities, so that a bad
// setting never stops downloads. GetStorageInitializerConfigs reports invalid values.
func resourcesFromConfig(config *pkgtypes.StorageInitializerConfig) corev1.ResourceRequirements {
	if config == nil {
		return corev1.ResourceRequirements{}
	}
	list := func(cpu, memory string) corev1.ResourceList {
		out := corev1.ResourceList{}
		for name, value := range map[corev1.ResourceName]string{corev1.ResourceCPU: cpu, corev1.ResourceMemory: memory} {
			if quantity, err := resource.ParseQuantity(value); err == nil {
				out[name] = quantity
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	return corev1.ResourceRequirements{
		Requests: list(config.CpuRequest, config.MemoryRequest),
		Limits:   list(config.CpuLimit, config.MemoryLimit),
	}
}

// downloadFromStorageContainers returns the download of the first enabled ClusterStorageContainer,
// by name, that supports the source URI for local-model downloads, or nil.
func downloadFromStorageContainers(ctx context.Context, cl client.Client, config *pkgtypes.StorageInitializerConfig, sourceModelUri string) (*Download, error) {
	storageContainers := &v1alpha1.ClusterStorageContainerList{}
	if err := cl.List(ctx, storageContainers); err != nil {
		return nil, err
	}
	slices.SortFunc(storageContainers.Items, func(a, b v1alpha1.ClusterStorageContainer) int {
		return strings.Compare(a.Name, b.Name)
	})
	for i := range storageContainers.Items {
		sc := &storageContainers.Items[i]
		if sc.IsDisabled() || sc.Spec.WorkloadType != v1alpha1.LocalModelDownloadJob {
			continue
		}
		format, matched, err := sc.Spec.MatchUri(sourceModelUri)
		if err != nil {
			// The API refuses an invalid regex, but one can predate that check or come through the
			// minimal CRDs. Skipping it keeps it from holding up every other download.
			logf.FromContext(ctx).Error(err, "Skipping URI formats with an invalid regex", "clusterStorageContainer", sc.Name)
		}
		if !matched {
			continue
		}
		container := sc.Spec.Container.DeepCopy()
		if container.Image == "" {
			configured := ContainerFromConfig(config)
			container.Image = configured.Image
			if container.Resources.Requests == nil && container.Resources.Limits == nil {
				container.Resources = configured.Resources
			}
		}
		return &Download{
			Container:          container,
			URI:                format.Resolve(sourceModelUri),
			Env:                format.Env,
			ServiceAccountName: format.ServiceAccountName,
			Spec:               storageContainerSpec(sc, format),
		}, nil
	}
	return nil, nil
}

// storageContainerSpec hashes what a ClusterStorageContainer sets for a URI: its container as
// written and the URI format that matched. Settings from the configuration are left out, so that an
// upgrade does not count as a change.
func storageContainerSpec(sc *v1alpha1.ClusterStorageContainer, format *v1alpha1.SupportedUriFormat) string {
	payload, err := json.Marshal(struct {
		Name      string                      `json:"name"`
		Container corev1.Container            `json:"container"`
		Format    v1alpha1.SupportedUriFormat `json:"format"`
	}{sc.Name, sc.Spec.Container, *format})
	if err != nil {
		// Cannot happen for these types. A constant never makes a download look changed.
		return "unknown"
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])[:16]
}

// InjectCredentials injects storage credentials into the download container, which has its arguments.
// Storage-spec credentials take precedence over service-account credentials, and the parameters of
// the storage spec apply to both. Secrets are resolved in the given namespace (the cache/Job
// namespace). It is a no-op when cb is nil.
func InjectCredentials(
	ctx context.Context,
	cb *credentials.CredentialBuilder,
	log logr.Logger,
	container *corev1.Container,
	volumes *[]corev1.Volume,
	serviceAccountName string,
	storage *v1alpha1.LocalModelStorageSpec,
	namespace string,
) error {
	if cb == nil {
		log.Info("CredentialBuilder not initialized, skipping credential injection")
		return nil
	}

	var params map[string]string
	if storage != nil && storage.Parameters != nil {
		params = maps.Clone(*storage.Parameters)
	}
	if storage != nil && storage.StorageKey != nil {
		log.Info("Injecting storage spec credentials", "storageKey", *storage.StorageKey)
		return cb.CreateStorageSpecSecretEnvs(ctx, namespace, *storage.StorageKey, params, container)
	}
	if len(params) > 0 && params["type"] == "" {
		// The download reads the parameters by type, which the Secret of a storage key can give.
		params["type"], _, _ = strings.Cut(container.Args[0], "://")
	}
	credentials.SetStorageParameters(container, params)

	if serviceAccountName == "" {
		serviceAccountName = "default"
	}
	log.Info("Injecting service account credentials", "serviceAccountName", serviceAccountName)
	return cb.CreateSecretVolumeAndEnv(ctx, namespace, serviceAccountName, container, volumes)
}
