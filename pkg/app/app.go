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

// Package app is the entry point of drift-detection-manager: Run parses the flags and runs the
// controllers. Run can be extended with SetGroupRunner and SetWatchScopeFactory, before it is
// called, by a build providing features which are not part of the open source one.
package app

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"net/http/pprof"
	"os"
	"strings"
	"sync"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	"github.com/go-logr/logr"
	"github.com/spf13/pflag"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"k8s.io/client-go/rest"
	cliflag "k8s.io/component-base/cli/flag"
	"k8s.io/klog/v2"
	"k8s.io/klog/v2/textlogger"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	"github.com/projectsveltos/drift-detection-manager/controllers"
	driftdetection "github.com/projectsveltos/drift-detection-manager/pkg/drift-detection"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/clusterproxy"
	"github.com/projectsveltos/libsveltos/lib/k8s_utils"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
	//+kubebuilder:scaffold:imports
)

const (
	noUpdates = "do-not-send-updates"

	managedCluster = "managed-cluster"

	driftDetectionClusterNameLabel = "version.projectsveltos.io/clustername"

	namespace = "NAMESPACE"
)

var (
	setupLog            = ctrl.Log.WithName("setup")
	diagnosticsAddress  string
	insecureDiagnostics bool
	runMode             string
	deployedCluster     string
	clusterNamespace    string
	clusterName         string
	clusterType         string
	watchNamespaces     string
	groupConfigMap      string
	restConfigQPS       float32
	restConfigBurst     int
	managedClusterQPS   float32
	managedClusterBurst int
	webhookPort         int
	syncPeriod          time.Duration
	healthAddr          string
	version             string
)

// Add RBAC for the authorized diagnostics endpoint.
//+kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenreviews,verbs=create
//+kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create

// parseFlags registers and parses the command line flags.
func parseFlags() {
	klog.InitFlags(nil)

	initFlags(pflag.CommandLine)
	pflag.CommandLine.SetNormalizeFunc(cliflag.WordSepNormalizeFunc)
	pflag.CommandLine.AddGoFlagSet(flag.CommandLine)
	pflag.Parse()
}

// Run runs drift-detection-manager. It returns only when the process is asked to stop while
// serving several clusters (see SetGroupRunner), otherwise it runs until the process ends.
func Run() {
	scheme, err := controllers.InitScheme()
	if err != nil {
		os.Exit(1)
	}

	parseFlags()

	ctrl.SetLogger(klog.Background())

	ctx := ctrl.SetupSignalHandler()
	registerForLogSettings(ctx, ctrl.Log.WithName("log-setter"))

	sveltosNamespace := os.Getenv(namespace)
	if sveltosNamespace == "" {
		setupLog.V(logs.LogInfo).Error(nil, "Missing required environment variables NAMESPACE")
		os.Exit(1)
	}

	// Limits for the clients created to access the managed cluster (used when running in the management cluster)
	clusterproxy.SetRestConfigLimits(managedClusterQPS, managedClusterBurst)

	// One drift-detection-manager serving all the clusters listed in a membership ConfigMap.
	// Not part of this build unless a group runner has been set: see SetGroupRunner.
	if groupConfigMap != "" {
		if err := groupRunner(ctx, scheme, sveltosNamespace); err != nil {
			setupLog.Error(err, "failed to serve the group of clusters", "configMap", groupConfigMap)
			os.Exit(1)
		}
		return
	}

	// If it is running in the management cluster, the token to access the managed
	// cluster can expire and be renewed. In such a case, it is needed to create a new manager,
	// start again all controllers and the evaluation manager.
	// A context with a Done channel is created and if we detect the token has expired (by
	// getting unathorized errors), the context channel is closed which terminates the manager
	// and the evaluation manager.
	for {
		ctxWithCancel, cancel := context.WithCancel(ctx)
		restConfig := ctrl.GetConfigOrDie()
		restConfig.QPS = restConfigQPS
		restConfig.Burst = restConfigBurst

		isInMgmtCluster := deployedCluster != managedCluster

		remoteRestConfig := resolveRemoteRestConfig(ctxWithCancel, restConfig, isInMgmtCluster)

		ctrlOptions := getCtrlOptions(scheme, isInMgmtCluster)
		mgr, err := ctrl.NewManager(restConfig, ctrlOptions)
		if err != nil {
			setupLog.Error(err, "unable to start manager")
			os.Exit(1)
		}

		sendUpdates := getSendUpdates()

		if err = getResourceSummaryReconcilier(mgr, remoteRestConfig, isInMgmtCluster, sendUpdates).
			SetupWithManager(ctxWithCancel, mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "ResourceSummary")
			os.Exit(1)
		}
		//+kubebuilder:scaffold:builder

		if isInMgmtCluster {
			go restartIfNeeded(ctxWithCancel, cancel, remoteRestConfig, ctrl.Log.WithName("restarter"))
		}

		watchScope := resolveWatchScope(ctxWithCancel, cancel, restConfig, scheme, sveltosNamespace, isInMgmtCluster)

		setupChecks(mgr)

		go controllers.PrintMemUsage(ctxWithCancel, ctrl.Log.WithName("memory-usage"))

		go initializeManager(ctxWithCancel, mgr, remoteRestConfig, isInMgmtCluster, watchScope, sendUpdates,
			sveltosNamespace, clusterNamespace, clusterName, libsveltosv1beta1.ClusterType(clusterType), setupLog)

		setupLog.Info("starting manager")
		if err := mgr.Start(ctxWithCancel); err != nil {
			setupLog.Error(err, "problem running manager")
			os.Exit(1)
		}

		driftDetectionMgr, err := driftdetection.GetManager()
		if err != nil {
			setupLog.Error(err, "failed to reset driftdetection manager")
			os.Exit(1)
		}
		driftDetectionMgr.Reset()
	}
}

