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

package driftdetection

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
	"github.com/projectsveltos/libsveltos/lib/sveltos_upgrade"
)

// evaluateConfigurationDrift evaluates all resources awaiting evaluation for configuration drift
func (m *manager) evaluateConfigurationDrift(ctx context.Context, wg *sync.WaitGroup) {
	var once sync.Once

	for {
		select {
		case <-ctx.Done():
			m.log.V(logs.LogInfo).Info("Context canceled. Exiting evaluation.")
			return // Exit the goroutine
		default:
			// Sleep before next evaluation
			time.Sleep(m.interval)

			m.log.V(logs.LogDebug).Info("Evaluating Configuration drift")

			m.mu.Lock()
			// Get current queued resources
			resources := m.jobQueue.Items()
			// Reset current queue
			m.jobQueue = &libsveltosset.Set{}
			// Stop reflectors of GVKs which have not been tracked for a while
			m.cancelIdleWatchers()
			m.mu.Unlock()

			failedEvaluations := &libsveltosset.Set{}

			for i := range resources {
				logger := m.log.WithValues("resource", fmt.Sprintf("%s/%s", resources[i].Namespace, resources[i].Name))
				logger = logger.WithValues("gvk", resources[i].GroupVersionKind())
				logger.V(logs.LogDebug).Info("Evaluating resource for configuration drift")
				err := m.evaluateResource(ctx, &resources[i])
				if err != nil {
					logger.V(logs.LogInfo).Error(err, "failed to evaluate resource")
					failedEvaluations.Insert(&resources[i])
				}
			}

			// Re-queue all resources whose evaluation failed
			resources = failedEvaluations.Items()
			for i := range failedEvaluations.Items() {
				logger := m.log.WithValues("resource", fmt.Sprintf("%s/%s", resources[i].Namespace, resources[i].Name))
				logger = logger.WithValues("gvk", resources[i].GroupVersionKind())
				logger.V(logs.LogDebug).Info("requeuing resource for evaluation")
				m.mu.Lock()
				m.checkForConfigurationDrift(&resources[i])
				m.mu.Unlock()
			}

			once.Do(func() {
				wg.Done()
			})
		}
	}
}

// evaluateResource evaluates whether resource has drifted. If configuration drift is detected,
// request for Sveltos to reconcile is triggered.
func (m *manager) evaluateResource(ctx context.Context, resourceRef *corev1.ObjectReference) error {
	m.mu.RLock()
	hash, ok := m.resourceHashes[*resourceRef]
	m.mu.RUnlock()

	logger := m.log.WithValues("resource", fmt.Sprintf("%s/%s", resourceRef.Namespace, resourceRef.Name))
	logger = logger.WithValues("gvk", resourceRef.GroupVersionKind())

	if !ok {
		logger.V(logs.LogDebug).Info("resource is not tracked anymore")
		return nil
	}

	// m.remoteRestConfig always point to the managed cluster which is where resource currently examined resides
	u, err := getUnstructured(ctx, m.remoteRestConfig, resourceRef)
	if err != nil {
		if apierrors.IsNotFound(err) {
			logger.V(logs.LogInfo).Info("resource has been deleted. Request reconciliation.")
			m.updateResourceHash(resourceRef, nil)
			return m.requestReconciliations(ctx, resourceRef, nil)
		}
		if errors.Is(err, &meta.NoKindMatchError{}) {
			logger.V(logs.LogInfo).Info("CRD has been deleted. Request reconciliation.")
			m.updateResourceHash(resourceRef, nil)
			return m.requestReconciliations(ctx, resourceRef, nil)
		}
		return err
	}

	patches, err := m.getPatches(ctx, resourceRef)
	if err != nil {
		return err
	}

	currentHash, err := m.unstructuredHash(u, patches)
	if err != nil {
		return err
	}

	if !reflect.DeepEqual(hash, currentHash) {
		logger.V(logs.LogInfo).Info(fmt.Sprintf(
			"resource has been modified. Request reconciliation. Old %x -- Current %x",
			hash, currentHash))
		m.updateResourceHash(resourceRef, currentHash)
		return m.requestReconciliations(ctx, resourceRef, currentHash)
	}

	logger.V(logs.LogDebug).Info("no configuration drift detected.")
	return nil
}

