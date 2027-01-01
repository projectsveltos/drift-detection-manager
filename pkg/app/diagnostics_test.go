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

package app_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/projectsveltos/drift-detection-manager/pkg/app"
)

var _ = Describe("Diagnostics endpoint", func() {
	It("by default is protected and serves the pprof endpoints", func() {
		restore := app.SetInsecureDiagnostics(false)
		defer restore()

		options := app.DiagnosticsOptions()
		Expect(options.SecureServing).To(BeTrue())
		Expect(options.FilterProvider).ToNot(BeNil())
		for _, path := range []string{
			"/debug/pprof/", "/debug/pprof/cmdline", "/debug/pprof/profile",
			"/debug/pprof/symbol", "/debug/pprof/trace", "/debug/pprof/heap",
		} {
			Expect(options.ExtraHandlers).To(HaveKey(path))
		}
	})

	It("with --insecure-diagnostics serves metrics only, no pprof", func() {
		restore := app.SetInsecureDiagnostics(true)
		defer restore()

		options := app.DiagnosticsOptions()
		Expect(options.SecureServing).To(BeFalse())
		Expect(options.FilterProvider).To(BeNil())
		Expect(options.ExtraHandlers).To(BeEmpty())
	})
})
