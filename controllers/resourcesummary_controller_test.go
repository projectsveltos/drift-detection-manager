/*
Copyright 2026. projectsveltos.io. All rights reserved.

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

package controllers_test

import (
	"context"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2/textlogger"

	"github.com/projectsveltos/drift-detection-manager/controllers"
	driftdetection "github.com/projectsveltos/drift-detection-manager/pkg/drift-detection"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
)

const (
	evaluateTimeout = int64(120 * 60) // high as we never want to see it
	serviceKind     = "Service"
)

var _ = Describe("ResourceSummary Reconciler", func() {
	var resource corev1.Namespace
	var resourceRef corev1.ObjectReference
	var watcherCtx context.Context
	var watcherCancel context.CancelFunc

	BeforeEach(func() {
		resource = corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}

		Expect(addTypeInformationToObject(scheme, &resource)).To(Succeed())

		resourceRef = corev1.ObjectReference{
			Name:       resource.Name,
			Kind:       resource.Kind,
			APIVersion: resource.APIVersion,
		}

		watcherCtx, watcherCancel = context.WithCancel(ctx)
	})

	AfterEach(func() {
		watcherCancel()
	})

	It("getResources returns resources", func() {
		resourceSummary := getResourceSummary(&resourceRef, nil, nil)

		reconciler := &controllers.ResourceSummaryReconciler{
			Config:                      testEnv.Config,
			RemoteRestConfig:            testEnv.Config,
			Client:                      testEnv.Client,
			Scheme:                      scheme,
			Mux:                         sync.RWMutex{},
			ResourceSummaryMap:          make(map[corev1.ObjectReference]*libsveltosset.Set),
			HelmResourceSummaryMap:      make(map[corev1.ObjectReference]*libsveltosset.Set),
			KustomizeResourceSummaryMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
		}

		resources := controllers.GetResources(reconciler, resourceSummary)
		Expect(len(resources)).To(Equal(1))

		kustomizeResources := controllers.GetKustomizeResources(reconciler, resourceSummary)
		Expect(len(kustomizeResources)).To(Equal(0))

		helmResources, helmChartRefs, err := controllers.GetHelmResources(reconciler, ctx, resourceSummary)
		Expect(err).To(BeNil())
		Expect(len(helmResources)).To(Equal(0))
		Expect(len(helmChartRefs)).To(Equal(0))
	})

	It("getResources returns all (kustomize, helm and resource) resources", func() {
		resourceRef1 := corev1.ObjectReference{
			Name:       resource.Name,
			Kind:       resource.Kind,
			APIVersion: resource.APIVersion,
		}
		resourceRef2 := corev1.ObjectReference{
			Name:       resource.Name,
			Kind:       resource.Kind,
			APIVersion: resource.APIVersion,
		}
		resourceRef3 := corev1.ObjectReference{
			Name:       resource.Name,
			Kind:       resource.Kind,
			APIVersion: resource.APIVersion,
		}
		resourceSummary := getResourceSummary(&resourceRef1, &resourceRef2, &resourceRef3)

		reconciler := &controllers.ResourceSummaryReconciler{
			Config:                      testEnv.Config,
			RemoteRestConfig:            testEnv.Config,
			Client:                      testEnv.Client,
			Scheme:                      scheme,
			Mux:                         sync.RWMutex{},
			ResourceSummaryMap:          make(map[corev1.ObjectReference]*libsveltosset.Set),
			HelmResourceSummaryMap:      make(map[corev1.ObjectReference]*libsveltosset.Set),
			KustomizeResourceSummaryMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
		}

		resources := controllers.GetResources(reconciler, resourceSummary)
		Expect(len(resources)).To(Equal(1))

		kustomizeResources := controllers.GetKustomizeResources(reconciler, resourceSummary)
		Expect(len(kustomizeResources)).To(Equal(1))

		helmResources, helmChartRefs, err := controllers.GetHelmResources(reconciler, ctx, resourceSummary)
		Expect(err).To(BeNil())
		Expect(len(helmResources)).To(Equal(1))
		Expect(len(helmChartRefs)).To(Equal(1))
		Expect(helmChartRefs[0]).ToNot(BeNil())
		Expect(helmChartRefs[0].ChartName).To(Equal(resourceSummary.Spec.ChartResources[0].ChartName))
		Expect(helmChartRefs[0].ReleaseName).To(Equal(resourceSummary.Spec.ChartResources[0].ReleaseName))
		Expect(helmChartRefs[0].ReleaseNamespace).To(Equal(resourceSummary.Spec.ChartResources[0].ReleaseNamespace))
	})

	It("getHelmResources returns resources", func() {
		resourceSummary := getResourceSummary(nil, nil, &resourceRef)

		reconciler := &controllers.ResourceSummaryReconciler{
			Config:                      testEnv.Config,
			RemoteRestConfig:            testEnv.Config,
			Client:                      testEnv.Client,
			Scheme:                      scheme,
			Mux:                         sync.RWMutex{},
			ResourceSummaryMap:          make(map[corev1.ObjectReference]*libsveltosset.Set),
			HelmResourceSummaryMap:      make(map[corev1.ObjectReference]*libsveltosset.Set),
			KustomizeResourceSummaryMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
		}

		resources := controllers.GetResources(reconciler, resourceSummary)
		Expect(len(resources)).To(Equal(0))
		kustomizeResources := controllers.GetKustomizeResources(reconciler, resourceSummary)
		Expect(len(kustomizeResources)).To(Equal(0))
		helmResources, helmChartRefs, err := controllers.GetHelmResources(reconciler, ctx, resourceSummary)
		Expect(err).To(BeNil())
		Expect(len(helmResources)).To(Equal(1))
		Expect(len(helmChartRefs)).To(Equal(1))
		Expect(helmChartRefs[0]).ToNot(BeNil())
		Expect(helmChartRefs[0].ChartName).To(Equal(resourceSummary.Spec.ChartResources[0].ChartName))
	})

	It("updateMaps updates internal maps/cleanMaps removes ResourceSummary from internal data structures", func() {
		Expect(testEnv.Create(watcherCtx, &resource)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, &resource)).To(Succeed())
		Expect(addTypeInformationToObject(scheme, &resource)).To(Succeed())

		resourceRef := corev1.ObjectReference{
			Name:       resource.Name,
			Kind:       resource.Kind,
			APIVersion: resource.APIVersion,
		}
		resourceSummary := getResourceSummary(&resourceRef, nil, nil)

		reconciler := &controllers.ResourceSummaryReconciler{
			Client:                      testEnv.Client,
			Scheme:                      scheme,
			Mux:                         sync.RWMutex{},
			ResourceSummaryMap:          make(map[corev1.ObjectReference]*libsveltosset.Set),
			HelmResourceSummaryMap:      make(map[corev1.ObjectReference]*libsveltosset.Set),
			KustomizeResourceSummaryMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
		}

		logger := textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1)))

		// Manager initialization is done within SetupManager. So test calls it directly here.
		Expect(driftdetection.InitializeManager(watcherCtx, logger, testEnv.Config, testEnv.Config, testEnv.Client,
			scheme, randomString(), randomString(), randomString(), randomString(), libsveltosv1beta1.ClusterTypeCapi,
			evaluateTimeout, false, false, nil, nil)).To(Succeed())

		Expect(controllers.UpdateMapsAndResourceSummaryStatus(reconciler, ctx, resourceSummary, logger)).To(Succeed())

		resourceSummaryRef := getObjRefFromResourceSummary(resourceSummary)

		watchedResources := reconciler.ResourceSummaryMap[*resourceSummaryRef]
		Expect(watchedResources.Len()).To(Equal(1))
		watchedResources = reconciler.KustomizeResourceSummaryMap[*resourceSummaryRef]
		Expect(watchedResources.Len()).To(Equal(0))
		watchedResources = reconciler.HelmResourceSummaryMap[*resourceSummaryRef]
		Expect(watchedResources.Len()).To(Equal(0))

		Expect(controllers.CleanMaps(reconciler, resourceSummary, logger)).To(Succeed())
		_, ok := reconciler.ResourceSummaryMap[*resourceSummaryRef]
		Expect(ok).To(BeFalse())
		_, ok = reconciler.KustomizeResourceSummaryMap[*resourceSummaryRef]
		Expect(ok).To(BeFalse())
		_, ok = reconciler.HelmResourceSummaryMap[*resourceSummaryRef]
		Expect(ok).To(BeFalse())
	})

	It("registerResources requests reconciliation when a resource listed in ResourceSummary is missing",
		func() {
			// missingResourceRef is never created. By the time a resource is listed in a
			// ResourceSummary, addon-controller has already deployed it successfully, so
			// RegisterResource finding it missing here is drift, not "not yet deployed": it
			// should request reconciliation instead of silently ignoring it.
			missingResourceRef := corev1.ObjectReference{
				Name:       randomString(),
				Kind:       "Namespace",
				APIVersion: "v1",
			}
			resourceSummary := getResourceSummary(&missingResourceRef, nil, nil)

			resourceSummaryNamespace := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: resourceSummary.Namespace},
			}
			Expect(testEnv.Create(watcherCtx, resourceSummaryNamespace)).To(Succeed())
			Expect(waitForObject(watcherCtx, testEnv.Client, resourceSummaryNamespace)).To(Succeed())

			Expect(testEnv.Create(watcherCtx, resourceSummary)).To(Succeed())
			Expect(waitForObject(watcherCtx, testEnv.Client, resourceSummary)).To(Succeed())

			reconciler := &controllers.ResourceSummaryReconciler{
				Client:                      testEnv.Client,
				Scheme:                      scheme,
				Mux:                         sync.RWMutex{},
				ResourceSummaryMap:          make(map[corev1.ObjectReference]*libsveltosset.Set),
				HelmResourceSummaryMap:      make(map[corev1.ObjectReference]*libsveltosset.Set),
				KustomizeResourceSummaryMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
			}

			logger := textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1)))

			// Manager initialization is done within SetupManager. So test calls it directly here.
			Expect(driftdetection.InitializeManager(watcherCtx, logger, testEnv.Config, testEnv.Config, testEnv.Client,
				scheme, randomString(), randomString(), randomString(), randomString(), libsveltosv1beta1.ClusterTypeCapi,
				evaluateTimeout, false, false, nil, nil)).To(Succeed())

			// Manager's remote client is initialized asynchronously; InitializeManager returns
			// before it necessarily completes, so retry until that race clears.
			Eventually(func() error {
				return controllers.UpdateMapsAndResourceSummaryStatus(reconciler, ctx, resourceSummary, logger)
			}, timeout, pollingInterval).Should(Succeed())

			Eventually(func() bool {
				currentResourceSummary := &libsveltosv1beta1.ResourceSummary{}
				if err := testEnv.Get(ctx,
					types.NamespacedName{Namespace: resourceSummary.Namespace, Name: resourceSummary.Name},
					currentResourceSummary); err != nil {
					return false
				}
				return currentResourceSummary.Status.ResourcesChanged
			}, timeout, pollingInterval).Should(BeTrue())
		})

	It("Adds finalizer", func() {
		resourceSummary := getResourceSummary(nil, nil, nil)

		initObjects := []client.Object{
			resourceSummary,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(initObjects...).Build()

		reconciler := &controllers.ResourceSummaryReconciler{
			Client:                      c,
			Scheme:                      scheme,
			Mux:                         sync.RWMutex{},
			ResourceSummaryMap:          make(map[corev1.ObjectReference]*libsveltosset.Set),
			HelmResourceSummaryMap:      make(map[corev1.ObjectReference]*libsveltosset.Set),
			KustomizeResourceSummaryMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
		}

		resourceSummaryName := client.ObjectKey{
			Name:      resourceSummary.Name,
			Namespace: resourceSummary.Namespace,
		}
		_, err := reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: resourceSummaryName,
		})
		Expect(err).ToNot(HaveOccurred())

		currentResourceSummary := &libsveltosv1beta1.ResourceSummary{}
		err = c.Get(ctx, resourceSummaryName, currentResourceSummary)
		Expect(err).ToNot(HaveOccurred())
		Expect(
			controllerutil.ContainsFinalizer(
				currentResourceSummary,
				libsveltosv1beta1.ResourceSummaryFinalizer,
			),
		).Should(BeTrue())
	})

	It("getChartResource resolves resource scope using the managed cluster, not the cluster running the reconciler", func() {
		// When drift-detection-manager runs in the management cluster (agentless mode), Config
		// points to the management cluster and RemoteRestConfig to the managed cluster. Resources
		// deployed by a Helm chart must be resolved against the managed cluster: a CRD can be
		// installed there and not in the management cluster.
		unreachableManagementClusterConfig := &rest.Config{Host: "https://127.0.0.1:1"}

		reconciler := &controllers.ResourceSummaryReconciler{
			Config:                      unreachableManagementClusterConfig,
			RemoteRestConfig:            testEnv.Config,
			Client:                      testEnv.Client,
			Scheme:                      scheme,
			Mux:                         sync.RWMutex{},
			ResourceSummaryMap:          make(map[corev1.ObjectReference]*libsveltosset.Set),
			HelmResourceSummaryMap:      make(map[corev1.ObjectReference]*libsveltosset.Set),
			KustomizeResourceSummaryMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
		}

		// Namespace is not set: to know whether a Service is namespaced, the REST mapper is needed
		service := libsveltosv1beta1.ResourceSummaryResource{
			Name:    randomString(),
			Group:   "",
			Kind:    serviceKind,
			Version: apiVersionV1,
		}

		helmResources := &libsveltosv1beta1.HelmResources{
			ChartName:        randomString(),
			ReleaseName:      randomString(),
			ReleaseNamespace: randomString(),
			Resources:        []libsveltosv1beta1.ResourceSummaryResource{service},
		}

		resources, err := controllers.GetChartResource(reconciler, ctx, helmResources)
		Expect(err).To(BeNil())
		Expect(resources).To(ContainElement(libsveltosv1beta1.Resource{
			Name:      service.Name,
			Namespace: helmResources.ReleaseNamespace,
			Group:     service.Group,
			Kind:      service.Kind,
			Version:   service.Version,
		}))
	})

	It("getChartResource collects resources", func() {
		reconciler := &controllers.ResourceSummaryReconciler{
			Config:                      testEnv.Config,
			RemoteRestConfig:            testEnv.Config,
			Client:                      testEnv.Client,
			Scheme:                      scheme,
			Mux:                         sync.RWMutex{},
			ResourceSummaryMap:          make(map[corev1.ObjectReference]*libsveltosset.Set),
			HelmResourceSummaryMap:      make(map[corev1.ObjectReference]*libsveltosset.Set),
			KustomizeResourceSummaryMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
		}

		resource1 := libsveltosv1beta1.ResourceSummaryResource{
			Name:      randomString(),
			Namespace: randomString(),
			Group:     "apps",
			Kind:      "Deployment",
			Version:   apiVersionV1,
		}

		resource2 := libsveltosv1beta1.ResourceSummaryResource{
			Name:    randomString(),
			Group:   "",
			Kind:    serviceKind,
			Version: apiVersionV1,
		}

		resource3 := libsveltosv1beta1.ResourceSummaryResource{
			Name:    randomString(),
			Group:   "apiextensions.k8s.io",
			Kind:    "CustomResourceDefinition",
			Version: apiVersionV1,
		}

		helmResources := &libsveltosv1beta1.HelmResources{
			ChartName:        randomString(),
			ReleaseName:      randomString(),
			ReleaseNamespace: randomString(),
			Resources: []libsveltosv1beta1.ResourceSummaryResource{
				resource1, resource2, resource3,
			},
		}
		resources, err := controllers.GetChartResource(reconciler, ctx, helmResources)
		Expect(err).To(BeNil())

		// When namespace is set, Resource is taken as it is
		Expect(resources).To(ContainElement(libsveltosv1beta1.Resource{
			Name:      resource1.Name,
			Namespace: resource1.Namespace,
			Kind:      resource1.Kind,
			Version:   resource1.Version,
			Group:     resource1.Group,
		}))

		// When namespace is not set, helm chart namespace is used
		tmpResource2 := libsveltosv1beta1.Resource{
			Name:      resource2.Name,
			Namespace: helmResources.ReleaseNamespace,
			Group:     resource2.Group,
			Kind:      resource2.Kind,
			Version:   resource2.Version,
		}
		Expect(resources).To(ContainElement(tmpResource2))

		// Namespace is not set on cluster wide resources
		Expect(resources).To(ContainElement(libsveltosv1beta1.Resource{
			Name:      resource3.Name,
			Namespace: resource3.Namespace,
			Kind:      resource3.Kind,
			Version:   resource3.Version,
			Group:     resource3.Group,
		}))

	})
})
