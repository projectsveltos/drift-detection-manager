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
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	driftdetection "github.com/projectsveltos/drift-detection-manager/pkg/drift-detection"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2/textlogger"
)

const (
	evaluateTimeout = int64(120 * 60) // high as we never want to see it
)

var _ = Describe("Manager: drift evaluation", func() {
	var watcherCtx context.Context
	var resource corev1.ServiceAccount
	var resourceSummary *libsveltosv1beta1.ResourceSummary

	BeforeEach(func() {
		driftdetection.Reset()
		watcherCtx, cancel = context.WithCancel(context.Background())

		resource = corev1.ServiceAccount{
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
	})

	AfterEach(func() {
		currentResourceSummaryList := &libsveltosv1beta1.ResourceSummaryList{}
		Expect(testEnv.List(context.TODO(), currentResourceSummaryList)).To(Succeed())
		for i := range currentResourceSummaryList.Items {
			Expect(testEnv.Delete(watcherCtx, &currentResourceSummaryList.Items[i])).To(Succeed())
		}

		cancel()
	})

	It("evaluateResource: detects a configuration drift when resource is updated", func() {
		logger := textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1)))

		Expect(driftdetection.InitializeManagerWithSkip(watcherCtx, logger, testEnv.Config, testEnv.Config, testEnv.Client,
			scheme, randomString(), randomString(), randomString(), libsveltosv1beta1.ClusterTypeCapi, evaluateTimeout)).To(Succeed())
		manager, err := driftdetection.GetManager()
		Expect(err).To(BeNil())
		Eventually(manager.IsRemoteClientReady(), timeout, pollingInterval).Should(BeTrue())

		resourceRef := corev1.ObjectReference{
			Namespace:  resource.Namespace,
			Name:       resource.Name,
			Kind:       resource.Kind,
			APIVersion: resource.APIVersion,
		}

		By("Prepare test: start tracking resource")
		u, err := driftdetection.GetUnstructured(watcherCtx, testEnv.Config, &resourceRef)
		Expect(err).To(BeNil())
		Expect(u).ToNot(BeNil())

		// Prepare test. Store resource hash and a resourceSummary referencing one resource
		// (via Resource)
		hash, err := driftdetection.UnstructuredHash(manager, u, nil)
		manager.SetResourceHashes(&resourceRef, hash)
		Expect(err).To(BeNil())

		// Test Patch removing field for purpose of drift detection
		patches2 := []libsveltosv1beta1.Patch{
			{
				Patch: `[{ "op": "remove", "path": "/spec/replicas" }]`,
				Target: &libsveltosv1beta1.PatchSelector{
					Version: "v1",
					Group:   "apps",
					Kind:    kindDeployment,
					Name:    resourceName,
				},
			}}

		By("Prepare test: create 2 deployments with same metadata but differing replica counts to ignore replica field for drift detection.")
		depl1 := unstructured.Unstructured{
			Object: map[string]interface{}{
				fieldAPIVersion: apiVersionAppsV1,
				fieldSpec: map[string]interface{}{
					fieldReplicas: 3,
				},
				fieldKind: kindDeployment,
				fieldMetadata: map[string]interface{}{
					fieldName: resourceName,
				},
			},
		}
		depl2 := unstructured.Unstructured{
			Object: map[string]interface{}{
				fieldAPIVersion: apiVersionAppsV1,
				fieldSpec: map[string]interface{}{
					fieldReplicas: 6,
				},
				fieldKind: kindDeployment,
				fieldMetadata: map[string]interface{}{
					fieldName: resourceName,
				},
			},
		}

		h1, err := driftdetection.UnstructuredHash(manager, &depl1, patches2)
		Expect(err).To(BeNil())
		Expect(h1).ToNot(BeNil())
		h2, err2 := driftdetection.UnstructuredHash(manager, &depl2, patches2)
		Expect(err2).To(BeNil())
		Expect(h2).ToNot(BeNil())
		Expect(h1).To(BeEquivalentTo(h2))

		By("Prepare test: add ResourceSummary and mark it as referencing resource created above")
		resourceSummary = getResourceSummary(nil, &resourceRef, nil)
		resourceSummaryNs := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: resourceSummary.Namespace,
			},
		}
		Expect(testEnv.Create(watcherCtx, resourceSummaryNs)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, resourceSummaryNs)).To(Succeed())
		Expect(testEnv.Create(watcherCtx, resourceSummary)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, resourceSummary)).To(Succeed())
		resourceSummaryRef := getObjRefFromResourceSummary(resourceSummary)
		manager.AddKustomizeResource(&resourceRef, resourceSummaryRef)
		By(fmt.Sprintf("Using ResourceSummary %s/%s", resourceSummary.Namespace, resourceSummary.Name))

		By("Verify no drift is detected")
		// Since there has been no change, expect that ResourceSummary is not marked for reconciliation
		Expect(driftdetection.EvaluateResource(manager, watcherCtx, &resourceRef)).To(Succeed())
		verifyResourceSummary(resourceSummary, false, false, false)

		By("Modify resource")
		// Modify resource
		currentSA := &corev1.ServiceAccount{}
		Expect(testEnv.Get(watcherCtx,
			types.NamespacedName{Namespace: resource.Namespace, Name: resource.Name}, currentSA)).To(Succeed())
		currentSA.Labels = map[string]string{randomString(): randomString()}
		Expect(testEnv.Update(watcherCtx, currentSA)).To(Succeed())

		// keep reading ServiceAccount till cache is synced
		Eventually(func() bool {
			err = testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: resource.Namespace, Name: resource.Name},
				currentSA)
			return err == nil && currentSA.Labels != nil
		}, timeout, pollingInterval).Should(BeTrue())

		By("Verify drift is detected")
		// Since resource has now changed, evaluateResource marks ResourceSummary for reconciliation
		Expect(driftdetection.EvaluateResource(manager, watcherCtx, &resourceRef)).To(Succeed())
		verifyResourceSummary(resourceSummary, false, true, false)
	})

	It("evaluateResource: detects a configuration drift when resource is deleted", func() {
		logger := textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1)))

		Expect(driftdetection.InitializeManagerWithSkip(watcherCtx, logger, testEnv.Config, testEnv.Config, testEnv.Client,
			scheme, randomString(), randomString(), randomString(), libsveltosv1beta1.ClusterTypeCapi, evaluateTimeout)).To(Succeed())
		manager, err := driftdetection.GetManager()
		Expect(err).To(BeNil())
		Expect(manager).ToNot(BeNil())
		Eventually(manager.IsRemoteClientReady(), timeout, pollingInterval).Should(BeTrue())

		resourceRef := corev1.ObjectReference{
			Namespace:  resource.Namespace,
			Name:       resource.Name,
			Kind:       resource.Kind,
			APIVersion: resource.APIVersion,
		}

		By("Prepare test: start tracking resource")
		u, err := driftdetection.GetUnstructured(watcherCtx, testEnv.Config, &resourceRef)
		Expect(err).To(BeNil())
		Expect(u).ToNot(BeNil())

		// Prepare test. Store resource hash and a resourceSummary referencing one resource
		// (via Resource)
		hash, err := driftdetection.UnstructuredHash(manager, u, nil)
		Expect(err).To(BeNil())
		manager.SetResourceHashes(&resourceRef, hash)

		By("Prepare test: add ResourceSummary and mark it as referencing resource created above")
		resourceSummary = getResourceSummary(&resourceRef, nil, nil)
		resourceSummaryNs := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: resourceSummary.Namespace,
			},
		}
		Expect(testEnv.Create(watcherCtx, resourceSummaryNs)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, resourceSummaryNs)).To(Succeed())
		Expect(testEnv.Create(watcherCtx, resourceSummary)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, resourceSummary)).To(Succeed())
		resourceSummaryRef := getObjRefFromResourceSummary(resourceSummary)
		manager.AddResource(&resourceRef, resourceSummaryRef)
		By(fmt.Sprintf("Using ResourceSummary %s/%s", resourceSummary.Namespace, resourceSummary.Name))

		By("Verify no drift is detected")
		// Since there has been no change, expect that ResourceSummary is not marked for reconciliation
		Expect(driftdetection.EvaluateResource(manager, watcherCtx, &resourceRef)).To(Succeed())
		verifyResourceSummary(resourceSummary, false, false, false)

		By("Delete resource")
		currentSA := &corev1.ServiceAccount{}
		// Delete resource
		Expect(testEnv.Get(watcherCtx,
			types.NamespacedName{Namespace: resource.Namespace, Name: resource.Name},
			currentSA)).To(Succeed())
		Expect(testEnv.Client.Delete(watcherCtx, currentSA)).To(Succeed())

		// keep reading ServiceAccount till cache is synced
		Eventually(func() bool {
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Name: resource.Name}, currentSA)
			return err != nil && apierrors.IsNotFound(err)
		}, timeout, pollingInterval).Should(BeTrue())

		By("Verify drift is detected")
		// Since resource has now changed, evaluateResource marks ResourceSummary for reconciliation
		Expect(driftdetection.EvaluateResource(manager, watcherCtx, &resourceRef)).To(Succeed())
		verifyResourceSummary(resourceSummary, true, false, false)
	})

	It("requestReconciliationForResourceSummary updates ResourceSummary Status", func() {
		logger := textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1)))

		Expect(driftdetection.InitializeManagerWithSkip(watcherCtx, logger, testEnv.Config, testEnv.Config, testEnv.Client,
			scheme, randomString(), randomString(), randomString(), libsveltosv1beta1.ClusterTypeCapi, evaluateTimeout)).To(Succeed())
		manager, err := driftdetection.GetManager()
		Expect(err).To(BeNil())

		Eventually(manager.IsRemoteClientReady(), timeout, pollingInterval).Should(BeTrue())

		resourceRef := corev1.ObjectReference{
			Namespace:  resource.Namespace,
			Name:       resource.Name,
			Kind:       resource.Kind,
			APIVersion: resource.APIVersion,
		}

		By("Prepare test: add ResourceSummary and mark it as referencing resource created above")
		resourceSummary = getResourceSummary(nil, nil, &resourceRef)
		resourceSummaryNs := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: resourceSummary.Namespace,
			},
		}
		Expect(testEnv.Create(watcherCtx, resourceSummaryNs)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, resourceSummaryNs)).To(Succeed())
		Expect(testEnv.Create(watcherCtx, resourceSummary)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, resourceSummary)).To(Succeed())
		resourceSummaryRef := getObjRefFromResourceSummary(resourceSummary)
		manager.AddResource(&resourceRef, resourceSummaryRef)
		By(fmt.Sprintf("Using ResourceSummary %s/%s", resourceSummary.Namespace, resourceSummary.Name))

		By("Prepare test: prepare ResourceSummary Status")
		currentResourceSummary := &libsveltosv1beta1.ResourceSummary{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: resourceSummary.Namespace, Name: resourceSummary.Name},
			currentResourceSummary)).To(Succeed())
		chartRef := &libsveltosv1beta1.HelmChartRef{
			ChartName:        randomString(),
			ReleaseName:      randomString(),
			ReleaseNamespace: randomString(),
		}
		currentResourceSummary.Status.HelmResourceHashes = []libsveltosv1beta1.ResourceHash{
			{
				Hash: randomString(),
				Resource: libsveltosv1beta1.Resource{
					Namespace: resource.Namespace,
					Name:      resource.Name,
					Group:     resource.GroupVersionKind().Group,
					Version:   resource.GroupVersionKind().Version,
					Kind:      resource.GroupVersionKind().Kind,
				},
				HelmChartRef: chartRef,
			},
		}
		Expect(testEnv.Status().Update(watcherCtx, currentResourceSummary)).To(Succeed())
		// keep reading ResourceSummary till cache is synced
		Eventually(func() bool {
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Name: resourceSummary.Name, Namespace: resourceSummary.Namespace},
				currentResourceSummary)
			return err == nil && currentResourceSummary.Status.HelmResourceHashes != nil
		}, timeout, pollingInterval).Should(BeTrue())

		By("Call RequestReconciliationForResourceSummary")
		hash := []byte(randomString())
		Expect(driftdetection.RequestReconciliationForResourceSummary(manager, watcherCtx, resourceSummaryRef,
			&resourceRef, hash, driftdetection.HelmResource)).To(Succeed())

		By("Verify ResourceSummary is marked for reconciliation")
		verifyResourceSummary(resourceSummary, false, false, true)

		By("Verify ResourceSummary Status is updated")
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: resourceSummary.Namespace, Name: resourceSummary.Name},
			currentResourceSummary)).To(Succeed())
		Expect(currentResourceSummary.Status.HelmResourceHashes).ToNot(BeNil())
		Expect(len(currentResourceSummary.Status.HelmResourceHashes)).To(Equal(1))
		Expect(currentResourceSummary.Status.HelmResourceHashes[0].Hash).To(Equal(hex.EncodeToString(hash)))
		Expect(currentResourceSummary.Status.HelmResourceHashes[0].Resource.Name).To(Equal(resource.Name))
		Expect(currentResourceSummary.Status.HelmResourceHashes[0].Resource.Namespace).To(Equal(resource.Namespace))
		Expect(currentResourceSummary.Status.HelmResourceHashes[0].Resource.Kind).To(Equal(resource.Kind))
		Expect(currentResourceSummary.Status.HelmResourceHashes[0].Resource.Group).To(Equal(resource.GroupVersionKind().Group))
		Expect(currentResourceSummary.Status.HelmResourceHashes[0].Resource.Version).To(Equal(resource.GroupVersionKind().Version))
		Expect(currentResourceSummary.Status.HelmResourceHashes[0].HelmChartRef).ToNot(BeNil())
		Expect(*currentResourceSummary.Status.HelmResourceHashes[0].HelmChartRef).To(Equal(*chartRef))

		By("Verify drifted chart is recorded")
		Expect(currentResourceSummary.Status.DriftedHelmCharts).To(HaveLen(1))
		Expect(currentResourceSummary.Status.DriftedHelmCharts[0]).To(Equal(*chartRef))

		By("Verify drifted resource is recorded")
		Expect(currentResourceSummary.Status.DriftedResourcesTruncated).To(BeFalse())
		Expect(currentResourceSummary.Status.DriftedResources).To(HaveLen(1))
		driftedResource := currentResourceSummary.Status.DriftedResources[0]
		Expect(driftedResource.Name).To(Equal(resource.Name))
		Expect(driftedResource.Namespace).To(Equal(resource.Namespace))
		Expect(driftedResource.Kind).To(Equal(resource.Kind))
		Expect(driftedResource.Group).To(Equal(resource.GroupVersionKind().Group))
		Expect(driftedResource.FeatureID).To(Equal(libsveltosv1beta1.FeatureHelm))
		Expect(driftedResource.HelmChartRef).ToNot(BeNil())
		Expect(*driftedResource.HelmChartRef).To(Equal(*chartRef))
		Expect(driftedResource.DetectedTime.IsZero()).To(BeFalse())

		By("Request reconciliation again for the same resource: it is not listed twice")
		Expect(driftdetection.RequestReconciliationForResourceSummary(manager, watcherCtx, resourceSummaryRef,
			&resourceRef, hash, driftdetection.HelmResource)).To(Succeed())
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: resourceSummary.Namespace, Name: resourceSummary.Name},
			currentResourceSummary)).To(Succeed())
		Expect(currentResourceSummary.Status.DriftedResources).To(HaveLen(1))
	})
})