// getSendUpdates returns whether ResourceSummary updates are sent to the management cluster.
func getSendUpdates() controllers.Mode {
	if runMode == noUpdates {
		return controllers.DoNotSendUpdates
	}
	return controllers.SendUpdates
}

// resolveWatchScope returns the scope restricting which namespaces are watched, as decided by
// the WatchScopeFactory. cancel tears down and rebuilds everything (see WatchScopeEnv.Restart).
func resolveWatchScope(ctx context.Context, cancel context.CancelFunc, restConfig *rest.Config,
	scheme *runtime.Scheme, sveltosNamespace string, isInMgmtCluster bool) driftdetection.WatchScope {

	watchScope, err := watchScopeFactory(ctx, &WatchScopeEnv{
		WatchNamespaces:  watchNamespaces,
		IsInMgmtCluster:  isInMgmtCluster,
		RestConfig:       restConfig,
		Scheme:           scheme,
		SveltosNamespace: sveltosNamespace,
		Restart:          cancel,
	})
	if err != nil {
		setupLog.Error(err, "unable to resolve the watch scope")
		os.Exit(1)
	}

	return watchScope
}

func getCtrlOptions(s *runtime.Scheme, isInMgmtCluster bool) ctrl.Options {
	ctrlOptions := ctrl.Options{
		Scheme:                 s,
		Metrics:                getDiagnosticsOptions(),
		HealthProbeBindAddress: healthAddr,
		WebhookServer: webhook.NewServer(
			webhook.Options{
				Port: webhookPort,
			}),
		Controller: config.Controller{
			// This is needed to avoid the controller with name xyz already exists since when token expires
			// this logic runs again
			SkipNameValidation: ptr.To(true),
		},
	}

	if isInMgmtCluster {
		ctrlOptions.Cache = agentlessCacheOptions(ClusterRef{
			Namespace: clusterNamespace, Name: clusterName, Type: libsveltosv1beta1.ClusterType(clusterType),
		})
	} else {
		ctrlOptions.Cache = cache.Options{
			SyncPeriod:       &syncPeriod,
			DefaultTransform: reduceMemoryFootprint,
		}
	}

	return ctrlOptions
}

// ClusterRef identifies the managed cluster a drift-detection-manager (or one worker of a
// group) serves.
type ClusterRef struct {
	Namespace string
	Name      string
	Type      libsveltosv1beta1.ClusterType
}

func (c ClusterRef) String() string {
	return fmt.Sprintf("%s:%s/%s", c.Type, c.Namespace, c.Name)
}

// agentlessCacheOptions returns the cache options of a manager running in the management
// cluster and responsible for exactly one managed cluster. Without this restriction every
// instance's informer cache would hold the objects of ALL managed clusters, causing memory to
// grow O(N) per instance and O(N²) in total.
func agentlessCacheOptions(ref ClusterRef) cache.Options {
	reqName, _ := labels.NewRequirement(driftDetectionClusterNameLabel, selection.Equals, []string{ref.Name})
	resourceSummaryCacheSelector := labels.NewSelector().Add(*reqName)

	configMapName := fmt.Sprintf("dd-%s-%s", strings.ToLower(string(ref.Type)), ref.Name)

	return cache.Options{
		SyncPeriod: &syncPeriod,
		ByObject: map[client.Object]cache.ByObject{
			// Note: Only ResourceSummary with the cluster namespace/name label are cached.
			&libsveltosv1beta1.ResourceSummary{}: {
				Label: resourceSummaryCacheSelector,
				Namespaces: map[string]cache.Config{
					ref.Namespace: {},
				},
			},
			&corev1.ConfigMap{}: {
				Namespaces: map[string]cache.Config{
					ref.Namespace: {
						FieldSelector: fields.OneTermEqualSelector("metadata.name", configMapName),
					},
				},
			},
		},
		DefaultTransform: reduceMemoryFootprint,
	}
}

