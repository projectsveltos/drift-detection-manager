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
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/go-logr/logr"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
)

func Reset() {
	managerInstance = nil
}

func (m *manager) GetResources() map[corev1.ObjectReference]*libsveltosset.Set {
	return m.resources
}

func (m *manager) AddResource(resource, requestor *corev1.ObjectReference) {
	m.resources[*resource] = &libsveltosset.Set{}
	m.resources[*resource].Insert(requestor)
}

func (m *manager) GetHelmResources() map[corev1.ObjectReference]*libsveltosset.Set {
	return m.helmResources
}

func (m *manager) GetKustomizeResources() map[corev1.ObjectReference]*libsveltosset.Set {
	return m.kustomizeResources
}

func (m *manager) AddKustomizeResource(resource, requestor *corev1.ObjectReference) {
	m.kustomizeResources[*resource] = &libsveltosset.Set{}
	m.kustomizeResources[*resource].Insert(requestor)
}

func (m *manager) GetResourceHashes() map[corev1.ObjectReference][]byte {
	return m.resourceHashes
}

func (m *manager) SetResourceHashes(resource *corev1.ObjectReference, hash []byte) {
	m.resourceHashes[*resource] = hash
}

// GetWatchers returns the set of GVKs with at least one active watcher, regardless of how many
// namespace-scoped watchers exist per GVK. Existing tests only ever run unscoped (a single
// cluster-wide watcher per GVK, keyed by the empty namespace), so this flattened view keeps
// them working unchanged. Namespace-scoped tests should use GetWatchersDetailed instead.
func (m *manager) GetWatchers() map[schema.GroupVersionKind]struct{} {
	result := make(map[schema.GroupVersionKind]struct{})
	for key := range m.activeWatchers {
		result[key.GVK] = struct{}{}
	}
	return result
}

// WatchKey is an alias for the unexported watchKey type, so external test files can construct
// one directly.
type WatchKey = watchKey

// GetWatchersDetailed returns the full (GVK, namespace) keyed view of active watchers, for
// namespace-scoped-mode tests that need to assert on which specific namespaces got a watcher.
func (m *manager) GetWatchersDetailed() map[watchKey]struct{} {
	return m.activeWatchers
}

// GetRunningWatchers returns, for each (GVK, namespace) with a reflector currently running, a channel
// which is closed once that reflector has stopped. Unlike GetWatchers, it includes reflectors of GVKs
// which are not tracked anymore but are kept running for idleWatcherTimeout.
func (m *manager) GetRunningWatchers() map[watchKey]<-chan struct{} {
	result := make(map[watchKey]<-chan struct{}, len(m.watchers))
	for key, w := range m.watchers {
		result[key] = w.stopped
	}
	return result
}

// SetIdleWatcherTimeout sets how long a reflector keeps running after its GVK stopped being tracked.
func (m *manager) SetIdleWatcherTimeout(timeout time.Duration) {
	m.idleWatcherTimeout = timeout
}

// CancelIdleWatchers stops the reflectors of GVKs which have not been tracked for longer than the
// idle timeout. In production the evaluation loop does this.
func (m *manager) CancelIdleWatchers() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cancelIdleWatchers()
}

// TestWatchScope is a WatchScope for tests: it includes the given namespaces and can be
// switched on and off, the way a license check switches a real scope.
type TestWatchScope struct {
	namespaces map[string]struct{}
	active     atomic.Bool
}

// Active implements WatchScope.
func (s *TestWatchScope) Active() bool { return s.active.Load() }

// Includes implements WatchScope.
func (s *TestWatchScope) Includes(namespace string) bool {
	_, ok := s.namespaces[namespace]
	return ok
}

// SetActive switches the restriction on or off.
func (s *TestWatchScope) SetActive(active bool) { s.active.Store(active) }

// SetScopedNamespaces configures namespace-scoped watch mode for tests, the same as passing a
// WatchScope including namespaces to InitializeManager. The returned scope starts active.
func (m *manager) SetScopedNamespaces(namespaces []string) *TestWatchScope {
	scope := &TestWatchScope{namespaces: make(map[string]struct{}, len(namespaces))}
	for _, ns := range namespaces {
		scope.namespaces[ns] = struct{}{}
	}
	scope.active.Store(true)
	m.watchScope = scope
	return scope
}