var _ = Describe("Manager: recording drifted resources", func() {
	const (
		driftNamespace = "ns"
		coreAPIVersion = "v1"
	)

	newResourceRef := func(name string) *corev1.ObjectReference {
		return &corev1.ObjectReference{
			APIVersion: apiVersionAppsV1,
			Kind:       kindDeployment,
			Namespace:  randomString(),
			Name:       name,
		}
	}

	It("newDriftedResource splits the group out of the apiVersion", func() {
		namespacedResource := driftdetection.NewDriftedResource(
			&corev1.ObjectReference{APIVersion: apiVersionAppsV1, Kind: kindDeployment, Namespace: driftNamespace, Name: "n"},
			libsveltosv1beta1.FeatureResources, nil)
		Expect(namespacedResource.Group).To(Equal("apps"))
		Expect(namespacedResource.Kind).To(Equal(kindDeployment))
		Expect(namespacedResource.Namespace).To(Equal(driftNamespace))
		Expect(namespacedResource.Name).To(Equal("n"))
		Expect(namespacedResource.FeatureID).To(Equal(libsveltosv1beta1.FeatureResources))
		Expect(namespacedResource.HelmChartRef).To(BeNil())

		coreResource := driftdetection.NewDriftedResource(
			&corev1.ObjectReference{APIVersion: coreAPIVersion, Kind: "ConfigMap", Namespace: driftNamespace, Name: "n"},
			libsveltosv1beta1.FeatureKustomize, nil)
		Expect(coreResource.Group).To(BeEmpty())
	})

	It("appendDriftedResource ignores a resource already listed for the same feature", func() {
		resourceRef := newResourceRef(randomString())

		var resources []libsveltosv1beta1.DriftedResource
		truncated := false
		resources, truncated = driftdetection.AppendDriftedResource(resources, truncated,
			driftdetection.NewDriftedResource(resourceRef, libsveltosv1beta1.FeatureResources, nil))
		resources, truncated = driftdetection.AppendDriftedResource(resources, truncated,
			driftdetection.NewDriftedResource(resourceRef, libsveltosv1beta1.FeatureResources, nil))

		Expect(resources).To(HaveLen(1))
		Expect(truncated).To(BeFalse())
	})

	It("appendDriftedResource lists the same resource once per feature", func() {
		resourceRef := newResourceRef(randomString())

		var resources []libsveltosv1beta1.DriftedResource
		truncated := false
		resources, truncated = driftdetection.AppendDriftedResource(resources, truncated,
			driftdetection.NewDriftedResource(resourceRef, libsveltosv1beta1.FeatureResources, nil))
		resources, truncated = driftdetection.AppendDriftedResource(resources, truncated,
			driftdetection.NewDriftedResource(resourceRef, libsveltosv1beta1.FeatureHelm, nil))

		Expect(resources).To(HaveLen(2))
		Expect(truncated).To(BeFalse())
	})

	It("appendDriftedResource stops at the maximum and reports truncation", func() {
		var resources []libsveltosv1beta1.DriftedResource
		truncated := false
		for i := 0; i < libsveltosv1beta1.MaxDriftedResources; i++ {
			resources, truncated = driftdetection.AppendDriftedResource(resources, truncated,
				driftdetection.NewDriftedResource(newResourceRef(randomString()), libsveltosv1beta1.FeatureResources, nil))
		}
		Expect(resources).To(HaveLen(libsveltosv1beta1.MaxDriftedResources))
		Expect(truncated).To(BeFalse())

		By("A resource beyond the maximum is not listed and sets truncated")
		resources, truncated = driftdetection.AppendDriftedResource(resources, truncated,
			driftdetection.NewDriftedResource(newResourceRef(randomString()), libsveltosv1beta1.FeatureResources, nil))
		Expect(resources).To(HaveLen(libsveltosv1beta1.MaxDriftedResources))
		Expect(truncated).To(BeTrue())

		By("A resource already listed does not change anything once full")
		listed := resources[0]
		resources, truncated = driftdetection.AppendDriftedResource(resources, false,
			driftdetection.NewDriftedResource(&corev1.ObjectReference{
				APIVersion: apiVersionAppsV1, Kind: listed.Kind, Namespace: listed.Namespace, Name: listed.Name,
			}, libsveltosv1beta1.FeatureResources, nil))
		Expect(resources).To(HaveLen(libsveltosv1beta1.MaxDriftedResources))
		Expect(truncated).To(BeFalse())
	})

	It("appendDriftedResource keeps a truncated flag that was already set", func() {
		resources, truncated := driftdetection.AppendDriftedResource(nil, true,
			driftdetection.NewDriftedResource(newResourceRef(randomString()), libsveltosv1beta1.FeatureResources, nil))
		Expect(resources).To(HaveLen(1))
		Expect(truncated).To(BeTrue())
	})
})

