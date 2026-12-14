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
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/cache"

	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
)

const (
	// defaultIdleWatcherTimeout is how long a reflector keeps running after its GVK stopped being
	// tracked. Long enough to reuse it when profiles come and go (avoiding listing all instances of
	// the GVK again), short enough not to keep watching, or retrying to list a deleted CRD, forever.
	defaultIdleWatcherTimeout = 10 * time.Minute
)

type ReactToNotification func(gvk *schema.GroupVersionKind, obj interface{}, logger logr.Logger)

// runningWatcher is a reflector started by startWatcher.
type runningWatcher struct {
	// cancel stops the reflector
	cancel context.CancelFunc

	// stopped is closed once the reflector has returned
	stopped <-chan struct{}

	// idleSince is when the (GVK, namespace) stopped being tracked. Zero while it is tracked.
	idleSince time.Time
}

// watchKey identifies one running reflector: a GVK plus the namespace it watches. Namespace is
// empty for a cluster-wide watch: today's default, and the only kind started when
// scopedNamespaces is not configured. When it is, one reflector is started per (GVK, namespace)
// actually registered, instead of a single cluster-wide one per GVK.
type watchKey struct {
	GVK       schema.GroupVersionKind
	Namespace string
}

// react gets called when an instance of passed in gvk has been modified.
// This method queues all Classifier currently using that gvk to be evaluated.
func (m *manager) react(gvk *schema.GroupVersionKind, obj interface{},
	logger logr.Logger) {

	key, err := cache.MetaNamespaceKeyFunc(obj)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get namespace key")
		return
	}
	logger = logger.WithValues("key", key)

	namespace, name, _ := cache.SplitMetaNamespaceKey(key)

	apiVersion, _ := gvk.ToAPIVersionAndKind()

	objRef := &corev1.ObjectReference{
		Kind:       gvk.Kind,
		APIVersion: apiVersion,
		Namespace:  namespace,
		Name:       name,
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if v, ok := m.resources[*objRef]; ok {
		resourceSummaries := v.Items()
		for i := range resourceSummaries {
			resourceSummary := resourceSummaries[i]

			logger.V(logs.LogInfo).Info(
				fmt.Sprintf("Resource in ResourceSummary %s potentially drifted (%s %s/%s)",
					resourceSummary.Name, objRef.Kind, objRef.Namespace, objRef.Name))

			// Potential configuration drift here. Queue resource (along with its hash and ResourceSummaries)
			// to be evaluated. This operation happens in a separate context where errors can be retried.

			// Even if pod restarts by the time operation is queued and before it is processed, all is ok.
			// on restarts, manager will rebuild its internal state by reading ResourceSummary status, fetching
			// tracked resources and detecting any resource whose hash has changed.

			m.checkForConfigurationDrift(objRef)

			// Queuing once is enough
			return
		}
	}

	if v, ok := m.kustomizeResources[*objRef]; ok {
		resourceSummaries := v.Items()
		for i := range resourceSummaries {
			resourceSummary := resourceSummaries[i]

			logger.V(logs.LogInfo).Info(
				fmt.Sprintf("Resource in ResourceSummary %s potentially drifted (%s %s/%s)",
					resourceSummary.Name, objRef.Kind, objRef.Namespace, objRef.Name))

			// Potential configuration drift here. Queue resource (along with its hash and ResourceSummaries)
			// to be evaluated. This operation happens in a separate context where errors can be retried.

			// Even if pod restarts by the time operation is queued and before it is processed, all is ok.
			// on restarts, manager will rebuild its internal state by reading ResourceSummary status, fetching
			// tracked resources and detecting any resource whose hash has changed.

			m.checkForConfigurationDrift(objRef)

			// Queuing once is enough
			return
		}
	}

	if v, ok := m.helmResources[*objRef]; ok {
		resourceSummaries := v.Items()
		for i := range resourceSummaries {
			resourceSummary := resourceSummaries[i]

			logger.V(logs.LogInfo).Info(
				fmt.Sprintf("Resource in ResourceSummary %s potentially drifted (%s %s/%s)",
					resourceSummary.Name, objRef.Kind, objRef.Namespace, objRef.Name))

			// Potential configuration drift here. Queue resource (along with its hash and ResourceSummaries)
			// to be evaluated. This operation happens in a separate context where errors can be retried.

			// Even if pod restarts by the time operation is queued and before it is processed, all is ok.
			// on restarts, manager will rebuild its internal state by reading ResourceSummary status, fetching
			// tracked resources and detecting any resource whose hash has changed.

			m.checkForConfigurationDrift(objRef)
		}
	}
}

