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
	"net/http"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
)

// GetGroupRunner returns the GroupRunner Run would use.
func GetGroupRunner() GroupRunner {
	return groupRunner
}

// GetWatchScopeFactory returns the WatchScopeFactory Run would use.
func GetWatchScopeFactory() WatchScopeFactory {
	return watchScopeFactory
}

// SetInsecureDiagnostics sets --insecure-diagnostics and returns a function restoring its value.
func SetInsecureDiagnostics(insecure bool) func() {
	previous := insecureDiagnostics
	insecureDiagnostics = insecure
	return func() { insecureDiagnostics = previous }
}

// NewSharedMapperProvider returns the method handing out the shared REST mapper, built with
// newMapper instead of the real one.
func NewSharedMapperProvider(
	newMapper func(*rest.Config, *http.Client) (meta.RESTMapper, error),
) func(*rest.Config, *http.Client) (meta.RESTMapper, error) {

	provider := &sharedMapperProvider{newMapper: newMapper}
	return provider.get
}

// GetWorkerMapperProvider returns the MapperProvider the manager of a worker is created with.
func GetWorkerMapperProvider() func(*rest.Config, *http.Client) (meta.RESTMapper, error) {
	return getWorkerCtrlOptions(runtime.NewScheme(), ClusterRef{}).MapperProvider
}

// ResetSharedMapper forgets the shared REST mapper, so that the next worker creates it again.
func ResetSharedMapper() {
	mgmtMapperProvider.mu.Lock()
	defer mgmtMapperProvider.mu.Unlock()
	mgmtMapperProvider.mapper = nil
}