func initFlags(fs *pflag.FlagSet) {
	fs.StringVar(&diagnosticsAddress, "diagnostics-address", ":8443",
		"The address the diagnostics endpoint binds to. Per default metrics are served via https and with"+
			"authentication/authorization. To serve via http and without authentication/authorization set --insecure-diagnostics."+
			"If --insecure-diagnostics is not set the diagnostics endpoint also serves pprof endpoints.")

	fs.BoolVar(&insecureDiagnostics, "insecure-diagnostics", false,
		"Enable insecure diagnostics serving. For more details see the description of --diagnostics-address.")

	flag.StringVar(&runMode, "run-mode", noUpdates,
		"indicates whether updates will be sent to management cluster or just created locally",
	)

	flag.StringVar(&deployedCluster, "current-cluster", managedCluster,
		"Indicate whether drift-detection-manager was deployed in the managed or the management cluster. "+
			"Possible options are managed-cluster or management-cluster.",
	)

	flag.StringVar(&clusterNamespace, "cluster-namespace", "", "cluster namespace")

	flag.StringVar(&clusterName, "cluster-name", "", "cluster name")

	flag.StringVar(&clusterType, "cluster-type", "", "cluster type")

	flag.StringVar(&watchNamespaces, "watch-namespaces", "",
		"Comma-separated list of namespaces to restrict watching namespaced resources to "+
			"(a Sveltos Enterprise feature: requires a Sveltos Enterprise build and a valid license, "+
			"ignored otherwise). Cluster-scoped "+
			"resources are unaffected: they have no namespace for this to apply to, and are "+
			"watched or not purely based on the granted RBAC. Empty (the default) watches "+
			"everything, cluster-wide.")

	flag.StringVar(&groupConfigMap, "group-config-map", "",
		"Name of the ConfigMap, in the Sveltos namespace, listing the clusters this drift-detection-manager serves. "+
			"When set, one drift-detection-manager serves all of them (agentless mode only, a Sveltos Enterprise "+
			"feature: requires a Sveltos Enterprise build and a valid license granting AgentGrouping). "+
			"--cluster-namespace is the namespace of all of them. "+
			"Empty (the default) serves the single cluster set with --cluster-name.")

	flag.StringVar(&version, "version", "", "indicates sveltos-agent version")

	fs.StringVar(&healthAddr, "health-addr", ":9440",
		"The address the health endpoint binds to.")

	const defautlRestConfigQPS = 40
	fs.Float32Var(&restConfigQPS, "kube-api-qps", defautlRestConfigQPS,
		fmt.Sprintf("Maximum queries per second from the controller client to the Kubernetes API server. Defaults to %d",
			defautlRestConfigQPS))

	const defaultRestConfigBurst = 120
	fs.IntVar(&restConfigBurst, "kube-api-burst", defaultRestConfigBurst,
		fmt.Sprintf("Maximum number of queries that should be allowed in one burst from the controller client to the Kubernetes API server. Default %d",
			defaultRestConfigBurst))

	const defaultManagedClusterRestConfigQPS = 20
	fs.Float32Var(&managedClusterQPS, "managed-cluster-kube-api-qps", defaultManagedClusterRestConfigQPS,
		fmt.Sprintf("Maximum queries per second from the controller client to the Kubernetes API server of the managed cluster, "+
			"when running in the management cluster. Defaults to %d", defaultManagedClusterRestConfigQPS))

	const defaultManagedClusterRestConfigBurst = 60
	fs.IntVar(&managedClusterBurst, "managed-cluster-kube-api-burst", defaultManagedClusterRestConfigBurst,
		fmt.Sprintf("Maximum number of queries that should be allowed in one burst from the controller client to the "+
			"Kubernetes API server of the managed cluster, when running in the management cluster. Default %d",
			defaultManagedClusterRestConfigBurst))

	const defaultWebhookPort = 9443
	fs.IntVar(&webhookPort, "webhook-port", defaultWebhookPort,
		"Webhook Server port")

	const defaultSyncPeriod = 10
	fs.DurationVar(&syncPeriod, "sync-period", defaultSyncPeriod*time.Minute,
		fmt.Sprintf("The minimum interval at which watched resources are reconciled (e.g. 15m). Default: %d minutes",
			defaultSyncPeriod))
}

