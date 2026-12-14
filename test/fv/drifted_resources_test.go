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

package fv_test

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

const (
	driftedNamePrefix = "drifted-"
	configMapKind     = "ConfigMap"
	configMapVersion  = "v1"
	dataKey           = "key"

	// A drift is only evaluated every few seconds, so a state that must hold is checked this long
	stableFor      = 10 * time.Second
	stablePolling  = 2 * time.Second
	driftedLimit   = libsveltosv1beta1.MaxDriftedResources
	oneMoreDrifted = driftedLimit + 1
)

// driftedResource is what these tests compare: which resource was reported as drifted and which
// feature deployed it.
type driftedResource struct {
	Kind      string
	Namespace string
	Name      string
	FeatureID libsveltosv1beta1.FeatureID
}

var _ = Describe("Drifted resources reported in ResourceSummary status", Label("FV"), func() {
	It("lists the resources that drifted and keeps listing them until the status is cleared", func() {
		namespace := createDriftNamespace()
		configMaps := createConfigMaps(namespace, 2)
		first, second := configMaps[0], configMaps[1]

		resourceSummary := createDriftResourceSummary(&libsveltosv1beta1.ResourceSummarySpec{
			Resources: []libsveltosv1beta1.Resource{toResource(first, false), toResource(second, false)},
		})
		waitForResourceHashes(resourceSummary, 2)

		By(fmt.Sprintf("Modify ConfigMap %s only", first.Name))
		modifyConfigMap(first)

		By("Only that ConfigMap is listed, with the time the drift was detected and no Helm chart")
		verifyDriftedResources(resourceSummary, configMapDrifted(first, libsveltosv1beta1.FeatureResources))
		current := getDriftResourceSummary(resourceSummary)
		Expect(current.Status.ResourcesChanged).To(BeTrue())
		Expect(current.Status.DriftedResourcesTruncated).To(BeFalse())
		Expect(current.Status.DriftedResources[0].Group).To(BeEmpty())
		Expect(current.Status.DriftedResources[0].DetectedTime.IsZero()).To(BeFalse())
		Expect(current.Status.DriftedResources[0].HelmChartRef).To(BeNil())

		By(fmt.Sprintf("Modify ConfigMap %s as well", second.Name))
		modifyConfigMap(second)
		verifyDriftedResources(resourceSummary,
			configMapDrifted(first, libsveltosv1beta1.FeatureResources),
			configMapDrifted(second, libsveltosv1beta1.FeatureResources))

		By(fmt.Sprintf("Modify ConfigMap %s again: it is not listed twice", first.Name))
		modifyConfigMap(first)
		Consistently(func() []driftedResource {
			return getDriftedResources(resourceSummary)
		}, stableFor, stablePolling).Should(ConsistOf(
			configMapDrifted(first, libsveltosv1beta1.FeatureResources),
			configMapDrifted(second, libsveltosv1beta1.FeatureResources)))

		By("Clear the status, as the consumer does once it has acted on it")
		clearDrift(resourceSummary)
		Expect(getDriftedResources(resourceSummary)).To(BeEmpty())

		By(fmt.Sprintf("Modify ConfigMap %s: only the new drift is listed", second.Name))
		modifyConfigMap(second)
		verifyDriftedResources(resourceSummary, configMapDrifted(second, libsveltosv1beta1.FeatureResources))
	})

	It("reports the Helm chart that a drifted resource was deployed by", func() {
		namespace := createDriftNamespace()
		configMaps := createConfigMaps(namespace, 2)
		first, second := configMaps[0], configMaps[1]

		chartA := newChartRef(namespace)
		chartB := newChartRef(namespace)
		resourceSummary := createDriftResourceSummary(&libsveltosv1beta1.ResourceSummarySpec{
			ChartResources: []libsveltosv1beta1.HelmResources{
				newHelmResources(chartA, first),
				newHelmResources(chartB, second),
			},
		})
		waitForHelmResourceHashes(resourceSummary, 2)

		By(fmt.Sprintf("Modify ConfigMap %s, deployed by chart %s", second.Name, chartB.ReleaseName))
		modifyConfigMap(second)

		By("Only that ConfigMap is listed, as deployed by Helm, with the chart it belongs to")
		verifyDriftedResources(resourceSummary, configMapDrifted(second, libsveltosv1beta1.FeatureHelm))
		current := getDriftResourceSummary(resourceSummary)
		Expect(current.Status.DriftedResources[0].HelmChartRef).ToNot(BeNil())
		Expect(*current.Status.DriftedResources[0].HelmChartRef).To(Equal(chartB))

		By("Only that chart is reported as drifted, and only the Helm resources are marked as changed")
		Expect(current.Status.DriftedHelmCharts).To(Equal([]libsveltosv1beta1.HelmChartRef{chartB}))
		Expect(current.Status.HelmResourcesChanged).To(BeTrue())
		Expect(current.Status.ResourcesChanged).To(BeFalse())
	})

	It("lists a resource that was deleted", func() {
		namespace := createDriftNamespace()
		configMaps := createConfigMaps(namespace, 1)
		configMap := configMaps[0]

		resourceSummary := createDriftResourceSummary(&libsveltosv1beta1.ResourceSummarySpec{
			Resources: []libsveltosv1beta1.Resource{toResource(configMap, false)},
		})
		waitForResourceHashes(resourceSummary, 1)

		By(fmt.Sprintf("Delete ConfigMap %s", configMap.Name))
		Expect(k8sClient.Delete(context.TODO(), configMap)).To(Succeed())

		verifyDriftedResources(resourceSummary, configMapDrifted(configMap, libsveltosv1beta1.FeatureResources))
	})

	It("does not list a resource ignored for configuration drift", func() {
		namespace := createDriftNamespace()
		configMaps := createConfigMaps(namespace, 2)
		ignored, tracked := configMaps[0], configMaps[1]

		resourceSummary := createDriftResourceSummary(&libsveltosv1beta1.ResourceSummarySpec{
			Resources: []libsveltosv1beta1.Resource{toResource(ignored, true), toResource(tracked, false)},
		})
		waitForResourceHashes(resourceSummary, 1)

		By(fmt.Sprintf("Modify the ignored ConfigMap %s and the tracked ConfigMap %s", ignored.Name, tracked.Name))
		modifyConfigMap(ignored)
		modifyConfigMap(tracked)

		By("Only the tracked ConfigMap is listed")
		verifyDriftedResources(resourceSummary, configMapDrifted(tracked, libsveltosv1beta1.FeatureResources))
		Consistently(func() []driftedResource {
			return getDriftedResources(resourceSummary)
		}, stableFor, stablePolling).Should(ConsistOf(configMapDrifted(tracked, libsveltosv1beta1.FeatureResources)))
	})

	It("lists at most the maximum number of resources and says when more drifted", func() {
		namespace := createDriftNamespace()
		configMaps := createConfigMaps(namespace, oneMoreDrifted)

		resources := make([]libsveltosv1beta1.Resource, len(configMaps))
		for i := range configMaps {
			resources[i] = toResource(configMaps[i], false)
		}
		resourceSummary := createDriftResourceSummary(&libsveltosv1beta1.ResourceSummarySpec{Resources: resources})
		waitForResourceHashes(resourceSummary, oneMoreDrifted)

		By(fmt.Sprintf("Modify all %d ConfigMaps, one more than the %d the status can list", oneMoreDrifted, driftedLimit))
		for i := range configMaps {
			modifyConfigMap(configMaps[i])
		}

		Eventually(func() bool {
			current, err := fetchDriftResourceSummary(resourceSummary)
			return err == nil &&
				len(current.Status.DriftedResources) == driftedLimit &&
				current.Status.DriftedResourcesTruncated
		}, timeout, pollingInterval).Should(BeTrue())

		By("The listed resources are all different")
		listed := getDriftedResources(resourceSummary)
		Expect(listed).To(HaveLen(driftedLimit))
		unique := map[driftedResource]bool{}
		for _, resource := range listed {
			unique[resource] = true
		}
		Expect(unique).To(HaveLen(driftedLimit))
	})
})

