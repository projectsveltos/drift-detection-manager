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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gdexlab/go-render/render"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	memory "k8s.io/client-go/discovery/cached"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/dump"
	"sigs.k8s.io/controller-runtime/pkg/client"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/k8s_utils"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
	"github.com/projectsveltos/libsveltos/lib/patcher"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
	"github.com/projectsveltos/libsveltos/lib/sveltos_upgrade"
)

//+kubebuilder:rbac:groups="events.k8s.io",resources=events,verbs=create;update;patch

type ResourceType int

const (
	Resource ResourceType = iota
	KustomizeResource
	HelmResource
)

func (rt ResourceType) String() string {
	switch rt {
	case Resource:
		return "Resource"
	case KustomizeResource:
		return "KustomizeResource"
	case HelmResource:
		return "HelmResource"
	}
	return fmt.Sprintf("UnknownResourceType(%d)", rt)
}

var (
	getManagerLock  = &sync.Mutex{}
	managerInstance *manager

	// ErrOutOfWatchScope is returned by RegisterResource when namespace scoping is active
	// (see WatchScope) and the resource is namespaced but in
	// a namespace outside the configured set. It is never returned for a cluster-scoped
	// resource: see isWithinWatchScope, which always lets those through and leaves the decision
	// to real RBAC, since --watch-namespaces has nothing to say about a resource with no
	// namespace. Callers should treat this the same way they treat a not-found resource, not as
	// a failure.
	ErrOutOfWatchScope = errors.New("resource is outside the configured drift-detection watch scope")
)

// manager is used to detect configuration drift.
// - Manager is notified about any resource deployed by Sveltos (via RegisterResource method
// and the counterpart UnRegisterResource);
// - Manager starts a watcher for any GVK with at least a resource to watch (corresponding stops
// watcher when there are no more registered resources for a given GVK);
// - When a change happens in a register resource, manager understands if the change is a configuration
// drifit or not (only label/annotation/spec changes are considered configuration drift).
// - In case there is a configuration drift, manager updates ResourceSummary status to indicate that.
type manager struct {
	log logr.Logger

	// Those always point to the cluster where the drift-detection-manager is running
	client.Client
	config *rest.Config

	// If drift-detection-manager is running in the management cluster, this points to
	// the managed cluster
	remoteRestConfig *rest.Config

	scheme *runtime.Scheme

	sendUpdates      bool
	sveltosNamespace string
	clusterNamespace string
	clusterName      string
	clusterType      libsveltosv1beta1.ClusterType

	mu *sync.RWMutex

	// jobQueue contains name of all Resources instances that need to be evaluated
	// for drift
	jobQueue *libsveltosset.Set

	// interval is the interval at which queued resources are evaluated for configuration
	// drift
	interval time.Duration

	// Contains hash for a resource. This hash is used to detect where a configuration
	// drift has happened.
	// Set first time a resource starts being watched for change and any time a configuration
	// drift is detected and reported.
	resourceHashes map[corev1.ObjectReference][]byte

	// Key: resource to watch, Value: list of ResourceSummary referencing it
	resources map[corev1.ObjectReference]*libsveltosset.Set

	// Key: resource to watch, Value: list of ResourceSummary referencing it
	helmResources map[corev1.ObjectReference]*libsveltosset.Set

	// Key: resource to watch, Value: list of ResourceSummary referencing it
	kustomizeResources map[corev1.ObjectReference]*libsveltosset.Set

	// watchers keeps the reflectors currently running, one entry per (GVK, namespace) actually
	// being watched. Namespace is empty when scopedNamespaces is not configured (cluster-wide
	// watch, today's default behavior).
	// A reflector keeps running for idleWatcherTimeout after its GVK stops being tracked (see stopWatcher),
	// so that tracking the GVK again soon does not need to list all its instances once more.
	watchers map[watchKey]*runningWatcher

	// activeWatchers tracks if we actually want to process events for this (GVK, namespace)
	// right now
	activeWatchers map[watchKey]struct{}

	// idleWatcherTimeout is how long a reflector keeps running after its (GVK, namespace) stopped
	// being tracked. Once elapsed, cancelIdleWatchers stops it.
	idleWatcherTimeout time.Duration

	// watchScope, when active (see namespaceScopingActive), restricts drift-detection-manager
	// to watching namespaced resources only within the namespaces it includes. Cluster-scoped
	// resources have no namespace for this to apply to, so they're unaffected either way (see
	// isWithinWatchScope). Never nil: without a restriction it is the cluster-wide scope, which
	// watches everything.
	watchScope WatchScope

	// key: GVK, Value: list of tracked resources in that GVK
	// GVKs are all the ones to watch.
	gvkResources map[schema.GroupVersionKind]*libsveltosset.Set

	eventRecorder events.EventRecorder

	remoteMapper        meta.RESTMapper
	remoteDynamicClient dynamic.Interface
	remoteClientReady   bool
}

