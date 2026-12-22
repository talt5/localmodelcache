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

package localmodelnode

import (
	"fmt"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	"github.com/talt5/localmodelcache/pkg/controller/v1alpha1/localmodel/jobs"
)

var _ = Describe("Download Jobs", func() {
	const (
		timeout   = time.Second * 10
		interval  = time.Millisecond * 100
		namespace = "localmodelcache-jobs"
	)

	var worker string
	var configMap *corev1.ConfigMap
	BeforeEach(func(ctx SpecContext) {
		fsMock.clear()
		worker = fmt.Sprintf("worker-%d", time.Now().UnixNano())
		configMap = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace},
			Data: map[string]string{
				"localModel": `{
					"jobNamespace": "localmodelcache-jobs",
					"reconcilationFrequencyInSecs": 1,
					"tolerations": [{"key": "nvidia.com/gpu", "operator": "Exists", "effect": "NoSchedule"}]
				}`,
				"storageInitializer": `{"image": "initializer", "cpuRequest": "1", "cpuLimit": "1", "memoryRequest": "1Gi", "memoryLimit": "1Gi"}`,
			},
		}
		Expect(k8sClient.Create(ctx, configMap)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { Expect(k8sClient.Delete(ctx, configMap)).To(Succeed()) })
		nodeName = worker
	})

	hold := func(ctx SpecContext, models ...v1alpha1.LocalModelInfo) *v1alpha1.LocalModelNode {
		GinkgoHelper()
		for i := range models {
			models[i].NodeGroup = "gpu"
		}
		localModelNode := &v1alpha1.LocalModelNode{
			ObjectMeta: metav1.ObjectMeta{Name: worker},
			Spec:       v1alpha1.LocalModelNodeSpec{LocalModels: models},
		}
		Expect(k8sClient.Create(ctx, localModelNode)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { Expect(k8sClient.Delete(ctx, localModelNode)).To(Succeed()) })
		return localModelNode
	}
	jobsOf := func(ctx SpecContext, model v1alpha1.LocalModelInfo) func() []batchv1.Job {
		return func() []batchv1.Job {
			list := &batchv1.JobList{}
			if err := k8sClient.List(ctx, list, client.InNamespace(namespace), client.MatchingLabels{"node": worker}); err != nil {
				return nil
			}
			found := []batchv1.Job{}
			for i := range list.Items {
				if isJobOf(&list.Items[i], &model) {
					found = append(found, list.Items[i])
				}
			}
			return found
		}
	}
	onlyJobOf := func(ctx SpecContext, model v1alpha1.LocalModelInfo) batchv1.Job {
		GinkgoHelper()
		Eventually(jobsOf(ctx, model), timeout, interval).Should(HaveLen(1))
		return jobsOf(ctx, model)()[0]
	}
	finish := func(ctx SpecContext, job batchv1.Job, succeeded bool) {
		GinkgoHelper()
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(&job), &job); err != nil {
				return err
			}
			if succeeded {
				job.Status.Succeeded = 1
				return k8sClient.Status().Update(ctx, &job)
			}
			now := metav1.Now()
			job.Status.StartTime = &now
			job.Status.Failed = 7
			for _, condition := range []batchv1.JobConditionType{batchv1.JobFailureTarget, batchv1.JobFailed} {
				job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{
					Type: condition, Status: corev1.ConditionTrue, LastTransitionTime: now,
				})
			}
			return k8sClient.Status().Update(ctx, &job)
		})).To(Succeed())
	}
	status := func(ctx SpecContext) func() map[string]v1alpha1.ModelStatus {
		return func() map[string]v1alpha1.ModelStatus {
			localModelNode := &v1alpha1.LocalModelNode{}
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: worker}, localModelNode); err != nil {
				return nil
			}
			return localModelNode.Status.ModelStatus
		}
	}
	addFolder := func(uri string) { fsMock.mockModel(&MockFileInfo{name: v1alpha1.GetStorageKey(uri, nil), isDir: true}) }

	It("Should restart a download Pod that writes nothing to its folder, and leave one that writes", func(ctx SpecContext) {
		configMap.Data["localModel"] = `{"jobNamespace": "localmodelcache-jobs", "reconcilationFrequencyInSecs": 1, "downloadStallTimeoutSeconds": 2}`
		Expect(k8sClient.Update(ctx, configMap)).To(Succeed())
		hung := v1alpha1.LocalModelInfo{ModelName: "hung", SourceModelUri: "hf://org/hung"}
		busy := v1alpha1.LocalModelInfo{ModelName: "busy", SourceModelUri: "hf://org/busy"}
		fsMock.setGrowing(busy.StorageKey(), true)
		hold(ctx, hung, busy)
		// Neither the Job controller nor the kubelet runs here: start the Pod of each Job by hand.
		run := func(job batchv1.Job) *corev1.Pod {
			GinkgoHelper()
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, GenerateName: job.Name + "-", Labels: map[string]string{batchv1.ControllerUidLabel: string(job.UID)}},
				Spec:       corev1.PodSpec{NodeName: worker, Containers: []corev1.Container{{Name: "download", Image: "initializer"}}},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			pod.Status.Phase = corev1.PodRunning
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(&job), &job); err != nil {
					return err
				}
				now := metav1.Now()
				job.Status.StartTime = &now
				job.Status.Active, job.Status.Ready = 1, ptr.To(int32(1))
				return k8sClient.Status().Update(ctx, &job)
			})).To(Succeed())
			return pod
		}
		deleting := func(pod *corev1.Pod) func() bool {
			return func() bool {
				current := &corev1.Pod{}
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), current)
				return apierrors.IsNotFound(err) || (err == nil && !current.DeletionTimestamp.IsZero())
			}
		}
		hungPod, busyPod := run(onlyJobOf(ctx, hung)), run(onlyJobOf(ctx, busy))

		Eventually(deleting(hungPod), timeout, interval).Should(BeTrue(), "its Job then starts another Pod")
		Consistently(deleting(busyPod), 3*time.Second, interval).Should(BeFalse(), "a download that writes goes on")
	})

	It("Should run on the node by name, with the tolerations of the node agent", func(ctx SpecContext) {
		group := &v1alpha1.LocalModelNodeGroup{
			ObjectMeta: metav1.ObjectMeta{Name: worker},
			Spec: v1alpha1.LocalModelNodeGroupSpec{
				StorageLimit: resource.MustParse("10Gi"),
				// The API server would refuse the Job for the second one.
				Tolerations: []corev1.Toleration{{Key: "team", Value: "ml"}, {Key: "slots", Operator: corev1.TolerationOpGt, Value: "4"}},
			},
		}
		Expect(k8sClient.Create(ctx, group)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { Expect(k8sClient.Delete(ctx, group)).To(Succeed()) })
		Eventually(func() error { return agentCache.Get(ctx, client.ObjectKeyFromObject(group), group) }, timeout, interval).Should(Succeed())
		model := v1alpha1.LocalModelInfo{ModelName: "model", SourceModelUri: "hf://org/placed"}
		hold(ctx, model)
		spec := onlyJobOf(ctx, model).Spec.Template.Spec
		Expect(spec.NodeSelector).To(BeEmpty(), "the hostname label can differ from the node name")
		Expect(spec.NodeName).To(BeEmpty(), "the scheduler has to bind the claim")
		Expect(spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms).To(Equal([]corev1.NodeSelectorTerm{{
			MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{worker}}},
		}}))
		Expect(spec.Tolerations).To(ConsistOf(
			corev1.Toleration{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
			corev1.Toleration{Key: "team", Value: "ml"},
		), "those of the settings and of the node groups")
	})

	It("Should give an alias its target URI, env and credentials", func(ctx SpecContext) {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name: worker + "-s5", Namespace: namespace,
				// Credentials set AWS_ENDPOINT_URL too: the URI format's env must win.
				Annotations: map[string]string{constants.APIGroupName + "/s3-endpoint": "credentials.example.com"},
			},
			StringData: map[string]string{"awsAccessKeyID": "id", "awsSecretAccessKey": "key"},
		}
		serviceAccount := &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{Name: worker + "-s5", Namespace: namespace},
			Secrets:    []corev1.ObjectReference{{Name: secret.Name}},
		}
		alias := &v1alpha1.ClusterStorageContainer{
			ObjectMeta: metav1.ObjectMeta{Name: worker},
			Spec: v1alpha1.StorageContainerSpec{
				SupportedUriFormats: []v1alpha1.SupportedUriFormat{{
					Prefix: "s5-cmd://", TargetPrefix: "s3://", ServiceAccountName: serviceAccount.Name,
					Env: []corev1.EnvVar{{Name: "AWS_ENDPOINT_URL", Value: "https://s5.internal"}, {Name: "awsAnonymousCredential", Value: "false"}},
				}},
				Container: corev1.Container{
					Name: "s5", Env: []corev1.EnvVar{{Name: "AWS_ENDPOINT_URL", Value: "https://replaced"}, {Name: "KEPT", Value: "1"}},
				},
				WorkloadType: v1alpha1.LocalModelDownloadJob,
			},
		}
		for _, object := range []client.Object{secret, serviceAccount, alias} {
			Expect(k8sClient.Create(ctx, object)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) { Expect(k8sClient.Delete(ctx, object)).To(Succeed()) })
		}

		model := v1alpha1.LocalModelInfo{ModelName: "alias", SourceModelUri: "s5-cmd://bucket/model"}
		plain := v1alpha1.LocalModelInfo{ModelName: "plain", SourceModelUri: "s3://bucket/model"}
		hold(ctx, model, plain)
		container := onlyJobOf(ctx, model).Spec.Template.Spec.Containers[0]
		Expect(container.Image).To(Equal("initializer"), "an empty image is the configured one")
		Expect(container.Resources.Limits).To(HaveKey(corev1.ResourceMemory))
		Expect(container.Args).To(Equal([]string{"s3://bucket/model", MountPath}))
		Expect(container.VolumeMounts[0].SubPath).To(Equal(".partial/"+v1alpha1.GetStorageKey(model.SourceModelUri, nil)),
			"the folder is keyed by the URI of the cache")
		env := map[string]corev1.EnvVar{}
		for _, variable := range container.Env {
			Expect(env).NotTo(HaveKey(variable.Name), "variables are set once")
			env[variable.Name] = variable
		}
		Expect(env).To(HaveKeyWithValue("AWS_ENDPOINT_URL", corev1.EnvVar{Name: "AWS_ENDPOINT_URL", Value: "https://s5.internal"}))
		Expect(env).To(HaveKeyWithValue("KEPT", corev1.EnvVar{Name: "KEPT", Value: "1"}))
		Expect(env).To(HaveKey("AWS_SECRET_ACCESS_KEY"))
		Expect(env["AWS_SECRET_ACCESS_KEY"].ValueFrom.SecretKeyRef.Name).To(Equal(secret.Name))

		other := onlyJobOf(ctx, plain).Spec.Template.Spec.Containers[0]
		Expect(other.Args).To(Equal([]string{"s3://bucket/model", MountPath}))
		Expect(other.Env).To(BeEmpty(), "other URIs get nothing from the alias")
	})

	It("Should refuse URI formats that are not one prefix or one regex", func(ctx SpecContext) {
		for message, format := range map[string]v1alpha1.SupportedUriFormat{
			"set exactly one of prefix and regex": {Prefix: "a://", Regex: "^b://"},
			"targetPrefix needs prefix":           {Regex: "^b://", TargetPrefix: "s3://"},
			"missing closing )":                   {Regex: "^b://(unclosed"},
		} {
			invalid := &v1alpha1.ClusterStorageContainer{
				ObjectMeta: metav1.ObjectMeta{Name: worker},
				Spec: v1alpha1.StorageContainerSpec{
					SupportedUriFormats: []v1alpha1.SupportedUriFormat{format},
					Container:           corev1.Container{Name: "c"},
					WorkloadType:        v1alpha1.LocalModelDownloadJob,
				},
			}
			Expect(k8sClient.Create(ctx, invalid)).To(MatchError(ContainSubstring(message)))
		}
	})

	It("Should make a ClusterStorageContainer without a workload type download models", func(ctx SpecContext) {
		storageContainer := &v1alpha1.ClusterStorageContainer{
			ObjectMeta: metav1.ObjectMeta{Name: worker},
			Spec: v1alpha1.StorageContainerSpec{
				SupportedUriFormats: []v1alpha1.SupportedUriFormat{{Prefix: "plain://"}},
				Container:           corev1.Container{Name: "c", Image: "plain"},
			},
		}
		Expect(k8sClient.Create(ctx, storageContainer)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { Expect(k8sClient.Delete(ctx, storageContainer)).To(Succeed()) })
		Expect(storageContainer.Spec.WorkloadType).To(Equal(v1alpha1.LocalModelDownloadJob))

		model := v1alpha1.LocalModelInfo{ModelName: "plain", SourceModelUri: "plain://model"}
		hold(ctx, model)
		Expect(onlyJobOf(ctx, model).Spec.Template.Spec.Containers[0].Image).To(Equal("plain"))
	})

	It("Should run downloads as the node agent's user", func(ctx SpecContext) {
		if downloadUser == nil {
			Skip("the tests run as root, whose downloads run as their image says")
		}
		model := v1alpha1.LocalModelInfo{ModelName: "model", SourceModelUri: "hf://org/user"}
		hold(ctx, model)
		Expect(onlyJobOf(ctx, model).Spec.Template.Spec.SecurityContext.RunAsUser).To(Equal(downloadUser))
	})

	Context("when a ClusterStorageContainer is created or changed after a download started", func() {
		alias := func(env string) *v1alpha1.ClusterStorageContainer {
			return &v1alpha1.ClusterStorageContainer{
				ObjectMeta: metav1.ObjectMeta{Name: worker},
				Spec: v1alpha1.StorageContainerSpec{
					SupportedUriFormats: []v1alpha1.SupportedUriFormat{{
						Prefix: "fix://", TargetPrefix: "s3://", Env: []corev1.EnvVar{{Name: "ENDPOINT", Value: env}},
					}},
					Container:    corev1.Container{Name: "c"},
					WorkloadType: v1alpha1.LocalModelDownloadJob,
				},
			}
		}
		create := func(ctx SpecContext, storageContainer *v1alpha1.ClusterStorageContainer) {
			GinkgoHelper()
			Expect(k8sClient.Create(ctx, storageContainer)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, storageContainer))).To(Succeed())
			})
		}
		change := func(ctx SpecContext, env string) {
			GinkgoHelper()
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				storageContainer := &v1alpha1.ClusterStorageContainer{}
				if err := k8sClient.Get(ctx, client.ObjectKey{Name: worker}, storageContainer); err != nil {
					return err
				}
				storageContainer.Spec.SupportedUriFormats[0].Env[0].Value = env
				return k8sClient.Update(ctx, storageContainer)
			})).To(Succeed())
		}
		// newJob returns the Job of the model that is not one of the known ones. Creation times have
		// a resolution of one second, too coarse to tell a replacement from the Job it replaces.
		newJob := func(ctx SpecContext, model v1alpha1.LocalModelInfo, known ...batchv1.Job) func() batchv1.Job {
			return func() batchv1.Job {
				for _, job := range jobsOf(ctx, model)() {
					if !slices.ContainsFunc(known, func(k batchv1.Job) bool { return k.Name == job.Name }) {
						return job
					}
				}
				return batchv1.Job{}
			}
		}
		endpoint := func(job batchv1.Job) string {
			if len(job.Spec.Template.Spec.Containers) == 0 {
				return ""
			}
			for _, variable := range job.Spec.Template.Spec.Containers[0].Env {
				if variable.Name == "ENDPOINT" {
					return variable.Value
				}
			}
			return ""
		}
		model := v1alpha1.LocalModelInfo{ModelName: "model", SourceModelUri: "fix://bucket/model"}

		It("Should try a failed download again with the new settings", func(ctx SpecContext) {
			hold(ctx, model)
			first := onlyJobOf(ctx, model)
			Expect(first.Spec.Template.Spec.Containers[0].Args[0]).To(Equal("fix://bucket/model"))
			finish(ctx, first, false)
			Eventually(status(ctx), timeout, interval).Should(HaveKeyWithValue("model", v1alpha1.ModelDownloadError))

			create(ctx, alias("http://one"))
			Eventually(jobsOf(ctx, model), timeout, interval).Should(HaveLen(2))
			second := newJob(ctx, model, first)()
			Expect(second.Spec.Template.Spec.Containers[0].Args[0]).To(Equal("s3://bucket/model"))
			Expect(endpoint(second)).To(Equal("http://one"))
			Eventually(status(ctx), timeout, interval).Should(HaveKeyWithValue("model", v1alpha1.ModelDownloadPending))

			finish(ctx, second, false)
			Eventually(status(ctx), timeout, interval).Should(HaveKeyWithValue("model", v1alpha1.ModelDownloadError))
			Consistently(jobsOf(ctx, model), "3s", interval).Should(HaveLen(2), "a failure with the current settings is not retried")

			change(ctx, "http://two")
			Eventually(jobsOf(ctx, model), timeout, interval).Should(HaveLen(3))
			Expect(endpoint(newJob(ctx, model, first, second)())).To(Equal("http://two"))
		})

		It("Should notice a ClusterStorageContainer at once", func(ctx SpecContext) {
			// Only a watch on ClusterStorageContainers can start the new download in time.
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(configMap), configMap); err != nil {
					return err
				}
				configMap.Data["localModel"] = `{"jobNamespace": "localmodelcache-jobs", "reconcilationFrequencyInSecs": 3600}`
				return k8sClient.Update(ctx, configMap)
			})).To(Succeed())
			hold(ctx, model)
			first := onlyJobOf(ctx, model)
			finish(ctx, first, false)
			Eventually(status(ctx), timeout, interval).Should(HaveKeyWithValue("model", v1alpha1.ModelDownloadError))

			create(ctx, alias("http://one"))
			Eventually(jobsOf(ctx, model), timeout, interval).Should(HaveLen(2))
		})

		It("Should replace a download that has not started, after its Pod is gone", func(ctx SpecContext) {
			create(ctx, alias("http://one"))
			hold(ctx, model)
			first := onlyJobOf(ctx, model)

			change(ctx, "http://two")
			Eventually(func() bool {
				job := &batchv1.Job{}
				return k8sClient.Get(ctx, client.ObjectKeyFromObject(&first), job) == nil && !job.DeletionTimestamp.IsZero()
			}, timeout, interval).Should(BeTrue(), "deleted in the foreground")
			Consistently(jobsOf(ctx, model), "2s", interval).Should(HaveLen(1), "no second Job while the first is being deleted")

			// envtest has no garbage collector to finish the foreground deletion.
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				job := &batchv1.Job{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(&first), job); err != nil {
					return err
				}
				job.Finalizers = nil
				return k8sClient.Update(ctx, job)
			})).To(Succeed())
			Eventually(func() string { return endpoint(newJob(ctx, model, first)()) }, timeout, interval).Should(Equal("http://two"))
			Expect(jobsOf(ctx, model)()).To(HaveLen(1))
		})

		It("Should let a running download finish with its settings", func(ctx SpecContext) {
			create(ctx, alias("http://one"))
			hold(ctx, model)
			first := onlyJobOf(ctx, model)
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(&first), &first); err != nil {
					return err
				}
				now := metav1.Now()
				first.Status.StartTime = &now
				first.Status.Active = 1
				first.Status.Ready = ptr.To(int32(1))
				return k8sClient.Status().Update(ctx, &first)
			})).To(Succeed())

			change(ctx, "http://two")
			Consistently(func() []batchv1.Job { return jobsOf(ctx, model)() }, "3s", interval).Should(
				ConsistOf(HaveField("ObjectMeta.Name", first.Name)))
		})
	})

	It("Should download the other models when one cannot be downloaded", func(ctx SpecContext) {
		// The API server rejects every Job with this container.
		invalid := &v1alpha1.ClusterStorageContainer{
			ObjectMeta: metav1.ObjectMeta{Name: worker},
			Spec: v1alpha1.StorageContainerSpec{
				SupportedUriFormats: []v1alpha1.SupportedUriFormat{{Prefix: "broken://"}},
				Container:           corev1.Container{Name: "Not_A_Name", Image: "image"},
				WorkloadType:        v1alpha1.LocalModelDownloadJob,
			},
		}
		Expect(k8sClient.Create(ctx, invalid)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { Expect(k8sClient.Delete(ctx, invalid)).To(Succeed()) })

		broken := v1alpha1.LocalModelInfo{ModelName: "broken", SourceModelUri: "broken://model"}
		long := v1alpha1.LocalModelInfo{ModelName: strings.Repeat("long-name.", 20) + "end", SourceModelUri: "hf://org/long"}
		good := v1alpha1.LocalModelInfo{ModelName: "good", SourceModelUri: "hf://org/good"}
		hold(ctx, broken, long, good)

		onlyJobOf(ctx, good)
		Expect(onlyJobOf(ctx, long).Labels).To(HaveKeyWithValue("model", jobs.LabelValue(long.ModelName)))
		Eventually(status(ctx), timeout, interval).Should(Equal(map[string]v1alpha1.ModelStatus{
			"broken":       v1alpha1.ModelDownloadError,
			long.ModelName: v1alpha1.ModelDownloadPending,
			"good":         v1alpha1.ModelDownloadPending,
		}))
		Expect(jobsOf(ctx, broken)()).To(BeEmpty())
	})

	It("Should let another cache of the URI try after a failure", func(ctx SpecContext) {
		const uri = "hf://org/shared"
		first := v1alpha1.LocalModelInfo{ModelName: "first", SourceModelUri: uri}
		second := v1alpha1.LocalModelInfo{ModelName: "second", Namespace: "team", SourceModelUri: uri}
		third := v1alpha1.LocalModelInfo{ModelName: "third", Namespace: "team", SourceModelUri: uri}
		hold(ctx, first, second, third)
		job := onlyJobOf(ctx, first)
		Consistently(jobsOf(ctx, second), time.Second, interval).Should(BeEmpty(), "one download at a time writes to the folder")

		finish(ctx, job, false)
		job = onlyJobOf(ctx, second)
		Expect(jobsOf(ctx, third)()).To(BeEmpty())
		addFolder(uri)
		finish(ctx, job, true)
		Eventually(status(ctx), timeout, interval).Should(Equal(map[string]v1alpha1.ModelStatus{
			"first": v1alpha1.ModelDownloaded, "team/second": v1alpha1.ModelDownloaded, "team/third": v1alpha1.ModelDownloaded,
		}))
		Consistently(jobsOf(ctx, third), time.Second, interval).Should(BeEmpty())
	})

	It("Should keep the same URI on two servers apart", func(ctx SpecContext) {
		const uri = "s3://bucket/model"
		model := func(name, endpoint string) v1alpha1.LocalModelInfo {
			return v1alpha1.LocalModelInfo{ModelName: name, SourceModelUri: uri, Storage: &v1alpha1.LocalModelStorageSpec{
				Parameters: &map[string]string{"endpoint_url": endpoint},
			}}
		}
		plain := v1alpha1.LocalModelInfo{ModelName: "plain", SourceModelUri: uri}
		first, second := model("first", "https://a"), model("second", "https://b")
		hold(ctx, plain, first, second)
		folders := map[string]bool{}
		for _, model := range []v1alpha1.LocalModelInfo{plain, first, second} {
			job := onlyJobOf(ctx, model)
			folders[job.Spec.Template.Spec.Containers[0].VolumeMounts[0].SubPath] = true
		}
		Expect(folders).To(HaveLen(3))

		fsMock.mockModel(&MockFileInfo{name: plain.StorageKey(), isDir: true})
		finish(ctx, onlyJobOf(ctx, plain), true)
		Eventually(status(ctx), timeout, interval).Should(Equal(map[string]v1alpha1.ModelStatus{
			"plain": v1alpha1.ModelDownloaded, "first": v1alpha1.ModelDownloadPending, "second": v1alpha1.ModelDownloadPending,
		}))
	})

	It("Should keep caches of the same name apart", func(ctx SpecContext) {
		cluster := v1alpha1.LocalModelInfo{ModelName: "model", SourceModelUri: "hf://org/cluster"}
		namespaced := v1alpha1.LocalModelInfo{ModelName: "model", Namespace: "team", SourceModelUri: "hf://org/namespaced"}
		hold(ctx, cluster, namespaced)
		onlyJobOf(ctx, cluster)
		addFolder(namespaced.SourceModelUri)
		finish(ctx, onlyJobOf(ctx, namespaced), true)
		Eventually(status(ctx), timeout, interval).Should(Equal(map[string]v1alpha1.ModelStatus{
			"model": v1alpha1.ModelDownloadPending, "team/model": v1alpha1.ModelDownloaded,
		}))
	})

	It("Should report an error while a downloaded model keeps disappearing", func(ctx SpecContext) {
		model := v1alpha1.LocalModelInfo{ModelName: "model", SourceModelUri: "hf://org/lost"}
		hold(ctx, model)
		finish(ctx, onlyJobOf(ctx, model), true)
		Eventually(status(ctx), timeout, interval).Should(HaveKeyWithValue("model", v1alpha1.ModelDownloaded))

		fsMock.clear()
		Eventually(jobsOf(ctx, model), timeout, interval).Should(HaveLen(2), "it should download again")
		for _, job := range jobsOf(ctx, model)() {
			if job.Status.Succeeded == 0 {
				finish(ctx, job, true)
			}
		}
		Eventually(status(ctx), timeout, interval).Should(HaveKeyWithValue("model", v1alpha1.ModelDownloaded))

		fsMock.clear()
		Eventually(status(ctx), timeout, interval).Should(HaveKeyWithValue("model", v1alpha1.ModelDownloadError))
		Consistently(jobsOf(ctx, model), time.Second, interval).Should(HaveLen(2))
	})

	It("Should delete the Job of a cache whose source URI changed", func(ctx SpecContext) {
		before := v1alpha1.LocalModelInfo{ModelName: "model", SourceModelUri: "hf://org/before"}
		after := v1alpha1.LocalModelInfo{ModelName: "model", SourceModelUri: "hf://org/after", NodeGroup: "gpu"}
		localModelNode := hold(ctx, before)
		finish(ctx, onlyJobOf(ctx, before), true)
		Eventually(status(ctx), timeout, interval).Should(HaveKeyWithValue("model", v1alpha1.ModelDownloaded))

		// A cache that was deleted and created again with another URI.
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(localModelNode), localModelNode); err != nil {
				return err
			}
			localModelNode.Spec.LocalModels = []v1alpha1.LocalModelInfo{after}
			return k8sClient.Update(ctx, localModelNode)
		})).To(Succeed())
		onlyJobOf(ctx, after)
		Eventually(jobsOf(ctx, before), timeout, interval).Should(BeEmpty())
		Eventually(status(ctx), timeout, interval).Should(HaveKeyWithValue("model", v1alpha1.ModelDownloadPending))
	})

	It("Should use changed credential settings without a restart", func(ctx SpecContext) {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: worker, Namespace: namespace},
			StringData: map[string]string{"awsAccessKeyID": "id", "awsSecretAccessKey": "key"},
		}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { Expect(k8sClient.Delete(ctx, secret)).To(Succeed()) })
		serviceAccount := &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{Name: worker, Namespace: namespace},
			Secrets:    []corev1.ObjectReference{{Name: secret.Name}},
		}
		Expect(k8sClient.Create(ctx, serviceAccount)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { Expect(k8sClient.Delete(ctx, serviceAccount)).To(Succeed()) })
		setEndpoint := func(endpoint string) {
			GinkgoHelper()
			configMap.Data["credentials"] = fmt.Sprintf(`{"s3": {"s3Endpoint": %q}}`, endpoint)
			Expect(k8sClient.Update(ctx, configMap)).To(Succeed())
		}
		endpoints := func(job batchv1.Job) []string {
			var values []string
			for _, env := range job.Spec.Template.Spec.Containers[0].Env {
				if env.Name == "S3_ENDPOINT" {
					values = append(values, env.Value)
				}
			}
			return values
		}

		setEndpoint("first.example.com")
		first := v1alpha1.LocalModelInfo{ModelName: "first", SourceModelUri: "s3://bucket/first", ServiceAccountName: worker, NodeGroup: "gpu"}
		localModelNode := hold(ctx, first)
		Expect(endpoints(onlyJobOf(ctx, first))).To(Equal([]string{"first.example.com"}))

		setEndpoint("second.example.com")
		second := v1alpha1.LocalModelInfo{ModelName: "second", SourceModelUri: "s3://bucket/second", ServiceAccountName: worker, NodeGroup: "gpu"}
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(localModelNode), localModelNode); err != nil {
				return err
			}
			localModelNode.Spec.LocalModels = []v1alpha1.LocalModelInfo{first, second}
			return k8sClient.Update(ctx, localModelNode)
		})).To(Succeed())
		Expect(endpoints(onlyJobOf(ctx, second))).To(Equal([]string{"second.example.com"}))
	})
})
