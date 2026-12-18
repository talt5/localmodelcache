/*
Copyright 2026 The LocalModelCache Authors.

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

package kernelcachenode

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/kernelcache/cpumodel"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
)

// defaultCPUInfo is the cpuinfo of an agent that names none.
var defaultCPUInfo = cpumodel.CPUInfo

// cpuModels returns the models of the node's CPUs, which caches made without a GPU are for.
func (r *KernelCacheNodeReconciler) cpuModels() ([]string, error) {
	path := r.CPUInfo
	if path == "" {
		path = defaultCPUInfo
	}
	models, err := cpumodel.Detect(path)
	if errors.Is(err, fs.ErrNotExist) {
		// Without the file no cache made without a GPU loads on the node.
		return nil, nil
	}
	return models, err
}

func (r *KernelCacheNodeReconciler) gpuModels() ([]string, error) {
	root := r.DriverRoot
	if root == "" {
		root = gpumodel.DriverRoot
	}
	return gpumodel.Detect(root)
}

// gpuDriverMissing reports whether the node offers NVIDIA GPUs that the driver does not show yet.
// No event tells when it does.
func (r *KernelCacheNodeReconciler) gpuDriverMissing(ctx context.Context) (bool, error) {
	models, err := r.gpuModels()
	if err != nil || len(models) > 0 {
		return false, err
	}
	node := &corev1.Node{}
	if err := r.Get(ctx, client.ObjectKey{Name: r.NodeName}, node); err != nil {
		return false, client.IgnoreNotFound(fmt.Errorf("get Node %q: %w", r.NodeName, err))
	}
	// Capacity stays when the device plugin is not ready.
	for name, quantity := range node.Status.Capacity {
		if strings.HasPrefix(string(name), gpumodel.ResourcePrefix) && !quantity.IsZero() {
			return true, nil
		}
	}
	return false, nil
}