// ResourceTracker is what the ResourceSummary controller needs from a manager: to start and
// stop tracking resources for configuration drift.
type ResourceTracker interface {
	// RegisterResource requests the manager to track a resource for possible drift changes.
	// Returns the current hash of the resource.
	RegisterResource(ctx context.Context, resourceRef *corev1.ObjectReference, resourceType ResourceType,
		resourceSummary *libsveltosv1beta1.ResourceSummary) ([]byte, error)

	// UnRegisterResource requests the manager to stop tracking a resource on behalf of a
	// ResourceSummary.
	UnRegisterResource(resourceRef *corev1.ObjectReference, resourceType ResourceType,
		resourceSummary *libsveltosv1beta1.ResourceSummary) error

	// RequestReconciliation asks for the ResourceSummary instances tracking a resource to be
	// reconciled again.
	RequestReconciliation(ctx context.Context, resourceRef *corev1.ObjectReference) error
}

// ManagerParams are the parameters needed to create a manager.
type ManagerParams struct {
	// RemoteRestConfig points to the cluster hosting the resources to watch.
	RemoteRestConfig *rest.Config

	// Config and Client point to the cluster where drift-detection-manager is running.
	Config *rest.Config
	Client client.Client

	Scheme *runtime.Scheme

	SveltosNamespace string
	ClusterNamespace string
	ClusterName      string
	ClusterType      libsveltosv1beta1.ClusterType

	// Version is the version of drift-detection-manager, stored for compatibility checks.
	Version string

	IntervalInSecond int64

	// IsInMgmtCluster is true when drift-detection-manager runs in the management cluster
	// (agentless mode) and so serves a cluster other than the one it runs in.
	IsInMgmtCluster bool

	// SendUpdates is true when ResourceSummary updates are sent to the management cluster.
	SendUpdates bool

	EventRecorder events.EventRecorder

	// WatchScope, when not nil, restricts drift-detection-manager to watching only the
	// namespaces it includes (see the watchScope field). Nil keeps the default behavior: watch
	// everything, cluster-wide.
	WatchScope WatchScope
}

// InitializeManager initializes the process-wide manager, if not already initialized. It is
// used when one drift-detection-manager serves exactly one cluster. watchScope, when not nil,
// restricts drift-detection-manager to watching only the namespaces it includes (see the
// watchScope field). A nil watchScope watches everything, cluster-wide.
func InitializeManager(ctx context.Context, l logr.Logger, remoteRestConfig, config *rest.Config, c client.Client,
	scheme *runtime.Scheme, sveltosNamespace, clusterNamespace, clusterName, version string,
	clusterType libsveltosv1beta1.ClusterType, intervalInSecond int64, isInMgmtCluster, sendUpdates bool,
	er events.EventRecorder, watchScope WatchScope) error {

	getManagerLock.Lock()
	defer getManagerLock.Unlock()

	if managerInstance != nil {
		return nil
	}

	m, err := newManager(ctx, l, &ManagerParams{
		RemoteRestConfig: remoteRestConfig, Config: config, Client: c, Scheme: scheme,
		SveltosNamespace: sveltosNamespace, ClusterNamespace: clusterNamespace, ClusterName: clusterName,
		ClusterType: clusterType, Version: version, IntervalInSecond: intervalInSecond,
		IsInMgmtCluster: isInMgmtCluster, SendUpdates: sendUpdates, EventRecorder: er,
		WatchScope: watchScope,
	})
	if err != nil {
		return err
	}

	managerInstance = m
	return nil
}

// NewManager creates a manager that is not shared with anything else in the process. It is used
// when one drift-detection-manager serves several clusters: each cluster has its own manager
// (own watchers, own resource maps), stopped by canceling ctx.
func NewManager(ctx context.Context, l logr.Logger, params *ManagerParams) (ResourceTracker, error) {
	return newManager(ctx, l, params)
}

