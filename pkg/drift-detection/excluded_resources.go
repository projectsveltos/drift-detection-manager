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
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Those resources are never watched for drift
var (
	excludedResources = map[schema.GroupVersionKind]struct{}{
		{Group: "coordination.k8s.io", Version: "v1", Kind: "Lease"}: {},
	}
)

func IsExcluded(gvk schema.GroupVersionKind) bool {
	_, ok := excludedResources[gvk]
	return ok
}