func createDriftNamespace() string {
	namespace := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: driftedNamePrefix + randomString()},
	}

	By(fmt.Sprintf("Create namespace %s", namespace.Name))
	Expect(k8sClient.Create(context.TODO(), namespace)).To(Succeed())
	DeferCleanup(func() {
		_ = k8sClient.Delete(context.TODO(), namespace)
	})

	return namespace.Name
}

func createConfigMaps(namespace string, count int) []*corev1.ConfigMap {
	configMaps := make([]*corev1.ConfigMap, count)
	for i := range configMaps {
		configMaps[i] = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: driftedNamePrefix + randomString()},
			Data:       map[string]string{dataKey: "original"},
		}
		Expect(k8sClient.Create(context.TODO(), configMaps[i])).To(Succeed())
	}

	By(fmt.Sprintf("Created %d ConfigMaps in namespace %s", count, namespace))
	return configMaps
}

func modifyConfigMap(configMap *corev1.ConfigMap) {
	Eventually(func() error {
		current := &corev1.ConfigMap{}
		err := k8sClient.Get(context.TODO(),
			types.NamespacedName{Namespace: configMap.Namespace, Name: configMap.Name}, current)
		if err != nil {
			return err
		}
		current.Data = map[string]string{dataKey: randomString()}
		return k8sClient.Update(context.TODO(), current)
	}, timeout, pollingInterval).Should(Succeed())
}