func newManager(ctx context.Context, l logr.Logger, params *ManagerParams) (*manager, error) {
	l.V(logs.LogInfo).Info("Creating manager now.")
	m := &manager{
		log: l, Client: params.Client, config: params.Config,
		remoteRestConfig: params.RemoteRestConfig, scheme: params.Scheme,
	}
	m.jobQueue = &libsveltosset.Set{}
	m.mu = &sync.RWMutex{}

	m.interval = time.Duration(params.IntervalInSecond) * time.Second

	m.watchers = make(map[watchKey]*runningWatcher)
	m.activeWatchers = make(map[watchKey]struct{})
	m.idleWatcherTimeout = defaultIdleWatcherTimeout
	m.watchScope = params.WatchScope
	if m.watchScope == nil {
		m.watchScope = clusterWideScope{}
	}

	m.sendUpdates = params.SendUpdates

	m.sveltosNamespace = params.SveltosNamespace
	m.clusterNamespace = params.ClusterNamespace
	m.clusterName = params.ClusterName
	m.clusterType = params.ClusterType

	m.resourceHashes = make(map[corev1.ObjectReference][]byte)
	m.resources = make(map[corev1.ObjectReference]*libsveltosset.Set)
	m.helmResources = make(map[corev1.ObjectReference]*libsveltosset.Set)
	m.kustomizeResources = make(map[corev1.ObjectReference]*libsveltosset.Set)
	m.gvkResources = make(map[schema.GroupVersionKind]*libsveltosset.Set)
	m.remoteClientReady = false
	m.eventRecorder = params.EventRecorder

	go m.initializeRemoteClients(ctx)

	if err := m.readResourceSummaries(ctx, params.IsInMgmtCluster); err != nil {
		return nil, err
	}

	var wg sync.WaitGroup
	wg.Add(1)

	go m.evaluateConfigurationDrift(ctx, &wg)

	go m.storeVersionForCompatibilityChecks(ctx, params.Version, params.ClusterNamespace, params.ClusterName,
		params.ClusterType, params.IsInMgmtCluster, &wg, l)

	return m, nil
}

// GetManager returns the manager instance implementing the ClassifierInterface.
// Returns nil if manager has not been initialized yet
func GetManager() (*manager, error) {
	getManagerLock.Lock()
	defer getManagerLock.Unlock()
	if managerInstance != nil {
		return managerInstance, nil
	}
	return nil, fmt.Errorf("manager not initialized yet")
}

func (m *manager) Reset() {
	getManagerLock.Lock()
	defer getManagerLock.Unlock()
	managerInstance = nil
}

// RegisterResource requests manager to track a resource for possible drift changes.
// isHelmResource indicates whether such resource is deployed by Sveltos because of an helm chart
// (other reason Sveltos deploys a resource is because of referenced ConfigMaps/Secrets)
// Returns resource current hash or an error if any occurs.
func (m *manager) RegisterResource(ctx context.Context, resourceRef *corev1.ObjectReference, resourceType ResourceType,
	resourceSummary *libsveltosv1beta1.ResourceSummary) ([]byte, error) {

	requestor, err := GetObjectReference(m.scheme, resourceSummary)
	if err != nil {
		return nil, err
	}

	logger := m.log.WithValues("resource", fmt.Sprintf("%s/%s", resourceRef.Namespace, resourceRef.Name))
	logger = logger.WithValues("gvk", resourceRef.GroupVersionKind().String())
	logger = logger.WithValues("requestor", requestor.Name)

	logger.V(logs.LogDebug).Info("track resource")

	m.mu.Lock()
	defer m.mu.Unlock()

	inScope, err := m.isWithinWatchScope(resourceRef.GroupVersionKind(), resourceRef.Namespace)
	if err != nil {
		return nil, err
	}
	if !inScope {
		logger.V(logs.LogInfo).Info("resource is outside the configured watch scope, not tracking")
		return nil, ErrOutOfWatchScope
	}

	if err := m.updateGVKMapAndStartWatcher(ctx, resourceRef); err != nil {
		return nil, err
	}

	m.trackResource(resourceRef, resourceType, requestor)

	v, ok := m.resourceHashes[*resourceRef]
	if ok {
		return v, nil
	}

	u, err := getUnstructured(ctx, m.remoteRestConfig, resourceRef)
	if err != nil {
		return nil, err
	}

	currentHash, err := m.unstructuredHash(u, resourceSummary.Spec.Patches)
	if err != nil {
		return nil, err
	}

	hashCopy := make([]byte, len(currentHash))
	copy(hashCopy, currentHash)

	m.resourceHashes[*resourceRef] = hashCopy
	return currentHash, nil
}