// stopWatcher deactivates every running watcher for gvk, regardless of which namespace it was
// started for: gvkResources (the only caller's source of truth) tracks resources per-GVK, not
// per-namespace, so there is no finer-grained signal for "this specific namespace's resources
// are all gone" to act on. The reflectors themselves keep running for idleWatcherTimeout, so that
// tracking the gvk again soon reuses them (see startWatcher): until then this only stops their events
// from being processed. Once the timeout elapsed, cancelIdleWatchers stops them.
// Caller must hold m.mu.
func (m *manager) stopWatcher(gvk schema.GroupVersionKind) {
	for key := range m.activeWatchers {
		if key.GVK != gvk {
			continue
		}
		logger := m.log.WithValues("gvk", gvk.String())
		if key.Namespace != "" {
			logger = logger.WithValues("namespace", key.Namespace)
		}
		logger.V(logs.LogInfo).Info("stop watcher for gvk (ignoring events)")
		delete(m.activeWatchers, key)

		if w, ok := m.watchers[key]; ok {
			w.idleSince = time.Now()
		}
	}
}

// cancelIdleWatchers stops every reflector whose (GVK, namespace) has not been tracked for longer
// than idleWatcherTimeout. Without this a reflector would run until the process exits: when the GVK is a
// CRD which got deleted, it would also keep failing to list it.
// Caller must hold m.mu.
func (m *manager) cancelIdleWatchers() {
	for key, w := range m.watchers {
		if w.idleSince.IsZero() || time.Since(w.idleSince) < m.idleWatcherTimeout {
			continue
		}

		logger := m.log.WithValues("gvk", key.GVK.String())
		if key.Namespace != "" {
			logger = logger.WithValues("namespace", key.Namespace)
		}
		logger.V(logs.LogInfo).Info("gvk not tracked anymore: stop reflector")
		w.cancel()
		delete(m.watchers, key)
	}
}

// startWatcher starts a reflector for gvk, scoped to namespace when non-empty (namespace-scoped
// watch mode) or cluster-wide when empty (today's default). Idempotent: a second call for the
// same (gvk, namespace) pair is a no-op once the first has started the reflector.
func (m *manager) startWatcher(ctx context.Context, gvk *schema.GroupVersionKind, namespace string) error {
	key := watchKey{GVK: *gvk, Namespace: namespace}
	logger := m.log.WithValues("gvk", gvk.String())
	if namespace != "" {
		logger = logger.WithValues("namespace", namespace)
	}

	m.activeWatchers[key] = struct{}{} // Always mark as active

	// Check if a reflector is already running for this (gvk, namespace)
	if watcher, alreadyWatched := m.watchers[key]; alreadyWatched {
		logger.V(logs.LogDebug).Info("reflector already running for gvk")
		// It might have been idle (gvk was not tracked for a while). Keep it running.
		watcher.idleSince = time.Time{}
		return nil
	}

	if !m.remoteClientReady {
		errorMsg := "manager remote dynamic client not ready yet"
		logger.V(logs.LogDebug).Info(errorMsg)
		return errors.New(errorMsg)
	}

	logger.V(logs.LogInfo).Info("start watcher")

	lw, err := m.getListerWatcher(gvk, namespace)
	if err != nil {
		logger.Error(err, "Failed to get lister watcher")
		return err
	}

	// Nothing in this package ever needs to read a resource back out of the
	// watcher: react() below only extracts the object's identity from the
	// event, and evaluateResource() always re-fetches the resource live when
	// checking for drift. So back the reflector with a store that forwards
	// each event straight to the handler and discards the object right after,
	// instead of retaining every watched instance in an indexed cache the way
	// a SharedIndexInformer would.
	store := newDiscardingStore(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			logger.V(logs.LogDebug).Info("got add notification")
			m.filteredReact(gvk, key, obj)
		},
		UpdateFunc: func(_, newObj interface{}) {
			logger.V(logs.LogDebug).Info("got update notification")
			m.filteredReact(gvk, key, newObj)
		},
		DeleteFunc: func(obj interface{}) {
			logger.V(logs.LogDebug).Info("got delete notification")
			m.filteredReact(gvk, key, obj)
		},
	})

	// Each reflector has its own context so that it can be stopped when the gvk is not tracked anymore
	watchCtx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})

	reflector := cache.NewReflector(lw, &unstructured.Unstructured{}, store, 0)
	go func() {
		defer close(stopped)
		reflector.Run(watchCtx.Done())
	}()

	m.watchers[key] = &runningWatcher{cancel: cancel, stopped: stopped}

	// Wait for the initial list to complete
	if !cache.WaitForCacheSync(watchCtx.Done(), store.HasSynced) {
		cancel()
		delete(m.watchers, key)
		return fmt.Errorf("failed to sync cache for %s", gvk.String())
	}

	logger.V(logs.LogInfo).Info("watcher started and synced")
	return nil
}

