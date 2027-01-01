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

package app

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/projectsveltos/drift-detection-manager/controllers"
	driftdetection "github.com/projectsveltos/drift-detection-manager/pkg/drift-detection"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
)

// ServeCluster serves the managed cluster ref from the management cluster this process runs in,
// until ctx is canceled, the token to access the cluster expires or something fails: it returns
// then, so the caller can call it again. Several clusters can be served by one process by calling
// it once per cluster: each has its own manager, cache and watchers, with metrics, probes and
// webhook switched off (they are served once by the process, see GroupRunner). mgmtConfig points
// to the management cluster this process runs in.
//
// watchScope restricts the namespaces watched in the cluster. A nil scope watches everything.
func ServeCluster(ctx context.Context, mgmtConfig *rest.Config, scheme *runtime.Scheme, sveltosNamespace string,
	ref ClusterRef, watchScope driftdetection.WatchScope) error {

	logger := ctrl.Log.WithName("worker").WithValues("cluster", ref.String())

	// The context ends either because the worker is stopped or because the token to access the
	// managed cluster expired: in the latter, everything is rebuilt with a new token.
	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	mgmtConfig = rest.CopyConfig(mgmtConfig)

	remoteRestConfig, err := fetchManagedClusterRestConfig(workerCtx, mgmtConfig, ref, logger)
	if err != nil {
		return err
	}

	mgr, err := ctrl.NewManager(mgmtConfig, getWorkerCtrlOptions(scheme, ref))
	if err != nil {
		return err
	}

	sendUpdates := getSendUpdates()

	reconciler := newResourceSummaryReconciler(mgr, remoteRestConfig, true, sendUpdates, ref)
	if err := reconciler.SetupWithManager(workerCtx, mgr); err != nil {
		return err
	}

	go restartIfNeeded(workerCtx, cancel, remoteRestConfig, ctrl.Log.WithName("restarter").WithValues("cluster", ref.String()))
	go initializeWorkerTracker(workerCtx, mgr, remoteRestConfig, reconciler, sveltosNamespace, ref,
		watchScope, sendUpdates, logger)

	return mgr.Start(workerCtx)
}

// sharedMapperProvider creates the REST mapper of the management cluster once and hands the same
// one to every caller. Each worker has a manager, and every manager talks to the same management
// cluster: without this each manager builds and keeps its own copy of the same discovery data.
type sharedMapperProvider struct {
	newMapper func(*rest.Config, *http.Client) (meta.RESTMapper, error)

	mu     sync.Mutex
	mapper meta.RESTMapper
}

// get returns the shared mapper, creating it on the first call. A failure is not remembered: the
// next call tries again. The mapper uses an HTTP client of its own, so it does not depend on the
// lifetime of the manager that asked for it first (a worker is started again when its token expires).
func (p *sharedMapperProvider) get(restConfig *rest.Config, _ *http.Client) (meta.RESTMapper, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.mapper != nil {
		return p.mapper, nil
	}

	httpClient, err := rest.HTTPClientFor(restConfig)
	if err != nil {
		return nil, err
	}

	mapper, err := p.newMapper(restConfig, httpClient)
	if err != nil {
		return nil, err
	}

	p.mapper = mapper
	return mapper, nil
}

// mgmtMapperProvider is used by the manager of every worker: all of them serve clusters from the
// same management cluster.
var (
	mgmtMapperProvider = &sharedMapperProvider{newMapper: apiutil.NewDynamicRESTMapper}
)

// getWorkerCtrlOptions returns the options of the manager of one cluster: a cache scoped to that
// cluster, and no metrics, probes or webhook. The REST mapper of the management cluster is shared
// by all workers.
func getWorkerCtrlOptions(s *runtime.Scheme, ref ClusterRef) ctrl.Options {
	return ctrl.Options{
		Scheme:                 s,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		MapperProvider:         mgmtMapperProvider.get,
		Cache:                  agentlessCacheOptions(ref),
		Controller: config.Controller{
			// All workers register a controller with the same name, and a worker is started
			// again when the token expires
			SkipNameValidation: ptr.To(true),
		},
	}
}

// initializeWorkerTracker creates the drift detection manager of the cluster, retrying until it
// succeeds (the cache of mgr is not usable until mgr.Start runs), and hands it to the reconciler.
func initializeWorkerTracker(ctx context.Context, mgr ctrl.Manager, remoteRestConfig *rest.Config,
	reconciler *controllers.ResourceSummaryReconciler, sveltosNamespace string, ref ClusterRef,
	watchScope driftdetection.WatchScope, sendUpdates controllers.Mode, logger logr.Logger) {

	const intervalInSecond = int64(5)

	params := &driftdetection.ManagerParams{
		RemoteRestConfig: remoteRestConfig,
		Config:           mgr.GetConfig(),
		Client:           mgr.GetClient(),
		Scheme:           mgr.GetScheme(),
		SveltosNamespace: sveltosNamespace,
		ClusterNamespace: ref.Namespace,
		ClusterName:      ref.Name,
		ClusterType:      ref.Type,
		Version:          version,
		IntervalInSecond: intervalInSecond,
		IsInMgmtCluster:  true,
		SendUpdates:      sendUpdates == controllers.SendUpdates,
		EventRecorder:    mgr.GetEventRecorder("event-recorder"),
		WatchScope:       watchScope,
	}

	for ctx.Err() == nil {
		tracker, err := driftdetection.NewManager(ctx, mgr.GetLogger(), params)
		if err == nil {
			reconciler.SetResourceTracker(tracker)
			logger.V(logs.LogInfo).Info("manager initialized")
			return
		}

		logger.V(logs.LogInfo).Error(err, "failed to initialize manager")
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}