// RequestReconciliation asks Sveltos to redeploy resourceRef. Intended for a caller that just
// found resourceRef missing despite it being listed in a ResourceSummary: by the time a resource
// appears there, addon-controller has already deployed it successfully, so a resource missing at
// that point is drift, not "not yet deployed" -- the same conclusion evaluateResource already
// reaches for a resource it finds missing after having tracked it successfully once.
//
// Must be called without holding m.mu: it is intended for a caller like RegisterResource that
// found resourceRef missing on first registration, called after RegisterResource has already
// returned (and released m.mu), not from within it.
func (m *manager) RequestReconciliation(ctx context.Context, resourceRef *corev1.ObjectReference) error {
	return m.requestReconciliations(ctx, resourceRef, nil)
}

func (m *manager) UnRegisterResource(resourceRef *corev1.ObjectReference, resourceType ResourceType,
	resourceSummary *libsveltosv1beta1.ResourceSummary) error {

	requestor, err := GetObjectReference(m.scheme, resourceSummary)
	if err != nil {
		return err
	}

	logger := m.log.WithValues("resource", fmt.Sprintf("%s/%s", resourceRef.Namespace, resourceRef.Name))
	logger = logger.WithValues("gvk", resourceRef.GroupVersionKind().String())
	logger = logger.WithValues("requestor", requestor.Name)

	logger.V(logs.LogDebug).Info("stop tracking resource")

	m.mu.Lock()
	defer m.mu.Unlock()

	switch resourceType {
	case HelmResource:
		if _, ok := m.helmResources[*resourceRef]; !ok {
			return nil
		}
		m.helmResources[*resourceRef].Erase(requestor)
		if m.helmResources[*resourceRef].Len() == 0 {
			delete(m.helmResources, *resourceRef)
		}
	case KustomizeResource:
		if _, ok := m.kustomizeResources[*resourceRef]; !ok {
			return nil
		}
		m.kustomizeResources[*resourceRef].Erase(requestor)
		if m.kustomizeResources[*resourceRef].Len() == 0 {
			delete(m.kustomizeResources, *resourceRef)
		}
	case Resource:
		if _, ok := m.resources[*resourceRef]; !ok {
			return nil
		}
		m.resources[*resourceRef].Erase(requestor)
		if m.resources[*resourceRef].Len() == 0 {
			delete(m.resources, *resourceRef)
		}
	}

	// check if resource is not tracked anymore
	if !m.stillTrackingResource(resourceRef) {
		logger.V(logs.LogInfo).Info("not tracked anymore")
		m.stopTrackingResource(resourceRef)
	}

	return nil
}

func (m *manager) trackResource(resourceRef *corev1.ObjectReference, resourceType ResourceType,
	requestor *corev1.ObjectReference) {

	switch resourceType {
	case HelmResource:
		if _, ok := m.helmResources[*resourceRef]; !ok {
			m.helmResources[*resourceRef] = &libsveltosset.Set{}
		}
		m.helmResources[*resourceRef].Insert(requestor)
		return
	case KustomizeResource:
		if _, ok := m.kustomizeResources[*resourceRef]; !ok {
			m.kustomizeResources[*resourceRef] = &libsveltosset.Set{}
		}
		m.kustomizeResources[*resourceRef].Insert(requestor)
	case Resource:
		if _, ok := m.resources[*resourceRef]; !ok {
			m.resources[*resourceRef] = &libsveltosset.Set{}
		}
		m.resources[*resourceRef].Insert(requestor)
	}
}