func setupChecks(mgr ctrl.Manager) {
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}
}

// resolveRemoteRestConfig returns the config pointing at the cluster hosting the Kubernetes
// resources being watched. Two scenarios exist based on where drift-detection-manager is
// running:
//  1. Managed cluster: both the resources to watch and the ResourceSummary instructions reside
//     here. remoteRestConfig is just restConfig, the cluster this process itself runs in.
//  2. Management cluster (agentless mode): resources are in the managed cluster, while
//     ResourceSummary instructions are in the management cluster. remoteRestConfig is fetched
//     via a kubeconfig Secret. restConfig itself still points at the management cluster this
//     process is running in.
func resolveRemoteRestConfig(ctx context.Context, restConfig *rest.Config, isInMgmtCluster bool) *rest.Config {
	if !isInMgmtCluster {
		return restConfig
	}

	setupLog.V(logs.LogInfo).Info("running in management cluster")
	// if sveltos-agent is running in the management cluster, get the kubeconfig
	// of the managed cluster∂
	return getManagedClusterRestConfig(ctx, restConfig, ctrl.Log.WithName("get-kubeconfig"))
}

func initializeManager(ctx context.Context, mgr ctrl.Manager, remoteRestConfig *rest.Config, isInMgmtCluster bool,
	watchScope driftdetection.WatchScope, sendUpdates controllers.Mode, sveltosNamespace, clusterNamespace, clusterName string,
	clusterType libsveltosv1beta1.ClusterType, logger logr.Logger) {

	const intervalInSecond = int64(5)

	for {
		var err error
		if sendUpdates == controllers.SendUpdates {
			err = driftdetection.InitializeManager(ctx, mgr.GetLogger(), remoteRestConfig, mgr.GetConfig(),
				mgr.GetClient(), mgr.GetScheme(), sveltosNamespace, clusterNamespace, clusterName, version,
				clusterType, intervalInSecond, isInMgmtCluster, true, mgr.GetEventRecorder("event-recorder"),
				watchScope)
		} else {
			err = driftdetection.InitializeManager(ctx, mgr.GetLogger(), remoteRestConfig, mgr.GetConfig(),
				mgr.GetClient(), mgr.GetScheme(), sveltosNamespace, clusterNamespace, clusterName, version,
				clusterType, intervalInSecond, isInMgmtCluster, false, mgr.GetEventRecorder("event-recorder"),
				watchScope)
		}

		if err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to initialize manager")
			time.Sleep(time.Second)
			continue
		}

		logger.V(logs.LogInfo).Info("manager initialized")
		break
	}
}

func getManagedClusterRestConfig(ctx context.Context, cfg *rest.Config, logger logr.Logger) *rest.Config {
	ref := ClusterRef{Namespace: clusterNamespace, Name: clusterName, Type: libsveltosv1beta1.ClusterType(clusterType)}

	currentCfg, err := fetchManagedClusterRestConfig(ctx, cfg, ref, logger)
	if err != nil {
		// This drift-detection-manager serves this cluster only: nothing to do without access to it
		// but let the pod restart.
		panic(1)
	}

	return currentCfg
}

// fetchManagedClusterRestConfig returns the config to access the managed cluster, built from the
// kubeconfig Secret in the management cluster (cfg points to the management cluster).
func fetchManagedClusterRestConfig(ctx context.Context, cfg *rest.Config, ref ClusterRef, logger logr.Logger,
) (*rest.Config, error) {

	logger = logger.WithValues("cluster", ref.String())
	logger.V(logs.LogInfo).Info("get secret with kubeconfig")

	// When running in the management cluster, drift-detection-manager will need
	// to access Secret and Cluster/SveltosCluster (to verify existence)
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		return nil, err
	}
	if err := clusterv1.AddToScheme(s); err != nil {
		return nil, err
	}
	if err := libsveltosv1beta1.AddToScheme(s); err != nil {
		return nil, err
	}

	c, err := client.New(cfg, client.Options{Scheme: s})
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get management cluster client")
		return nil, err
	}

	// In this mode, drift-detection-manager is running in the management cluster.
	// It access the managed cluster from here.
	currentCfg, err := clusterproxy.GetKubernetesRestConfig(ctx, c, ref.Namespace, ref.Name, "", "",
		ref.Type, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))))
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get secret")
		return nil, err
	}

	return currentCfg, nil
}