var _ = Describe("Manager: configuration drift hash and labels set by kube-apiserver", func() {
	const (
		legacyLastUsedLabel = "kubernetes.io/legacy-token-last-used"
		appLabelKey         = "app"
		prometheusApp       = "prometheus"
		grafanaApp          = "grafana"
		lastUsedYesterday   = "2026-09-20"
		lastUsedToday       = "2026-09-21"

		secretKind         = "Secret"
		secretAPIVersion   = "v1"
		serviceAccountType = "kubernetes.io/service-account-token"
	)

	var hashCtx context.Context
	var hashCancel context.CancelFunc

	// newTokenSecret returns a service account token Secret with the given labels
	newTokenSecret := func(labels map[string]string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{
			Object: map[string]interface{}{
				fieldAPIVersion: secretAPIVersion,
				fieldKind:       secretKind,
				fieldMetadata: map[string]interface{}{
					fieldName: resourceName,
				},
				"type": serviceAccountType,
			},
		}
		u.SetLabels(labels)

		return u
	}

	hashOf := func(u *unstructured.Unstructured) []byte {
		manager, err := driftdetection.GetManager()
		Expect(err).To(BeNil())
		hash, err := driftdetection.UnstructuredHash(manager, u, nil)
		Expect(err).To(BeNil())
		Expect(hash).ToNot(BeNil())

		return hash
	}

	BeforeEach(func() {
		driftdetection.Reset()
		hashCtx, hashCancel = context.WithCancel(context.Background())

		logger := textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1)))
		Expect(driftdetection.InitializeManagerWithSkip(hashCtx, logger, testEnv.Config, testEnv.Config, testEnv.Client,
			scheme, randomString(), randomString(), randomString(), libsveltosv1beta1.ClusterTypeCapi, evaluateTimeout)).To(Succeed())
		manager, err := driftdetection.GetManager()
		Expect(err).To(BeNil())
		Eventually(manager.IsRemoteClientReady(), timeout, pollingInterval).Should(BeTrue())
	})

	AfterEach(func() {
		hashCancel()
	})

	It("ignores the kubernetes.io/legacy-token-last-used label", func() {
		labels := map[string]string{appLabelKey: prometheusApp}
		labelsWithLegacyToken := map[string]string{appLabelKey: prometheusApp, legacyLastUsedLabel: lastUsedToday}

		Expect(hashOf(newTokenSecret(labelsWithLegacyToken))).To(Equal(hashOf(newTokenSecret(labels))))
	})

	It("ignores the value of the kubernetes.io/legacy-token-last-used label", func() {
		yesterday := map[string]string{appLabelKey: prometheusApp, legacyLastUsedLabel: lastUsedYesterday}
		today := map[string]string{appLabelKey: prometheusApp, legacyLastUsedLabel: lastUsedToday}

		Expect(hashOf(newTokenSecret(today))).To(Equal(hashOf(newTokenSecret(yesterday))))
	})

	It("treats a resource whose only label is kubernetes.io/legacy-token-last-used as a resource with no labels", func() {
		onlyLegacyToken := map[string]string{legacyLastUsedLabel: lastUsedToday}

		Expect(hashOf(newTokenSecret(onlyLegacyToken))).To(Equal(hashOf(newTokenSecret(nil))))
	})

	It("still detects a change of any other label", func() {
		labels := map[string]string{appLabelKey: prometheusApp}
		changedLabel := map[string]string{appLabelKey: grafanaApp}
		addedLabel := map[string]string{appLabelKey: prometheusApp, "extra": "true", legacyLastUsedLabel: lastUsedToday}

		hash := hashOf(newTokenSecret(labels))
		Expect(hashOf(newTokenSecret(changedLabel))).ToNot(Equal(hash))
		Expect(hashOf(newTokenSecret(addedLabel))).ToNot(Equal(hash))
		Expect(hashOf(newTokenSecret(nil))).ToNot(Equal(hash))
	})

	It("does not modify the resource it evaluates", func() {
		labels := map[string]string{appLabelKey: prometheusApp, legacyLastUsedLabel: lastUsedToday}
		u := newTokenSecret(labels)

		hashOf(u)

		Expect(u.GetLabels()).To(Equal(labels))
	})
})

