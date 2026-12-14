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

package driftdetection_test

import (
	"context"
	"encoding/hex"
	"errors"
	"reflect"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	memory "k8s.io/client-go/discovery/cached"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/restmapper"
	clientgotesting "k8s.io/client-go/testing"
	"k8s.io/klog/v2/textlogger"

	driftdetection "github.com/projectsveltos/drift-detection-manager/pkg/drift-detection"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

var _ = Describe("Manager: registration", func() {
	var watcherCtx context.Context
	var resource corev1.Namespace
	var logger logr.Logger

	BeforeEach(func() {
		logger = textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(0)))

		driftdetection.Reset()
		watcherCtx, cancel = context.WithCancel(context.Background())

		resource = corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}
	})

	AfterEach(func() {
		cancel()
	})

	It("RegisterResource: start tracking a resource. UnRegisterResource stop tracking a resource", func() {
		Expect(testEnv.Create(watcherCtx, &resource)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, &resource)).To(Succeed())

		Expect(addTypeInformationToObject(scheme, &resource)).To(Succeed())

		Expect(driftdetection.InitializeManagerWithSkip(watcherCtx, logger, testEnv.Config, testEnv.Config, testEnv.Client,
			scheme, randomString(), randomString(), randomString(), libsveltosv1beta1.ClusterTypeCapi, evaluateTimeout)).To(Succeed())
		manager, err := driftdetection.GetManager()
		Expect(err).To(BeNil())
		Eventually(manager.IsRemoteClientReady(), timeout, pollingInterval).Should(BeTrue())

		resourceRef := corev1.ObjectReference{
			Name:       resource.Name,
			Kind:       resource.Kind,
			APIVersion: resource.APIVersion,
		}

		resourceSummary := getResourceSummary(&resourceRef, nil, nil)
		hash, err := manager.RegisterResource(watcherCtx, &resourceRef, driftdetection.KustomizeResource, resourceSummary)
		Expect(err).To(BeNil())

		resources := manager.GetKustomizeResources()
		Expect(len(resources)).To(Equal(1))
		consumers := resources[resourceRef]
		Expect(consumers.Len()).To(Equal(1))

		resources = manager.GetHelmResources()
		Expect(len(resources)).To(Equal(0))

		resources = manager.GetResources()
		Expect(len(resources)).To(Equal(0))

		hashes := manager.GetResourceHashes()
		Expect(len(hashes)).To(Equal(1))
		currentHash, ok := hashes[resourceRef]
		Expect(ok).To(BeTrue())
		Expect(reflect.DeepEqual(currentHash, hash)).To(BeTrue())

		watchers := manager.GetWatchers()
		Expect(len(watchers)).To(Equal(1))
		gvk := schema.GroupVersionKind{
			Group:   resource.GroupVersionKind().Group,
			Version: resource.GroupVersionKind().Version,
			Kind:    resource.Kind,
		}
		_, ok = watchers[gvk]
		Expect(ok).To(BeTrue())

		gvks := manager.GetGVKResources()
		Expect(len(gvks)).To(Equal(1))
		gvkResources := gvks[resourceRef.GroupVersionKind()]
		Expect(gvkResources.Len()).To(Equal(1))
		Expect(gvkResources.Items()).To(ContainElement(resourceRef))

		Expect(manager.UnRegisterResource(&resourceRef, driftdetection.KustomizeResource, resourceSummary)).To(Succeed())
		resources = manager.GetKustomizeResources()
		Expect(len(resources)).To(Equal(0))
		resources = manager.GetResources()
		Expect(len(resources)).To(Equal(0))
		resources = manager.GetHelmResources()
		Expect(len(resources)).To(Equal(0))
		hashes = manager.GetResourceHashes()
		Expect(len(hashes)).To(Equal(0))
		watchers = manager.GetWatchers()
		Expect(len(watchers)).To(Equal(0))
		gvks = manager.GetGVKResources()
		Expect(len(gvks)).To(Equal(0))
	})

	It("UnRegisterResource: reflector of a GVK not tracked anymore is reused for a while, then stopped", func() {
		Expect(testEnv.Create(watcherCtx, &resource)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, &resource)).To(Succeed())

		Expect(addTypeInformationToObject(scheme, &resource)).To(Succeed())

		Expect(driftdetection.InitializeManagerWithSkip(watcherCtx, logger, testEnv.Config, testEnv.Config, testEnv.Client,
			scheme, randomString(), randomString(), randomString(), libsveltosv1beta1.ClusterTypeCapi, evaluateTimeout)).To(Succeed())
		manager, err := driftdetection.GetManager()
		Expect(err).To(BeNil())
		Eventually(manager.IsRemoteClientReady(), timeout, pollingInterval).Should(BeTrue())

		// onlyRunningWatcher returns the channel closed when the one and only running reflector stops
		onlyRunningWatcher := func() <-chan struct{} {
			watchers := manager.GetRunningWatchers()
			Expect(watchers).To(HaveLen(1))
			for _, stopped := range watchers {
				return stopped
			}
			return nil
		}

		resourceRef := corev1.ObjectReference{
			Name:       resource.Name,
			Kind:       resource.Kind,
			APIVersion: resource.APIVersion,
		}
		resourceSummary := getResourceSummary(&resourceRef, nil, nil)

		By("Start tracking the resource: a reflector is started")
		_, err = manager.RegisterResource(watcherCtx, &resourceRef, driftdetection.Resource, resourceSummary)
		Expect(err).To(BeNil())
		stopped := onlyRunningWatcher()
		Expect(stopped).ToNot(BeClosed())

		By("Stop tracking the resource: events are ignored but the reflector keeps running")
		Expect(manager.UnRegisterResource(&resourceRef, driftdetection.Resource, resourceSummary)).To(Succeed())
		Expect(manager.GetWatchers()).To(BeEmpty())
		manager.CancelIdleWatchers()
		Expect(onlyRunningWatcher()).To(Equal(stopped))
		Expect(stopped).ToNot(BeClosed())

		By("Track the resource again before the idle timeout: the same reflector is reused")
		_, err = manager.RegisterResource(watcherCtx, &resourceRef, driftdetection.Resource, resourceSummary)
		Expect(err).To(BeNil())
		Expect(manager.GetWatchers()).To(HaveLen(1))
		Expect(onlyRunningWatcher()).To(Equal(stopped))

		By("A reflector of a tracked GVK is never stopped, however short the idle timeout is")
		manager.SetIdleWatcherTimeout(0)
		manager.CancelIdleWatchers()
		Expect(onlyRunningWatcher()).To(Equal(stopped))
		Expect(stopped).ToNot(BeClosed())

		By("Stop tracking the resource and let the idle timeout elapse: the reflector is stopped")
		Expect(manager.UnRegisterResource(&resourceRef, driftdetection.Resource, resourceSummary)).To(Succeed())
		manager.CancelIdleWatchers()
		Eventually(stopped, timeout, pollingInterval).Should(BeClosed())
		Expect(manager.GetRunningWatchers()).To(BeEmpty())

		By("Track the resource again: a new reflector is started")
		_, err = manager.RegisterResource(watcherCtx, &resourceRef, driftdetection.Resource, resourceSummary)
		Expect(err).To(BeNil())
		newStopped := onlyRunningWatcher()
		Expect(newStopped).ToNot(Equal(stopped))
		Expect(newStopped).ToNot(BeClosed())
	})

	It("readResourceSummaries processes all existing ResourceSummaries", func() {
		Expect(driftdetection.InitializeManagerWithSkip(watcherCtx, logger, testEnv.Config, testEnv.Config, testEnv.Client,
			scheme, randomString(), randomString(), randomString(), libsveltosv1beta1.ClusterTypeCapi, evaluateTimeout)).To(Succeed())
		manager, err := driftdetection.GetManager()
		Expect(err).To(BeNil())
		Eventually(manager.IsRemoteClientReady(), timeout, pollingInterval).Should(BeTrue())

		resource1 := corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}
		Expect(addTypeInformationToObject(scheme, &resource1)).To(Succeed())

		resourceRef1 := corev1.ObjectReference{
			Name:       resource1.Name,
			Kind:       resource1.Kind,
			APIVersion: resource1.APIVersion,
		}

		resource2 := corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}
		Expect(addTypeInformationToObject(scheme, &resource2)).To(Succeed())
		resourceRef2 := corev1.ObjectReference{
			Name:       resource2.Name,
			Kind:       resource2.Kind,
			APIVersion: resource2.APIVersion,
		}

		resource3 := corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}
		Expect(addTypeInformationToObject(scheme, &resource3)).To(Succeed())
		resourceRef3 := corev1.ObjectReference{
			Name:       resource3.Name,
			Kind:       resource3.Kind,
			APIVersion: resource3.APIVersion,
		}

		resourceSummary := getResourceSummary(&resourceRef1, &resourceRef2, &resourceRef3)

		resourceSummaryNs := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: resourceSummary.Namespace,
			},
		}
		Expect(testEnv.Create(watcherCtx, resourceSummaryNs)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, resourceSummaryNs)).To(Succeed())

		Expect(testEnv.Create(watcherCtx, resourceSummary)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, resourceSummary)).To(Succeed())

		// Update ResourceSummary status
		currentResourceSummary := &libsveltosv1beta1.ResourceSummary{}
		Expect(testEnv.Get(watcherCtx,
			types.NamespacedName{Namespace: resourceSummary.Namespace, Name: resourceSummary.Name},
			currentResourceSummary)).To(Succeed())
		hash := []byte(randomString())

		currentResourceSummary.Status.ResourceHashes = []libsveltosv1beta1.ResourceHash{
			{
				Hash: hex.EncodeToString(hash),
				Resource: libsveltosv1beta1.Resource{
					Kind:      resource1.Kind,
					Group:     resource1.GroupVersionKind().Group,
					Version:   resource1.GroupVersionKind().Version,
					Name:      resource1.Name,
					Namespace: resource1.Namespace,
				},
			},
		}
		currentResourceSummary.Status.KustomizeResourceHashes = []libsveltosv1beta1.ResourceHash{
			{
				Hash: hex.EncodeToString(hash),
				Resource: libsveltosv1beta1.Resource{
					Kind:      resource2.Kind,
					Group:     resource2.GroupVersionKind().Group,
					Version:   resource2.GroupVersionKind().Version,
					Name:      resource2.Name,
					Namespace: resource2.Namespace,
				},
			},
		}
		currentResourceSummary.Status.HelmResourceHashes = []libsveltosv1beta1.ResourceHash{
			{
				Hash: hex.EncodeToString(hash),
				Resource: libsveltosv1beta1.Resource{
					Kind:      resource3.Kind,
					Group:     resource3.GroupVersionKind().Group,
					Version:   resource3.GroupVersionKind().Version,
					Name:      resource3.Name,
					Namespace: resource3.Namespace,
				},
			},
		}
		Expect(testEnv.Status().Update(watcherCtx, currentResourceSummary)).To(Succeed())

		// wait for cache to sync
		Eventually(func() bool {
			err := testEnv.Get(watcherCtx,
				types.NamespacedName{Namespace: resourceSummary.Namespace, Name: resourceSummary.Name},
				currentResourceSummary)
			return err == nil && currentResourceSummary.Status.ResourceHashes != nil &&
				currentResourceSummary.Status.HelmResourceHashes != nil &&
				currentResourceSummary.Status.KustomizeResourceHashes != nil
		}, timeout, pollingInterval).Should(BeTrue())

		Expect(driftdetection.ReadResourceSummaries(manager, watcherCtx, false)).To(Succeed())

		Expect(len(manager.GetResourceHashes())).To(Equal(3))
		rh := manager.GetResourceHashes()
		for _, v := range rh {
			Expect(v).To(Equal(hash))
		}
	})
})