func (m *manager) getResourceSummaries(resourceRef *corev1.ObjectReference) *libsveltosset.Set {
	m.mu.RLock()
	defer m.mu.RUnlock()

	rsList := &libsveltosset.Set{}

	resourceSummaries, ok := m.resources[*resourceRef]
	if ok {
		rsList.Append(resourceSummaries)
	}

	resourceSummaries, ok = m.helmResources[*resourceRef]
	if ok {
		rsList.Append(resourceSummaries)
	}

	resourceSummaries, ok = m.kustomizeResources[*resourceRef]
	if ok {
		rsList.Append(resourceSummaries)
	}

	return rsList
}

func (m *manager) getPatches(ctx context.Context, resourceRef *corev1.ObjectReference,
) ([]libsveltosv1beta1.Patch, error) {

	rs := m.getResourceSummaries(resourceRef)
	items := rs.Items()

	patches := make([]libsveltosv1beta1.Patch, 0)
	for i := range items {
		resourceSummaryRef := &items[i]
		resourceSummary := &libsveltosv1beta1.ResourceSummary{}
		err := m.Get(ctx,
			types.NamespacedName{Namespace: resourceSummaryRef.Namespace, Name: resourceSummaryRef.Name},
			resourceSummary)
		if err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			m.log.V(logs.LogInfo).Error(err, fmt.Sprintf("failed to get resourceSummary %s/%s",
				resourceSummaryRef.Namespace, resourceSummaryRef.Name))
			return nil, err
		}

		patches = append(patches, resourceSummary.Spec.Patches...)
	}

	return patches, nil
}

func (m *manager) updateResourceHash(resourceRef *corev1.ObjectReference, currentHash []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.resourceHashes[*resourceRef] = currentHash
}

func (m *manager) requestReconciliations(ctx context.Context, resourceRef *corev1.ObjectReference,
	currentHash []byte) error {

	resourceTypes := []ResourceType{Resource, HelmResource, KustomizeResource}

	for _, resourceType := range resourceTypes {
		var resourceSummaries []corev1.ObjectReference
		var ok bool
		var rsList *libsveltosset.Set
		switch resourceType {
		case Resource:
			m.mu.RLock() // Lock only if necessary (see point 4)
			rsList, ok = m.resources[*resourceRef]
			m.mu.RUnlock()
		case HelmResource:
			m.mu.RLock() // Lock only if necessary
			rsList, ok = m.helmResources[*resourceRef]
			m.mu.RUnlock()
		case KustomizeResource:
			m.mu.RLock() // Lock only if necessary
			rsList, ok = m.kustomizeResources[*resourceRef]
			m.mu.RUnlock()
		}
		if !ok {
			continue // Early return if not found
		}
		resourceSummaries = append(resourceSummaries, rsList.Items()...)

		for i := range resourceSummaries {
			l := m.log.WithValues("resourceSummary", fmt.Sprintf("%s/%s",
				resourceSummaries[i].Namespace, resourceSummaries[i].Name))
			l.V(logs.LogDebug).Info("create reconciliation request")

			if err := m.requestReconciliationForResourceSummary(ctx, &resourceSummaries[i], resourceRef,
				currentHash, resourceType); err != nil {
				return err
			}
		}
	}

	return nil
}