// initializeRemoteClients handles the setup with a fixed 5-second retry loop.
func (m *manager) initializeRemoteClients(ctx context.Context) {
	m.log.V(logs.LogInfo).Info("starting remote client initialization loop")

	err := m.tryInitialize()
	if err == nil {
		m.log.V(logs.LogInfo).Info("successfully initialized remote discovery and dynamic client")
		return
	}

	const interval = 5 * time.Second
	for {
		err := m.tryInitialize()
		if err == nil {
			m.log.V(logs.LogInfo).Info("successfully initialized remote discovery and dynamic client")
			return
		}

		m.log.V(logs.LogInfo).Error(err, "failed to initialize remote client, will retry in 5 seconds")

		select {
		case <-ctx.Done():
			m.log.V(logs.LogInfo).Info("stopping remote client initialization: context canceled")
			return
		case <-time.After(interval):
		}
	}
}

func (m *manager) tryInitialize() error {
	dc, err := discovery.NewDiscoveryClientForConfig(m.remoteRestConfig)
	if err != nil {
		return fmt.Errorf("discovery client error: %w", err)
	}

	mapper := restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(dc))

	dClient, err := dynamic.NewForConfig(m.remoteRestConfig)
	if err != nil {
		return fmt.Errorf("dynamic client error: %w", err)
	}

	m.mu.Lock()
	m.remoteMapper = mapper
	m.remoteDynamicClient = dClient
	m.remoteClientReady = true
	m.mu.Unlock()
	return nil
}

// stillTrackingResource returns true if resource is still
// being tracked. False otherwise
func (m *manager) stillTrackingResource(resourceRef *corev1.ObjectReference) bool {
	if _, ok := m.helmResources[*resourceRef]; ok {
		return true
	}

	if _, ok := m.kustomizeResources[*resourceRef]; ok {
		return true
	}

	_, ok := m.resources[*resourceRef]
	return ok
}

// stopTrackingResource stops tracking a resource.
// If no other resource of the same GVK is being tracked, GVK watcher is also stopped
func (m *manager) stopTrackingResource(resourceRef *corev1.ObjectReference) {
	delete(m.resourceHashes, *resourceRef)

	gvk := resourceRef.GroupVersionKind()
	if _, ok := m.gvkResources[gvk]; ok {
		m.gvkResources[gvk].Erase(resourceRef)
		if m.gvkResources[gvk].Len() == 0 {
			logger := m.log.WithValues("gvk", gvk.String())
			logger.V(logs.LogInfo).Info("stop tracking gvk")
			delete(m.gvkResources, gvk)
			m.stopWatcher(gvk)
		}
	}
}

// isWithinWatchScope reports whether gvk/namespace fall inside the configured watch scope.
// Caller must hold m.mu.
//
// When the scope is not active (the default, see WatchScope), everything is in scope: the
// restriction simply isn't applied, watches proceed cluster-wide.
//
// When it's active: a namespaced resource is in scope only if the scope includes its
// namespace. A cluster-scoped resource (CustomResourceDefinitions included) has no namespace
// for the restriction to apply to in the first place, so it's always in scope here; whether
// it's actually watchable is left entirely to the real RBAC: the configured credential might
// grant some cluster-scoped access alongside the namespaced restriction, and there's no
// reason to preemptively refuse that. A credential that doesn't grant it 403s on the watch
// attempt, the same outcome as for any other resource kind it lacks access to.
func (m *manager) isWithinWatchScope(gvk schema.GroupVersionKind, namespace string) (bool, error) {
	if !m.namespaceScopingActive() {
		return true, nil
	}

	if !m.remoteClientReady {
		return false, fmt.Errorf("manager remote dynamic client not ready yet")
	}

	mapping, err := m.restMapping(&gvk)
	if err != nil {
		return false, err
	}

	if mapping.Scope.Name() != meta.RESTScopeNameNamespace {
		return true, nil
	}

	return m.watchScope.Includes(namespace), nil
}

// restMapping resolves gvk's REST mapping, resetting the cached remoteMapper and retrying once
// if the first lookup comes back with no match -- for example because gvk's CRD was installed
// after this manager started, so the mapper's discovery cache predates it. Without this, such a
// kind would never become watchable until the pod restarts and rebuilds the mapper from scratch.
func (m *manager) restMapping(gvk *schema.GroupVersionKind) (*meta.RESTMapping, error) {
	mapping, err := m.remoteMapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err == nil {
		return mapping, nil
	}

	if !errors.Is(err, &meta.NoKindMatchError{}) {
		return nil, err
	}

	resettable, ok := m.remoteMapper.(*restmapper.DeferredDiscoveryRESTMapper)
	if !ok {
		return nil, err
	}
	resettable.Reset()

	return m.remoteMapper.RESTMapping(gvk.GroupKind(), gvk.Version)
}