func toResource(configMap *corev1.ConfigMap, ignoreForConfigurationDrift bool) libsveltosv1beta1.Resource {
	return libsveltosv1beta1.Resource{
		Name:                        configMap.Name,
		Namespace:                   configMap.Namespace,
		Kind:                        configMapKind,
		Version:                     configMapVersion,
		IgnoreForConfigurationDrift: ignoreForConfigurationDrift,
	}
}

func configMapDrifted(configMap *corev1.ConfigMap, featureID libsveltosv1beta1.FeatureID) driftedResource {
	return driftedResource{
		Kind: configMapKind, Namespace: configMap.Namespace, Name: configMap.Name, FeatureID: featureID,
	}
}

func newChartRef(namespace string) libsveltosv1beta1.HelmChartRef {
	return libsveltosv1beta1.HelmChartRef{
		ChartName:        driftedNamePrefix + randomString(),
		ReleaseName:      driftedNamePrefix + randomString(),
		ReleaseNamespace: namespace,
	}
}

func newHelmResources(chart libsveltosv1beta1.HelmChartRef, configMap *corev1.ConfigMap,
) libsveltosv1beta1.HelmResources {

	return libsveltosv1beta1.HelmResources{
		ChartName:        chart.ChartName,
		ReleaseName:      chart.ReleaseName,
		ReleaseNamespace: chart.ReleaseNamespace,
		Resources: []libsveltosv1beta1.ResourceSummaryResource{
			{
				Name:      configMap.Name,
				Namespace: configMap.Namespace,
				Kind:      configMapKind,
				Version:   configMapVersion,
			},
		},
	}
}

func createDriftResourceSummary(spec *libsveltosv1beta1.ResourceSummarySpec) *libsveltosv1beta1.ResourceSummary {
	return createDriftResourceSummaryWithLabels(spec, nil)
}