var _ = Describe("Manager: restMapping", func() {
	const (
		apiVersionV1        = "v1"
		widgetKind          = "Widget"
		widgetPlural        = "widgets"
		widgetSingular      = "widget"
		configMapKind       = "ConfigMap"
		configMapPlural     = "configmaps"
		configMapSingular   = "configmap"
		widgetGroupForTests = "repro.example.com"
	)

	var logger logr.Logger
	var watcherCtx context.Context

	BeforeEach(func() {
		logger = textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(0)))
		driftdetection.Reset()
		watcherCtx, cancel = context.WithCancel(context.Background())
	})

	AfterEach(func() {
		cancel()
	})

	It("resets the cached mapper and retries once a kind becomes available", func() {
		// Reproduces https://github.com/projectsveltos/addon-controller/issues/1999: a CRD
		// installed after drift-detection-manager started was never picked up, because the
		// cached remote RESTMapper's discovery data predates it and nothing ever invalidated
		// that cache.
		Expect(driftdetection.InitializeManagerWithSkip(watcherCtx, logger, testEnv.Config, testEnv.Config, testEnv.Client,
			scheme, randomString(), randomString(), randomString(), libsveltosv1beta1.ClusterTypeCapi, evaluateTimeout)).To(Succeed())
		manager, err := driftdetection.GetManager()
		Expect(err).To(BeNil())
		Eventually(manager.IsRemoteClientReady(), timeout, pollingInterval).Should(BeTrue())

		gvk := schema.GroupVersionKind{Group: widgetGroupForTests, Version: apiVersionV1, Kind: widgetKind}

		// Start out as a real cluster would before the CRD exists: discovery reports some
		// other, unrelated resource, but nothing for this group/version. A real apiserver
		// never reports zero groups at all; a fake with genuinely no resources trips a
		// different guard in DeferredDiscoveryRESTMapper (an empty discovery response is
		// never cached as valid), so a harmless unrelated resource keeps this test on the
		// same code path production hits.
		fakeDiscovery := &fakediscovery.FakeDiscovery{Fake: &clientgotesting.Fake{
			Resources: []*metav1.APIResourceList{
				{
					GroupVersion: apiVersionV1,
					APIResources: []metav1.APIResource{
						{Name: configMapPlural, SingularName: configMapSingular, Namespaced: true, Kind: configMapKind},
					},
				},
			},
		}}
		mapper := restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(fakeDiscovery))
		manager.SetRemoteMapper(mapper)

		_, err = driftdetection.RestMapping(manager, &gvk)
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, &meta.NoKindMatchError{})).To(BeTrue())

		// The CRD is now installed and Established: discovery would report it on a fresh
		// fetch, but the mapper's cache was built before this happened.
		fakeDiscovery.Resources = append(fakeDiscovery.Resources, &metav1.APIResourceList{
			GroupVersion: gvk.GroupVersion().String(),
			APIResources: []metav1.APIResource{
				{Name: widgetPlural, SingularName: widgetSingular, Namespaced: false, Kind: gvk.Kind},
			},
		})

		mapping, err := driftdetection.RestMapping(manager, &gvk)
		Expect(err).To(BeNil())
		Expect(mapping.Resource.Resource).To(Equal(widgetPlural))
	})

	It("isWithinWatchScope resets the cached mapper and retries once a kind becomes available", func() {
		allowedNamespace := randomString()

		Expect(driftdetection.InitializeManagerWithSkip(watcherCtx, logger, testEnv.Config, testEnv.Config, testEnv.Client,
			scheme, randomString(), randomString(), randomString(), libsveltosv1beta1.ClusterTypeCapi, evaluateTimeout)).To(Succeed())
		manager, err := driftdetection.GetManager()
		Expect(err).To(BeNil())
		Eventually(manager.IsRemoteClientReady(), timeout, pollingInterval).Should(BeTrue())

		manager.SetScopedNamespaces([]string{allowedNamespace})

		gvk := schema.GroupVersionKind{Group: widgetGroupForTests, Version: apiVersionV1, Kind: widgetKind}

		// Same setup as the previous test: discovery knows about an unrelated resource, but
		// nothing about Widget yet. This time Widget is namespaced, so the scope check itself
		// has something to decide once the mapping resolves.
		fakeDiscovery := &fakediscovery.FakeDiscovery{Fake: &clientgotesting.Fake{
			Resources: []*metav1.APIResourceList{
				{
					GroupVersion: apiVersionV1,
					APIResources: []metav1.APIResource{
						{Name: configMapPlural, SingularName: configMapSingular, Namespaced: true, Kind: configMapKind},
					},
				},
			},
		}}
		mapper := restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(fakeDiscovery))
		manager.SetRemoteMapper(mapper)

		_, err = manager.IsWithinWatchScope(gvk, allowedNamespace)
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, &meta.NoKindMatchError{})).To(BeTrue())

		// The CRD is now installed and Established.
		fakeDiscovery.Resources = append(fakeDiscovery.Resources, &metav1.APIResourceList{
			GroupVersion: gvk.GroupVersion().String(),
			APIResources: []metav1.APIResource{
				{Name: widgetPlural, SingularName: widgetSingular, Namespaced: true, Kind: gvk.Kind},
			},
		})

		inScope, err := manager.IsWithinWatchScope(gvk, allowedNamespace)
		Expect(err).To(BeNil())
		Expect(inScope).To(BeTrue())

		inScope, err = manager.IsWithinWatchScope(gvk, randomString())
		Expect(err).To(BeNil())
		Expect(inScope).To(BeFalse())
	})
})

func getObjRefFromResourceSummary(resourceSummary *libsveltosv1beta1.ResourceSummary) *corev1.ObjectReference {
	gvk := schema.GroupVersionKind{
		Group:   libsveltosv1beta1.GroupVersion.Group,
		Version: libsveltosv1beta1.GroupVersion.Version,
		Kind:    libsveltosv1beta1.ResourceSummaryKind,
	}

	apiVersion, kind := gvk.ToAPIVersionAndKind()

	return &corev1.ObjectReference{
		Namespace:  resourceSummary.Namespace,
		Name:       resourceSummary.Name,
		APIVersion: apiVersion,
		Kind:       kind,
	}
}