func verifyResourceSummary(resourceSummary *libsveltosv1beta1.ResourceSummary,
	shouldReconcileResources, shouldReconcileKustomizeResources, shouldReconcileHelmResources bool) {

	currentResourceSummary := &libsveltosv1beta1.ResourceSummary{}

	Eventually(func() bool {
		err := testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: resourceSummary.Namespace, Name: resourceSummary.Name},
			currentResourceSummary)
		if err != nil {
			return false
		}
		return currentResourceSummary.Status.HelmResourcesChanged == shouldReconcileHelmResources &&
			currentResourceSummary.Status.ResourcesChanged == shouldReconcileResources &&
			currentResourceSummary.Status.KustomizeResourcesChanged == shouldReconcileKustomizeResources
	}, timeout, pollingInterval).Should(BeTrue())
}

var _ = Describe("Manager: configuration drift hash and driftExclusions on metadata", func() {
	const (
		backupKind       = "Backup"
		backupAPIVersion = "example.com/v1alpha1"
		backupGroup      = "example.com"
		backupVersion    = "v1alpha1"

		lastRunAnnotation = "example.com/last-run"
		keepAnnotation    = "example.com/keep"
		lastRunLabel      = "example.com/last-run-label"
		keepLabel         = "example.com/keep-label"
	)

	var hashCtx context.Context
	var hashCancel context.CancelFunc

	// newBackup returns a Backup with the given labels and annotations
	newBackup := func(labels, annotations map[string]string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{
			Object: map[string]interface{}{
				fieldAPIVersion: backupAPIVersion,
				fieldKind:       backupKind,
				fieldMetadata: map[string]interface{}{
					fieldName: resourceName,
				},
				fieldSpec: map[string]interface{}{
					"note": "a",
				},
			},
		}
		u.SetLabels(labels)
		u.SetAnnotations(annotations)

		return u
	}

	// removePatch returns a driftExclusions patch removing path from any Backup
	removePatch := func(path string) []libsveltosv1beta1.Patch {
		return []libsveltosv1beta1.Patch{
			{
				Patch: fmt.Sprintf("- op: remove\n  path: %s", path),
				Target: &libsveltosv1beta1.PatchSelector{
					Group:   backupGroup,
					Version: backupVersion,
					Kind:    backupKind,
				},
			},
		}
	}

	hashOf := func(u *unstructured.Unstructured, patches []libsveltosv1beta1.Patch) []byte {
		manager, err := driftdetection.GetManager()
		Expect(err).To(BeNil())
		hash, err := driftdetection.UnstructuredHash(manager, u, patches)
		Expect(err).To(BeNil())
		Expect(hash).ToNot(BeNil())

		return hash
	}

	BeforeEach(func() {
		driftdetection.Reset()
		hashCtx, hashCancel = context.WithCancel(context.Background())

		logger := textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1)))
		Expect(driftdetection.InitializeManagerWithSkip(hashCtx, logger, testEnv.Config, testEnv.Config, testEnv.Client,
			scheme, randomString(), randomString(), randomString(), libsveltosv1beta1.ClusterTypeCapi, evaluateTimeout)).To(Succeed())
		manager, err := driftdetection.GetManager()
		Expect(err).To(BeNil())
		Eventually(manager.IsRemoteClientReady(), timeout, pollingInterval).Should(BeTrue())
	})

	AfterEach(func() {
		hashCancel()
	})

	It("ignores a change to an annotation excluded by a patch", func() {
		patches := removePatch("/metadata/annotations/example.com~1last-run")

		deployed := newBackup(nil, map[string]string{keepAnnotation: "x", lastRunAnnotation: "1"})
		changed := newBackup(nil, map[string]string{keepAnnotation: "x", lastRunAnnotation: "2"})

		Expect(hashOf(changed, patches)).To(Equal(hashOf(deployed, patches)))
	})

	It("ignores an excluded annotation that appears after the resource was deployed without it", func() {
		patches := removePatch("/metadata/annotations/example.com~1last-run")

		// Hash stored at deployment time: the annotation is absent, so the patch does not apply.
		// Once the annotation is the only one, removing it leaves an empty map which must hash as no annotations.
		deployed := newBackup(nil, nil)
		stamped := newBackup(nil, map[string]string{lastRunAnnotation: "1"})

		Expect(hashOf(stamped, patches)).To(Equal(hashOf(deployed, patches)))
	})

	It("still detects a change to an annotation that is not excluded", func() {
		patches := removePatch("/metadata/annotations/example.com~1last-run")

		deployed := newBackup(nil, map[string]string{keepAnnotation: "x"})
		changed := newBackup(nil, map[string]string{keepAnnotation: "y"})
		added := newBackup(nil, map[string]string{keepAnnotation: "x", "example.com/other": "z"})

		hash := hashOf(deployed, patches)
		Expect(hashOf(changed, patches)).ToNot(Equal(hash))
		Expect(hashOf(added, patches)).ToNot(Equal(hash))
	})

	It("ignores a change to a label excluded by a patch", func() {
		patches := removePatch("/metadata/labels/example.com~1last-run-label")

		deployed := newBackup(map[string]string{keepLabel: "x", lastRunLabel: "1"}, nil)
		changed := newBackup(map[string]string{keepLabel: "x", lastRunLabel: "2"}, nil)
		added := newBackup(map[string]string{keepLabel: "x"}, nil)

		hash := hashOf(deployed, patches)
		Expect(hashOf(changed, patches)).To(Equal(hash))
		Expect(hashOf(added, patches)).To(Equal(hash))
	})

	It("still detects a change to a label that is not excluded", func() {
		patches := removePatch("/metadata/labels/example.com~1last-run-label")

		deployed := newBackup(map[string]string{keepLabel: "x"}, nil)
		changed := newBackup(map[string]string{keepLabel: "y"}, nil)

		Expect(hashOf(changed, patches)).ToNot(Equal(hashOf(deployed, patches)))
	})

	It("does not ignore the annotation when no patch excludes it", func() {
		deployed := newBackup(nil, map[string]string{lastRunAnnotation: "1"})
		changed := newBackup(nil, map[string]string{lastRunAnnotation: "2"})

		Expect(hashOf(changed, nil)).ToNot(Equal(hashOf(deployed, nil)))
	})

	It("does not modify the resource it evaluates", func() {
		annotations := map[string]string{keepAnnotation: "x", lastRunAnnotation: "1"}
		u := newBackup(nil, annotations)

		hashOf(u, removePatch("/metadata/annotations/example.com~1last-run"))

		Expect(u.GetAnnotations()).To(Equal(annotations))
	})
})
