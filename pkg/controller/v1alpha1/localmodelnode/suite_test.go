/*
Copyright 2024 The KServe Authors.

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

package localmodelnode

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	pkgtest "github.com/talt5/localmodelcache/pkg/testing"
	// +kubebuilder:scaffold:imports
)

// These tests use Ginkgo (BDD-style Go testing framework). Refer to
// http://onsi.github.io/ginkgo/ to learn more about Ginkgo.

var (
	cfg       *rest.Config
	k8sClient client.Client
	fsMock    *mockFileSystem
	// agentCache is what the node agent of the suite reads from.
	agentCache client.Reader
)

// deniedClaims holds the claims, as namespace/name, that the node agent of the suite may not read.
var deniedClaims sync.Map

// claimDenyingReader refuses to read the claims in deniedClaims, as for a node agent without the
// RBAC to read them.
type claimDenyingReader struct{ client.Reader }

func (r claimDenyingReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
		if _, denied := deniedClaims.Load(key.String()); denied {
			return apierrors.NewForbidden(corev1.Resource("persistentvolumeclaims"), key.Name, errors.New("denied by the spec"))
		}
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

// lagNodes makes the cached client of the node agent of the suite serve each LocalModelNode as it
// first read it while set, as a cache that has not caught up with the agent's own writes.
var (
	lagNodes atomic.Bool
	// lagged holds the LocalModelNodes that the cached client serves, by name.
	lagged sync.Map
)

// laggingClient serves LocalModelNodes from lagged while lagNodes is set.
type laggingClient struct{ client.Client }

func (c laggingClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	node, ok := obj.(*v1alpha1.LocalModelNode)
	if !ok || !lagNodes.Load() {
		return c.Client.Get(ctx, key, obj, opts...)
	}
	if old, seen := lagged.Load(key.Name); seen {
		old.(*v1alpha1.LocalModelNode).DeepCopyInto(node)
		return nil
	}
	if err := c.Client.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	lagged.Store(key.Name, node.DeepCopy())
	return nil
}

// diskMounted tells the node agent of the suite whether a disk is mounted for the models, for the specs
// whose settings require one.
var diskMounted atomic.Bool

func TestAPIs(t *testing.T) {
	RegisterFailHandler(Fail)

	RunSpecs(t, "v1alpha1 Controller Suite")
}

var _ = BeforeSuite(func(ctx SpecContext) {
	fsMock = newMockFileSystem()
	fsHelper = fsMock

	ctrlFunc := func(restCfg *rest.Config, mgr ctrl.Manager) error {
		clientset, err := kubernetes.NewForConfig(restCfg)
		if err != nil {
			return err
		}

		agentCache = mgr.GetClient()
		return (&LocalModelNodeReconciler{
			Client:    laggingClient{Client: mgr.GetClient()},
			APIReader: claimDenyingReader{Reader: mgr.GetAPIReader()},
			Clientset: clientset,
			Scheme:    mgr.GetScheme(),
			Log:       ctrl.Log.WithName("v1alpha1LocalModelAgent"),
			Recorder:  mgr.GetEventRecorder("localmodelcache-node-agent"),
			agent:     &agentSpec{hostPath: "/var/mnt/models", image: "node-agent"},
			readMounts: func() (string, error) {
				if diskMounted.Load() {
					return mountsOf("259:1 / /mnt/models rw - xfs /dev/nvme0n1p1 rw"), nil
				}
				return mountsOf("8:4 /ostree/deploy/rhcos/var/mnt/models /mnt/models rw - xfs /dev/sda4 rw"), nil
			},
		}).SetupWithManager(mgr)
	}

	envTest := pkgtest.NewEnvTest().
		WithControllers(ctrlFunc).
		// The suite manager/webhook must outlive BeforeSuite node context.
		Start(context.Background())

	cfg = envTest.Config
	k8sClient = envTest.Client

	// Creates namespace
	systemNamespaceObj := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: constants.SystemNamespace,
		},
	}
	jobsNamespaceObj := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "localmodelcache-jobs",
		},
	}
	Expect(k8sClient.Create(ctx, systemNamespaceObj)).Should(Succeed())
	Expect(k8sClient.Create(ctx, jobsNamespaceObj)).Should(Succeed())
})