// namespaceScopingActive reports whether namespace-scoped watch mode is actually in effect
// right now, as decided by the WatchScope. Both isWithinWatchScope
// (the accept/reject decision) and updateGVKMapAndStartWatcher (the watcher's namespace) must
// agree on this: they used to check it separately and drifted. Caller must hold m.mu.
func (m *manager) namespaceScopingActive() bool {
	return m.watchScope.Active()
}

// updateGVKMapAndStartWatcher updates gvkResources map, and starts a watcher for resourceRef's
// GVK if one for its namespace isn't already running (startWatcher itself is idempotent, so
// this can be called unconditionally rather than only the first time a GVK is seen).
func (m *manager) updateGVKMapAndStartWatcher(ctx context.Context, resourceRef *corev1.ObjectReference) error {
	gvk := resourceRef.GroupVersionKind()

	if _, ok := m.gvkResources[gvk]; !ok {
		m.gvkResources[gvk] = &libsveltosset.Set{}
	}
	m.gvkResources[gvk].Insert(resourceRef)

	// isWithinWatchScope already validated this resource above in RegisterResource using the
	// same namespaceScopingActive() check, so when it's true here resourceRef.Namespace is
	// always one of the included namespaces. When it's false, watch cluster-wide (empty
	// namespace).
	watchNamespace := ""
	if m.namespaceScopingActive() {
		watchNamespace = resourceRef.Namespace
	}

	return m.startWatcher(ctx, &gvk, watchNamespace)
}

func getUnstructured(ctx context.Context, config *rest.Config, resourceRef *corev1.ObjectReference,
) (*unstructured.Unstructured, error) {

	gvk := resourceRef.GroupVersionKind()

	dr, err := k8s_utils.GetDynamicResourceInterface(config, gvk, resourceRef.Namespace)
	if err != nil {
		return nil, err
	}

	u, err := dr.Get(ctx, resourceRef.Name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}

	return u, nil
}

func getSortedKeys(inputMap map[string]interface{}) []string {
	keys := make([]string, 0, len(inputMap))
	for k := range inputMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	return keys
}

const (
	// legacyLastUsedLabel is added by kube-apiserver to a kubernetes.io/service-account-token Secret the first
	// time its token is used, and updated afterwards. Nobody modified the resource, so it is not a configuration drift.
	legacyLastUsedLabel = "kubernetes.io/legacy-token-last-used"
)

// labelsForHash returns the labels of u to consider when evaluating configuration drift.
// Labels set by kube-apiserver on its own (legacyLastUsedLabel) are left out. A resource whose only label
// is one of those is treated as a resource with no labels.
// Resources not carrying any of those labels are returned untouched, so their hash does not change.
func labelsForHash(u *unstructured.Unstructured) map[string]string {
	labels := u.GetLabels()
	if _, ok := labels[legacyLastUsedLabel]; !ok {
		return labels
	}

	delete(labels, legacyLastUsedLabel)
	if len(labels) == 0 {
		return nil
	}

	return labels
}

// unstructuredHash returns hash considering *only*:
// - labels from metadata (but not the ones kube-apiserver sets on its own, see labelsForHash)
// - annotations from metadata (but not in ConfigMap, see below)
// - any content but metadata and status
// Patches (driftExclusions) are applied first, so they can exclude a path anywhere in the resource,
// including a label or an annotation.
// Annotations are not considered in ConfigMap: they are used for leader-election so frequently change.
func (m *manager) unstructuredHash(u *unstructured.Unstructured, patches []libsveltosv1beta1.Patch) (hash []byte, err error) {
	h := sha256.New()
	var config string

	patched := u
	if len(patches) > 0 {
		p := &patcher.CustomPatchPostRenderer{Patches: patches}
		u_slice, err := p.RunUnstructured([]*unstructured.Unstructured{u})
		if err != nil {
			return nil, err
		}
		patched = u_slice[0]
	}

	// An empty map is the same as no map: a patch removing the last label/annotation leaves an empty map
	labels := labelsForHash(patched)
	if len(labels) > 0 {
		config += render.AsCode(labels)
	}

	if patched.GroupVersionKind().Kind != "ConfigMap" {
		// In ConfigMap annotations are used for leader-election info
		// so frequently change. Ignore those to avoid continuous up reconciliation
		annotations := patched.GetAnnotations()
		if len(annotations) > 0 {
			config += render.AsCode(annotations)
		}
	}

	content := patched.UnstructuredContent()
	sortedKeys := getSortedKeys(content)

	for _, k := range sortedKeys {
		if k != "metadata" && k != "status" {
			config += render.AsCode(dump.ForHash(content[k]))
		}
	}

	h.Write([]byte(config))
	return h.Sum(nil), nil
}

