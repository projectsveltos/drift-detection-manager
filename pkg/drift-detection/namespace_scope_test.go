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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2/textlogger"

	driftdetection "github.com/projectsveltos/drift-detection-manager/pkg/drift-detection"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

var _ = Describe("Manager: namespace-scoped watch mode", func() {
	var watcherCtx context.Context

	BeforeEach(func() {
		driftdetection.Reset()
		watcherCtx, cancel = context.WithCancel(context.Background())
	})

	AfterEach(func() {
		cancel()
	})

	It("RegisterResource tracks a cluster-scoped resource cluster-wide even when namespace "+
		"scoping is active", func() {
		logger := textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(0)))

		// --watch-namespaces has nothing to say about a cluster-scoped kind: it has no
		// namespace for that restriction to apply to. Whether it's actually watchable is left
		// to the real RBAC (the configured credential might grant some cluster-scoped access
		// alongside the namespaced restriction), not preemptively refused here.
		resource := corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}
		Expect(testEnv.Create(watcherCtx, &resource)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, &resource)).To(Succeed())
		Expect(addTypeInformationToObject(scheme, &resource)).To(Succeed())

		Expect(driftdetection.InitializeManagerWithSkip(watcherCtx, logger, testEnv.Config, testEnv.Config, testEnv.Client,
			scheme, randomString(), randomString(), randomString(), libsveltosv1beta1.ClusterTypeCapi, evaluateTimeout)).To(Succeed())
		manager, err := driftdetection.GetManager()
		Expect(err).To(BeNil())
		Eventually(manager.IsRemoteClientReady(), timeout, pollingInterval).Should(BeTrue())

		manager.SetScopedNamespaces([]string{randomString()}) // active by default

		resourceRef := corev1.ObjectReference{
			Name:       resource.Name,
			Kind:       resource.Kind,
			APIVersion: resource.APIVersion,
		}

		resourceSummary := getResourceSummary(&resourceRef, nil, nil)
		_, err = manager.RegisterResource(watcherCtx, &resourceRef, driftdetection.Resource, resourceSummary)
		Expect(err).To(BeNil())

		Expect(len(manager.GetResources())).To(Equal(1))
		watchers := manager.GetWatchersDetailed()
		Expect(len(watchers)).To(Equal(1))
		clusterWideKey := driftdetection.WatchKey{GVK: resourceRef.GroupVersionKind(), Namespace: ""}
		_, ok := watchers[clusterWideKey]
		Expect(ok).To(BeTrue())
	})

	It("RegisterResource rejects a namespaced resource outside the configured namespaces", func() {
		logger := textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(0)))

		Expect(driftdetection.InitializeManagerWithSkip(watcherCtx, logger, testEnv.Config, testEnv.Config, testEnv.Client,
			scheme, randomString(), randomString(), randomString(), libsveltosv1beta1.ClusterTypeCapi, evaluateTimeout)).To(Succeed())
		manager, err := driftdetection.GetManager()
		Expect(err).To(BeNil())
		Eventually(manager.IsRemoteClientReady(), timeout, pollingInterval).Should(BeTrue())

		manager.SetScopedNamespaces([]string{randomString()}) // does not include resource's namespace

		resource := corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: randomString(),
			},
		}
		Expect(addTypeInformationToObject(scheme, &resource)).To(Succeed())

		resourceRef := corev1.ObjectReference{
			Namespace:  resource.Namespace,
			Name:       resource.Name,
			Kind:       resource.Kind,
			APIVersion: resource.APIVersion,
		}

		resourceSummary := getResourceSummary(&resourceRef, nil, nil)
		_, err = manager.RegisterResource(watcherCtx, &resourceRef, driftdetection.Resource, resourceSummary)
		Expect(err).To(Equal(driftdetection.ErrOutOfWatchScope))

		Expect(len(manager.GetResources())).To(Equal(0))
		Expect(len(manager.GetGVKResources())).To(Equal(0))
	})

	It("RegisterResource tracks a namespaced resource inside the configured namespaces, "+
		"watching only that namespace", func() {
		logger := textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(0)))

		resource := corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: randomString(),
			},
		}

		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: resource.Namespace,
			},
		}
		Expect(testEnv.Create(watcherCtx, ns)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, ns)).To(Succeed())

		Expect(testEnv.Create(watcherCtx, &resource)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, &resource)).To(Succeed())
		Expect(addTypeInformationToObject(scheme, &resource)).To(Succeed())

		Expect(driftdetection.InitializeManagerWithSkip(watcherCtx, logger, testEnv.Config, testEnv.Config, testEnv.Client,
			scheme, randomString(), randomString(), randomString(), libsveltosv1beta1.ClusterTypeCapi, evaluateTimeout)).To(Succeed())
		manager, err := driftdetection.GetManager()
		Expect(err).To(BeNil())
		Eventually(manager.IsRemoteClientReady(), timeout, pollingInterval).Should(BeTrue())

		manager.SetScopedNamespaces([]string{resource.Namespace})

		resourceRef := corev1.ObjectReference{
			Namespace:  resource.Namespace,
			Name:       resource.Name,
			Kind:       resource.Kind,
			APIVersion: resource.APIVersion,
		}

		resourceSummary := getResourceSummary(&resourceRef, nil, nil)
		_, err = manager.RegisterResource(watcherCtx, &resourceRef, driftdetection.Resource, resourceSummary)
		Expect(err).To(BeNil())

		resources := manager.GetResources()
		Expect(len(resources)).To(Equal(1))

		watchers := manager.GetWatchersDetailed()
		Expect(len(watchers)).To(Equal(1))
		key := driftdetection.WatchKey{GVK: resourceRef.GroupVersionKind(), Namespace: resource.Namespace}
		_, ok := watchers[key]
		Expect(ok).To(BeTrue())
	})

	It("RegisterResource does not apply the namespace restriction when the scope is not active", func() {
		logger := textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(0)))

		Expect(driftdetection.InitializeManagerWithSkip(watcherCtx, logger, testEnv.Config, testEnv.Config, testEnv.Client,
			scheme, randomString(), randomString(), randomString(), libsveltosv1beta1.ClusterTypeCapi, evaluateTimeout)).To(Succeed())
		manager, err := driftdetection.GetManager()
		Expect(err).To(BeNil())
		Eventually(manager.IsRemoteClientReady(), timeout, pollingInterval).Should(BeTrue())

		// Cluster-scoped, and scoped to a namespace list that doesn't even matter here:
		// this would be rejected outright if scoping were actually being applied (see the
		// first spec in this file). With the scope not active, it should be tracked normally
		// instead, exactly as it would be with no scope configured at all.
		manager.SetScopedNamespaces([]string{randomString()}).SetActive(false)

		resource := corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}
		// Unlike the "rejects a cluster-scoped resource" spec above, this one needs to
		// actually exist: bypassing the scope check means RegisterResource proceeds all the
		// way to fetching it for its initial hash.
		Expect(testEnv.Create(watcherCtx, &resource)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, &resource)).To(Succeed())
		Expect(addTypeInformationToObject(scheme, &resource)).To(Succeed())

		resourceRef := corev1.ObjectReference{
			Name:       resource.Name,
			Kind:       resource.Kind,
			APIVersion: resource.APIVersion,
		}

		resourceSummary := getResourceSummary(&resourceRef, nil, nil)
		_, err = manager.RegisterResource(watcherCtx, &resourceRef, driftdetection.Resource, resourceSummary)
		Expect(err).To(BeNil())

		Expect(len(manager.GetResources())).To(Equal(1))
	})

	It("watches cluster-wide, not per-namespace, for a namespaced resource when the scope is not active", func() {
		logger := textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(0)))

		resource := corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: randomString(),
			},
		}

		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: resource.Namespace,
			},
		}
		Expect(testEnv.Create(watcherCtx, ns)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, ns)).To(Succeed())

		Expect(testEnv.Create(watcherCtx, &resource)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, &resource)).To(Succeed())
		Expect(addTypeInformationToObject(scheme, &resource)).To(Succeed())

		Expect(driftdetection.InitializeManagerWithSkip(watcherCtx, logger, testEnv.Config, testEnv.Config, testEnv.Client,
			scheme, randomString(), randomString(), randomString(), libsveltosv1beta1.ClusterTypeCapi, evaluateTimeout)).To(Succeed())
		manager, err := driftdetection.GetManager()
		Expect(err).To(BeNil())
		Eventually(manager.IsRemoteClientReady(), timeout, pollingInterval).Should(BeTrue())

		// A namespace list that does NOT include resource's namespace, with the scope not
		// active. Without the fix this regressed against, the watcher fan-out ignored whether
		// the scope was active and would still scope the watcher to resource.Namespace. It
		// must fall all the way back to a single cluster-wide watcher instead.
		manager.SetScopedNamespaces([]string{randomString()}).SetActive(false)

		resourceRef := corev1.ObjectReference{
			Namespace:  resource.Namespace,
			Name:       resource.Name,
			Kind:       resource.Kind,
			APIVersion: resource.APIVersion,
		}

		resourceSummary := getResourceSummary(&resourceRef, nil, nil)
		_, err = manager.RegisterResource(watcherCtx, &resourceRef, driftdetection.Resource, resourceSummary)
		Expect(err).To(BeNil())

		watchers := manager.GetWatchersDetailed()
		Expect(len(watchers)).To(Equal(1))
		clusterWideKey := driftdetection.WatchKey{GVK: resourceRef.GroupVersionKind(), Namespace: ""}
		_, ok := watchers[clusterWideKey]
		Expect(ok).To(BeTrue())
		perNamespaceKey := driftdetection.WatchKey{GVK: resourceRef.GroupVersionKind(), Namespace: resource.Namespace}
		_, ok = watchers[perNamespaceKey]
		Expect(ok).To(BeFalse())
	})

	It("starts a separate watcher per namespace for the same GVK", func() {
		logger := textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(0)))

		resource1 := corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{Name: randomString(), Namespace: randomString()},
		}
		resource2 := corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{Name: randomString(), Namespace: randomString()},
		}

		for _, r := range []*corev1.ServiceAccount{&resource1, &resource2} {
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: r.Namespace}}
			Expect(testEnv.Create(watcherCtx, ns)).To(Succeed())
			Expect(waitForObject(watcherCtx, testEnv.Client, ns)).To(Succeed())

			Expect(testEnv.Create(watcherCtx, r)).To(Succeed())
			Expect(waitForObject(watcherCtx, testEnv.Client, r)).To(Succeed())
			Expect(addTypeInformationToObject(scheme, r)).To(Succeed())
		}

		Expect(driftdetection.InitializeManagerWithSkip(watcherCtx, logger, testEnv.Config, testEnv.Config, testEnv.Client,
			scheme, randomString(), randomString(), randomString(), libsveltosv1beta1.ClusterTypeCapi, evaluateTimeout)).To(Succeed())
		manager, err := driftdetection.GetManager()
		Expect(err).To(BeNil())
		Eventually(manager.IsRemoteClientReady(), timeout, pollingInterval).Should(BeTrue())

		manager.SetScopedNamespaces([]string{resource1.Namespace, resource2.Namespace})

		for _, r := range []*corev1.ServiceAccount{&resource1, &resource2} {
			resourceRef := corev1.ObjectReference{
				Namespace: r.Namespace, Name: r.Name, Kind: r.Kind, APIVersion: r.APIVersion,
			}
			resourceSummary := getResourceSummary(&resourceRef, nil, nil)
			_, err := manager.RegisterResource(watcherCtx, &resourceRef, driftdetection.Resource, resourceSummary)
			Expect(err).To(BeNil())
		}

		watchers := manager.GetWatchersDetailed()
		Expect(len(watchers)).To(Equal(2))

		gvk := resource1.GroupVersionKind()
		_, ok := watchers[driftdetection.WatchKey{GVK: gvk, Namespace: resource1.Namespace}]
		Expect(ok).To(BeTrue())
		_, ok = watchers[driftdetection.WatchKey{GVK: gvk, Namespace: resource2.Namespace}]
		Expect(ok).To(BeTrue())
	})
})