// requestReconciliationForResourceSummary fetches ResourceSummary. If found, it updates
// ResourceSummary Status by:
// - marking ResourceSummary for reconciliation (ResourcesChanged, KustomizeResourcesChanged or HelmResourcesChanged
// is set to true based on resourceType input arg);
// - ResourceHashes for resourceRef is updated with current hash.
// Input args:
// - resourceSummaryRef is reference to the ResourceSummary;
// - resourceRef is reference to resource which has drifted;
// - currentHash is current hash of the resource that has drifted;
func (m *manager) requestReconciliationForResourceSummary(ctx context.Context,
	resourceSummaryRef, resourceRef *corev1.ObjectReference,
	currentHash []byte, resourceType ResourceType) error {

	logger := m.log.WithValues("resourceSummary", fmt.Sprintf("%s/%s",
		resourceSummaryRef.Namespace, resourceSummaryRef.Name))
	logger.V(logs.LogDebug).Info("requesting reconciliation")

	// fetch ResourceSummary.
	// m.config always points to the cluster where drift-detection-manager is deployed.
	// ResourceSummary instances reside in the same cluster.
	u, err := getUnstructured(ctx, m.config, resourceSummaryRef)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// If not found, there is nothing to do.
			logger.V(logs.LogInfo).Info("resourceSummary not found")
			return nil
		}
		return err
	}

	if m.eventRecorder != nil && !reflect.ValueOf(m.eventRecorder).IsNil() {
		message := fmt.Sprintf("Potential configuration drift detected on resource: %s %s  %s/%s",
			resourceRef.APIVersion, resourceRef.Kind, resourceRef.Namespace, resourceRef.Name)
		m.eventRecorder.Eventf(u, nil, corev1.EventTypeNormal, "Sveltos", libsveltosv1beta1.ResourceSummaryKind, message)
	}

	// Convert unstructured to typed ResourceSummary
	unstructured := u.UnstructuredContent()
	var resourceSummary libsveltosv1beta1.ResourceSummary
	err = runtime.DefaultUnstructuredConverter.
		FromUnstructured(unstructured, &resourceSummary)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to convert unstructured to ResourceSummary")
		return err
	}

	// Mark resourceSummary for reconciliation
	var featureID libsveltosv1beta1.FeatureID
	var driftedChart *libsveltosv1beta1.HelmChartRef
	switch resourceType {
	case HelmResource:
		featureID = libsveltosv1beta1.FeatureHelm
		resourceSummary.Status.HelmResourcesChanged = true
		resourceSummary.Status.HelmResourceHashes, driftedChart = m.updateResourceSummaryWithHash(
			resourceSummary.Status.HelmResourceHashes, resourceRef, currentHash)
		resourceSummary.Status.DriftedHelmCharts = appendDriftedHelmChart(
			resourceSummary.Status.DriftedHelmCharts, driftedChart)
	case KustomizeResource:
		featureID = libsveltosv1beta1.FeatureKustomize
		resourceSummary.Status.KustomizeResourcesChanged = true
		resourceSummary.Status.KustomizeResourceHashes, _ = m.updateResourceSummaryWithHash(
			resourceSummary.Status.KustomizeResourceHashes, resourceRef, currentHash)
	case Resource:
		featureID = libsveltosv1beta1.FeatureResources
		resourceSummary.Status.ResourcesChanged = true
		resourceSummary.Status.ResourceHashes, _ = m.updateResourceSummaryWithHash(
			resourceSummary.Status.ResourceHashes, resourceRef, currentHash)
	}

	resourceSummary.Status.DriftedResources, resourceSummary.Status.DriftedResourcesTruncated = appendDriftedResource(
		resourceSummary.Status.DriftedResources, resourceSummary.Status.DriftedResourcesTruncated,
		newDriftedResource(resourceRef, featureID, driftedChart))

	return m.Status().Update(ctx, &resourceSummary)
}

// updateResourceSummaryWithHash finds, within resourceHashes, the entry matching resourceRef and
// updates its Hash. It also returns that entry's HelmChartRef (nil if not found, or not set, which
// is always the case for non-Helm resource types), so the caller can record which chart the drifted
// resource belongs to without a second lookup.
func (m *manager) updateResourceSummaryWithHash(resourceHashes []libsveltosv1beta1.ResourceHash,
	resourceRef *corev1.ObjectReference, currentHash []byte,
) ([]libsveltosv1beta1.ResourceHash, *libsveltosv1beta1.HelmChartRef) {

	var chartRef *libsveltosv1beta1.HelmChartRef
	for i := range resourceHashes {
		r := resourceHashes[i]
		objRef := m.getObjectRef(&r.Resource)
		if reflect.DeepEqual(objRef, resourceRef) {
			resourceHashes[i].Hash = hex.EncodeToString(currentHash)
			chartRef = resourceHashes[i].HelmChartRef
			break
		}
	}

	return resourceHashes, chartRef
}