func createDriftResourceSummaryWithLabels(spec *libsveltosv1beta1.ResourceSummarySpec, labels map[string]string,
) *libsveltosv1beta1.ResourceSummary {

	resourceSummary := &libsveltosv1beta1.ResourceSummary{
		ObjectMeta: metav1.ObjectMeta{Name: randomString(), Namespace: sveltosNamespace, Labels: labels},
		Spec:       *spec,
	}

	By(fmt.Sprintf("Create ResourceSummary %s/%s", resourceSummary.Namespace, resourceSummary.Name))
	Expect(k8sClient.Create(context.TODO(), resourceSummary)).To(Succeed())
	DeferCleanup(func() {
		_ = k8sClient.Delete(context.TODO(), resourceSummary)
	})

	return resourceSummary
}

func fetchDriftResourceSummary(resourceSummary *libsveltosv1beta1.ResourceSummary,
) (*libsveltosv1beta1.ResourceSummary, error) {

	current := &libsveltosv1beta1.ResourceSummary{}
	err := k8sClient.Get(context.TODO(),
		types.NamespacedName{Namespace: resourceSummary.Namespace, Name: resourceSummary.Name}, current)
	return current, err
}

func getDriftResourceSummary(resourceSummary *libsveltosv1beta1.ResourceSummary) *libsveltosv1beta1.ResourceSummary {
	current, err := fetchDriftResourceSummary(resourceSummary)
	Expect(err).To(BeNil())
	return current
}

// getDriftedResources returns the resources currently listed as drifted, nil if the status cannot be read.
func getDriftedResources(resourceSummary *libsveltosv1beta1.ResourceSummary) []driftedResource {
	current, err := fetchDriftResourceSummary(resourceSummary)
	if err != nil {
		return nil
	}

	resources := make([]driftedResource, len(current.Status.DriftedResources))
	for i := range current.Status.DriftedResources {
		drifted := &current.Status.DriftedResources[i]
		resources[i] = driftedResource{
			Kind: drifted.Kind, Namespace: drifted.Namespace, Name: drifted.Name, FeatureID: drifted.FeatureID,
		}
	}

	return resources
}

func verifyDriftedResources(resourceSummary *libsveltosv1beta1.ResourceSummary, expected ...driftedResource) {
	By(fmt.Sprintf("Verify ResourceSummary %s lists %d drifted resource(s)", resourceSummary.Name, len(expected)))

	Eventually(func() []driftedResource {
		return getDriftedResources(resourceSummary)
	}, timeout, pollingInterval).Should(ConsistOf(expected))
}

func waitForResourceHashes(resourceSummary *libsveltosv1beta1.ResourceSummary, count int) {
	By(fmt.Sprintf("Wait for ResourceSummary %s to track %d resource(s)", resourceSummary.Name, count))

	Eventually(func() int {
		current, err := fetchDriftResourceSummary(resourceSummary)
		if err != nil {
			return -1
		}
		return len(current.Status.ResourceHashes)
	}, timeout, pollingInterval).Should(Equal(count))
}

func waitForHelmResourceHashes(resourceSummary *libsveltosv1beta1.ResourceSummary, count int) {
	By(fmt.Sprintf("Wait for ResourceSummary %s to track %d Helm resource(s)", resourceSummary.Name, count))

	Eventually(func() int {
		current, err := fetchDriftResourceSummary(resourceSummary)
		if err != nil {
			return -1
		}
		return len(current.Status.HelmResourceHashes)
	}, timeout, pollingInterval).Should(Equal(count))
}

// clearDrift resets what a consumer resets once it has acted on a drift.
func clearDrift(resourceSummary *libsveltosv1beta1.ResourceSummary) {
	Eventually(func() error {
		current, err := fetchDriftResourceSummary(resourceSummary)
		if err != nil {
			return err
		}
		current.Status.ResourcesChanged = false
		current.Status.KustomizeResourcesChanged = false
		current.Status.HelmResourcesChanged = false
		current.Status.DriftedHelmCharts = nil
		current.Status.DriftedResources = nil
		current.Status.DriftedResourcesTruncated = false
		return k8sClient.Status().Update(context.TODO(), current)
	}, timeout, pollingInterval).Should(Succeed())
}