// getListerWatcher returns a cache.ListerWatcher scoped to gvk's resource, backed by the
// manager's remote dynamic client. When namespace is non-empty, the list/watch is scoped to
// that namespace only; otherwise it is cluster-wide (today's default).
func (m *manager) getListerWatcher(gvk *schema.GroupVersionKind, namespace string,
) (cache.ListerWatcher, error) {

	mapping, err := m.restMapping(gvk)
	if err != nil {
		return nil, err
	}

	resourceId := schema.GroupVersionResource{
		Group:    gvk.Group,
		Version:  gvk.Version,
		Resource: mapping.Resource.Resource,
	}

	var resourceClient dynamic.ResourceInterface = m.remoteDynamicClient.Resource(resourceId)
	if namespace != "" {
		resourceClient = m.remoteDynamicClient.Resource(resourceId).Namespace(namespace)
	}

	// ListWithContextFunc/WatchFuncWithContext (rather than the deprecated ListFunc/WatchFunc)
	// so the reflector's own per-call context is used for every List/Watch it issues over the
	// life of the watcher, instead of a single ctx snapshotted once at construction time here.
	return &cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
			return resourceClient.List(ctx, options)
		},
		WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
			return resourceClient.Watch(ctx, options)
		},
	}, nil
}

// discardingStore implements cache.ReflectorStore for use with a cache.Reflector,
// but never retains any object: every Add/Update/Delete event, including the
// ones replayed from the initial List, is forwarded straight to handler and
// then dropped, instead of being kept in an indexed cache for the lifetime of
// the watcher the way a SharedIndexInformer would.
type discardingStore struct {
	handler cache.ResourceEventHandler
	synced  atomic.Bool
}

func newDiscardingStore(handler cache.ResourceEventHandler) *discardingStore {
	return &discardingStore{handler: handler}
}

func (s *discardingStore) Add(obj interface{}) error {
	s.handler.OnAdd(obj, false)
	return nil
}

func (s *discardingStore) Update(obj interface{}) error {
	s.handler.OnUpdate(nil, obj)
	return nil
}

func (s *discardingStore) Delete(obj interface{}) error {
	s.handler.OnDelete(obj)
	return nil
}

// Replace is invoked by the Reflector after each (re)list, once per listed
// object. Those are treated the same way an informer's initial sync would:
// as Add events, with isInInitialList set.
//
// synced is marked done before dispatching rather than after: startWatcher
// calls cache.WaitForCacheSync while holding manager.mu, and the handler
// below (filteredReact -> react) also needs manager.mu, so waiting for
// dispatch to finish here would deadlock against that caller. A
// SharedIndexInformer has the same property: its HasSynced flips once the
// initial list has landed in the store, independently of whether its
// (separately goroutined) listeners have finished processing it.
func (s *discardingStore) Replace(list []interface{}, _ string) error {
	s.synced.Store(true)
	for i := range list {
		s.handler.OnAdd(list[i], true)
	}
	return nil
}

func (s *discardingStore) Resync() error {
	return nil
}

// HasSynced reports whether the initial List has been processed, mirroring
// SharedIndexInformer.HasSynced so cache.WaitForCacheSync keeps working.
func (s *discardingStore) HasSynced() bool {
	return s.synced.Load()
}

func (s *discardingStore) List() []interface{} {
	return nil
}

func (s *discardingStore) ListKeys() []string {
	return nil
}

func (s *discardingStore) Get(obj interface{}) (item interface{}, exists bool, err error) {
	return nil, false, nil
}

func (s *discardingStore) GetByKey(key string) (item interface{}, exists bool, err error) {
	return nil, false, nil
}

func (m *manager) filteredReact(gvk *schema.GroupVersionKind, key watchKey, obj interface{}) {
	m.mu.RLock()
	_, isActive := m.activeWatchers[key]
	m.mu.RUnlock()

	if !isActive {
		return // Valve is closed; ignore the event
	}

	m.react(gvk, obj, m.log)
}