// checkForConfigurationDrift queue resource to be evaluated for configuration drift
func (m *manager) checkForConfigurationDrift(resourceRef *corev1.ObjectReference) {
	m.jobQueue.Insert(resourceRef)
}

// readResourceSummaries reads all ResourceSummary and rebuilds internal maps.
// When resourceSummary instances are later on processed, watchers are started and all existing
// resources are evaluated.
// ResourceSummary reconciliations are all postponed till manager is initialized and this
// method is part of manager initialization
func (m *manager) readResourceSummaries(ctx context.Context, isInMgmtCluster bool) error {
	listOptions := []client.ListOption{}

	if isInMgmtCluster {
		// If running in mgmt cluster, only fetch the ResourceSummary for this cluster
		listOptions = append(listOptions,
			client.MatchingLabels{
				sveltos_upgrade.ClusterNameLabel: m.clusterName,
				sveltos_upgrade.ClusterTypeLabel: strings.ToLower(string(m.clusterType)),
			},
			client.InNamespace(m.clusterNamespace),
		)
	}

	list := &libsveltosv1beta1.ResourceSummaryList{}

	// manager client always points to the cluster where drift-detection is running which is also
	// the cluster where the ResourceSummary instance resides
	if err := m.List(ctx, list, listOptions...); err != nil {
		return err
	}

	for i := range list.Items {
		resourceSummary := list.Items[i]
		if !resourceSummary.DeletionTimestamp.IsZero() {
			continue
		}
		if err := m.readResourceSummary(&resourceSummary); err != nil {
			return err
		}
	}

	return nil
}

func (m *manager) readResourceSummary(resourceSummary *libsveltosv1beta1.ResourceSummary,
) error {

	if err := m.processResourceHashes(resourceSummary.Status.ResourceHashes); err != nil {
		return err
	}

	if err := m.processResourceHashes(resourceSummary.Status.KustomizeResourceHashes); err != nil {
		return err
	}

	if err := m.processResourceHashes(resourceSummary.Status.HelmResourceHashes); err != nil {
		return err
	}

	return nil
}

func (m *manager) processResourceHashes(resourceHashes []libsveltosv1beta1.ResourceHash) error {
	for i := range resourceHashes {
		resource := resourceHashes[i].Resource
		if resource.IgnoreForConfigurationDrift {
			continue
		}

		resourceRef := m.getObjectRef(&resource)
		lastKnownHash, err := hex.DecodeString(resourceHashes[i].Hash)
		if err != nil {
			m.log.V(logs.LogInfo).Error(err, "failed to decode")
			lastKnownHash = nil
		}

		// Override with last known hash
		m.resourceHashes[*resourceRef] = lastKnownHash
	}

	return nil
}

// GetObjectReference returns a corev1.ObjectReference
func GetObjectReference(scheme *runtime.Scheme, obj client.Object) (*corev1.ObjectReference, error) {
	if err := addTypeInformationToObject(scheme, obj); err != nil {
		return nil, err
	}

	gvk := obj.GetObjectKind().GroupVersionKind()
	apiVersion, kind := gvk.ToAPIVersionAndKind()

	return &corev1.ObjectReference{
		Namespace:  obj.GetNamespace(),
		Name:       obj.GetName(),
		Kind:       kind,
		APIVersion: apiVersion,
	}, nil
}

func addTypeInformationToObject(scheme *runtime.Scheme, obj client.Object) error {
	gvks, _, err := scheme.ObjectKinds(obj)
	if err != nil {
		return fmt.Errorf("cannot determine GVK for %T: %w", obj, err)
	}

	for _, gvk := range gvks {
		if gvk.Kind == "" {
			continue
		}
		if gvk.Version == "" || gvk.Version == runtime.APIVersionInternal {
			continue
		}
		obj.GetObjectKind().SetGroupVersionKind(gvk)
		break
	}
	return nil
}