func (m *manager) GetGVKResources() map[schema.GroupVersionKind]*libsveltosset.Set {
	return m.gvkResources
}

func (m *manager) GetJobQueue() *libsveltosset.Set {
	return m.jobQueue
}

func (m *manager) IsRemoteClientReady() bool {
	return m.remoteClientReady
}

// SetRemoteMapper overrides the manager's remoteMapper, for tests that need to control exactly
// what the mapper knows about (e.g. simulating a CRD installed after startup).
func (m *manager) SetRemoteMapper(mapper RemoteRESTMapper) {
	m.remoteMapper = mapper
}

// RemoteRESTMapper is what the manager uses to map the kinds it watches to REST resources.
type RemoteRESTMapper = remoteRESTMapper

// GroupVersionDiscoverer is what the mapper of the managed cluster needs from a discovery client.
type GroupVersionDiscoverer = groupVersionDiscoverer

// NewGroupVersionMapper returns the mapper the manager uses for a managed cluster, backed by
// discovery.
func NewGroupVersionMapper(discovery GroupVersionDiscoverer) RemoteRESTMapper {
	return newGroupVersionMapper(discovery)
}

// IsWithinWatchScope calls isWithinWatchScope under the manager lock, since that method
// documents requiring it and real callers (RegisterResource) always hold it already.
func (m *manager) IsWithinWatchScope(gvk schema.GroupVersionKind, namespace string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.isWithinWatchScope(gvk, namespace)
}

var (
	React                                   = (*manager).react
	UnstructuredHash                        = (*manager).unstructuredHash
	EvaluateResource                        = (*manager).evaluateResource
	RequestReconciliationForResourceSummary = (*manager).requestReconciliationForResourceSummary
	ReadResourceSummaries                   = (*manager).readResourceSummaries
	RestMapping                             = (*manager).restMapping

	AppendDriftedResource = appendDriftedResource
	NewDriftedResource    = newDriftedResource

	GetUnstructured = getUnstructured

	NewManagerForTest = newManager
)

// InitializeManager initializes a manager
func InitializeManagerWithSkip(ctx context.Context, l logr.Logger, remoteRestConfig, config *rest.Config, c client.Client,
	scheme *runtime.Scheme, clusterNamespace, clusterName, version string, clusterType libsveltosv1beta1.ClusterType,
	intervalInSecond int64) error {

	if managerInstance == nil {
		getManagerLock.Lock()
		defer getManagerLock.Unlock()
		if managerInstance == nil {
			l.V(logs.LogInfo).Info("Creating manager now.")
			managerInstance = &manager{
				log: l, Client: c, config: config,
				remoteRestConfig: remoteRestConfig, scheme: scheme,
			}
			managerInstance.jobQueue = &libsveltosset.Set{}
			managerInstance.mu = &sync.RWMutex{}

			managerInstance.interval = time.Duration(intervalInSecond) * time.Second

			managerInstance.watchers = make(map[watchKey]*runningWatcher)
			managerInstance.activeWatchers = make(map[watchKey]struct{})
			managerInstance.idleWatcherTimeout = defaultIdleWatcherTimeout
			managerInstance.watchScope = clusterWideScope{}

			managerInstance.clusterNamespace = clusterNamespace
			managerInstance.clusterName = clusterName
			managerInstance.clusterType = clusterType

			managerInstance.resourceHashes = make(map[corev1.ObjectReference][]byte)
			managerInstance.resources = make(map[corev1.ObjectReference]*libsveltosset.Set)
			managerInstance.helmResources = make(map[corev1.ObjectReference]*libsveltosset.Set)
			managerInstance.kustomizeResources = make(map[corev1.ObjectReference]*libsveltosset.Set)
			managerInstance.gvkResources = make(map[schema.GroupVersionKind]*libsveltosset.Set)
			managerInstance.remoteClientReady = false

			if managerInstance.remoteRestConfig != nil {
				managerInstance.initializeRemoteClients(ctx)
			}

			var wg sync.WaitGroup

			go managerInstance.evaluateConfigurationDrift(ctx, &wg)
			wg.Add(1)
		}
	}

	return nil
}