// getDiagnosticsOptions returns metrics options which can be used to configure a Manager.
func getDiagnosticsOptions() metricsserver.Options {
	// If "--insecure-diagnostics" is set, serve metrics via http
	// and without authentication/authorization.
	if insecureDiagnostics {
		return metricsserver.Options{
			BindAddress:   diagnosticsAddress,
			SecureServing: false,
		}
	}

	// If "--insecure-diagnostics" is not set, serve metrics via https
	// and with authentication/authorization. As the endpoint is protected,
	// we also serve pprof endpoints.
	return metricsserver.Options{
		BindAddress:    diagnosticsAddress,
		SecureServing:  true,
		FilterProvider: filters.WithAuthenticationAndAuthorization,
		ExtraHandlers: map[string]http.Handler{
			// Add pprof handler.
			"/debug/pprof/":        http.HandlerFunc(pprof.Index),
			"/debug/pprof/cmdline": http.HandlerFunc(pprof.Cmdline),
			"/debug/pprof/profile": http.HandlerFunc(pprof.Profile),
			"/debug/pprof/symbol":  http.HandlerFunc(pprof.Symbol),
			"/debug/pprof/trace":   http.HandlerFunc(pprof.Trace),
			"/debug/pprof/heap":    pprof.Handler("heap"),
		},
	}
}

func restartIfNeeded(ctx context.Context, cancel context.CancelFunc, restConfig *rest.Config, logger logr.Logger) {
	const interval = 10 * time.Second
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}

		_, err := k8s_utils.GetKubernetesVersion(ctx, restConfig, logger)
		if apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err) {
			logger.V(logs.LogInfo).Error(err, "IsUnauthorized/IsForbidden. Cancel context")
			cancel()
			break
		}
	}
}

func registerForLogSettings(ctx context.Context, logger logr.Logger) {
	restConfig := ctrl.GetConfigOrDie()
	logs.RegisterForLogSettings(ctx,
		libsveltosv1beta1.ComponentDriftDetectionManager, logger,
		restConfig)
}

func getResourceSummaryReconcilier(mgr manager.Manager, remoteRestConfig *rest.Config,
	isInMgmtCluster bool, sendUpdates controllers.Mode) *controllers.ResourceSummaryReconciler {

	return newResourceSummaryReconciler(mgr, remoteRestConfig, isInMgmtCluster, sendUpdates, ClusterRef{
		Namespace: clusterNamespace, Name: clusterName, Type: libsveltosv1beta1.ClusterType(clusterType),
	})
}

func newResourceSummaryReconciler(mgr manager.Manager, remoteRestConfig *rest.Config,
	isInMgmtCluster bool, sendUpdates controllers.Mode, ref ClusterRef) *controllers.ResourceSummaryReconciler {

	// If drift-detection-manager is running in the management cluster, client and config
	// point to the management cluster, while remoteRestConfig points to the managed cluster
	// If drift-detection-manager is running in the managed cluster, client and config
	// point to the managed cluster and so does remoteRestConfig
	return &controllers.ResourceSummaryReconciler{
		Client:                      mgr.GetClient(),
		Config:                      mgr.GetConfig(),
		RemoteRestConfig:            remoteRestConfig,
		Scheme:                      mgr.GetScheme(),
		RunMode:                     sendUpdates,
		Mux:                         sync.RWMutex{},
		ResourceSummaryMap:          make(map[corev1.ObjectReference]*libsveltosset.Set),
		HelmResourceSummaryMap:      make(map[corev1.ObjectReference]*libsveltosset.Set),
		KustomizeResourceSummaryMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
		ClusterNamespace:            ref.Namespace,
		ClusterName:                 ref.Name,
		ClusterType:                 ref.Type,
		IsAgentRunningInMgtmCluster: isInMgmtCluster,
		MapperLock:                  sync.Mutex{},
	}
}

// reduceMemoryFootprint removes large, rarely-used fields from all cached objects
func reduceMemoryFootprint(obj interface{}) (interface{}, error) {
	accessor, err := meta.Accessor(obj)
	if err != nil {
		return obj, nil
	}

	// Remove managedFields
	accessor.SetManagedFields(nil)

	// Clean up annotations
	annotations := accessor.GetAnnotations()
	if len(annotations) > 0 {
		// Remove large annotations
		delete(annotations, "kubectl.kubernetes.io/last-applied-configuration")
		delete(annotations, "deployment.kubernetes.io/revision")

		// If annotations is now empty, set to nil
		if len(annotations) == 0 {
			accessor.SetAnnotations(nil)
		} else {
			accessor.SetAnnotations(annotations)
		}
	}

	return obj, nil
}