// appendDriftedHelmChart appends chartRef to charts if not nil and not already present.
func appendDriftedHelmChart(charts []libsveltosv1beta1.HelmChartRef,
	chartRef *libsveltosv1beta1.HelmChartRef) []libsveltosv1beta1.HelmChartRef {

	if chartRef == nil {
		return charts
	}

	for i := range charts {
		if charts[i] == *chartRef {
			return charts
		}
	}

	return append(charts, *chartRef)
}

// newDriftedResource builds the DriftedResource entry for resourceRef. chartRef is the Helm
// release the resource was deployed by, nil unless featureID is Helm.
func newDriftedResource(resourceRef *corev1.ObjectReference, featureID libsveltosv1beta1.FeatureID,
	chartRef *libsveltosv1beta1.HelmChartRef) *libsveltosv1beta1.DriftedResource {

	return &libsveltosv1beta1.DriftedResource{
		Group:        schema.FromAPIVersionAndKind(resourceRef.APIVersion, resourceRef.Kind).Group,
		Kind:         resourceRef.Kind,
		Namespace:    resourceRef.Namespace,
		Name:         resourceRef.Name,
		FeatureID:    featureID,
		HelmChartRef: chartRef,
		DetectedTime: metav1.Now(),
	}
}

// appendDriftedResource adds drifted to resources unless the same resource, deployed by the same
// feature, is already listed. The list never grows past libsveltosv1beta1.MaxDriftedResources:
// once full, a new resource is not added and the returned truncated flag is set. truncated is
// returned unchanged otherwise, so a flag set earlier is kept.
func appendDriftedResource(resources []libsveltosv1beta1.DriftedResource, truncated bool,
	drifted *libsveltosv1beta1.DriftedResource) ([]libsveltosv1beta1.DriftedResource, bool) {

	for i := range resources {
		if resources[i].Group == drifted.Group && resources[i].Kind == drifted.Kind &&
			resources[i].Namespace == drifted.Namespace && resources[i].Name == drifted.Name &&
			resources[i].FeatureID == drifted.FeatureID {

			return resources, truncated
		}
	}

	if len(resources) >= libsveltosv1beta1.MaxDriftedResources {
		return resources, true
	}

	return append(resources, *drifted), truncated
}

func (m *manager) getObjectRef(resource *libsveltosv1beta1.Resource) *corev1.ObjectReference {
	gvk := schema.GroupVersionKind{
		Group:   resource.Group,
		Version: resource.Version,
		Kind:    resource.Kind,
	}

	apiVersion, _ := gvk.ToAPIVersionAndKind()

	return &corev1.ObjectReference{
		Kind:       resource.Kind,
		Namespace:  resource.Namespace,
		Name:       resource.Name,
		APIVersion: apiVersion,
	}
}

func (m *manager) storeVersionForCompatibilityChecks(ctx context.Context, version, clusterNamespace, clusterName string,
	clusterType libsveltosv1beta1.ClusterType, isAgentInMgmtMode bool, wg *sync.WaitGroup, logger logr.Logger) {

	wg.Wait() // Wait for ResourceSummary to be processed once

	m.log.V(logs.LogInfo).Info(fmt.Sprintf("store version %s for compatibility checks", version))
	for {
		err := sveltos_upgrade.StoreDriftDetectionVersion(ctx, m.Client, m.sveltosNamespace, version, clusterNamespace,
			clusterName, clusterType, isAgentInMgmtMode, logger)
		if err == nil {
			break
		}
		m.log.V(logs.LogInfo).Error(err, fmt.Sprintf("failed to store version %s for compatibility checks", version))
		time.Sleep(time.Second)
	}
}
