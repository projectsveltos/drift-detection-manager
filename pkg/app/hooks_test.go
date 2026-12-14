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
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/projectsveltos/drift-detection-manager/pkg/app"
	driftdetection "github.com/projectsveltos/drift-detection-manager/pkg/drift-detection"
)

var _ = Describe("Hooks", func() {
	var originalGroupRunner app.GroupRunner
	var originalScopeFactory app.WatchScopeFactory

	BeforeEach(func() {
		originalGroupRunner = app.GetGroupRunner()
		originalScopeFactory = app.GetWatchScopeFactory()
	})

	AfterEach(func() {
		app.SetGroupRunner(originalGroupRunner)
		app.SetWatchScopeFactory(originalScopeFactory)
	})

	It("by default, serving a group of clusters is not available", func() {
		err := app.GetGroupRunner()(context.TODO(), runtime.NewScheme(), "projectsveltos")
		Expect(err).To(MatchError(app.ErrGroupingNotAvailable))
		Expect(err.Error()).To(ContainSubstring("requires a Sveltos Enterprise build"))
		Expect(err.Error()).To(ContainSubstring("license"))
	})

	It("SetGroupRunner replaces the group runner", func() {
		runnerErr := errors.New("group runner called")
		app.SetGroupRunner(func(_ context.Context, _ *runtime.Scheme, _ string) error {
			return runnerErr
		})

		Expect(app.GetGroupRunner()(context.TODO(), runtime.NewScheme(), "projectsveltos")).To(MatchError(runnerErr))
	})

	It("by default, no namespace restriction is applied, with or without --watch-namespaces", func() {
		for _, watchNamespaces := range []string{"", "team-a,team-b"} {
			scope, err := app.GetWatchScopeFactory()(context.TODO(), &app.WatchScopeEnv{
				WatchNamespaces: watchNamespaces,
				IsInMgmtCluster: true,
			})
			Expect(err).To(BeNil())
			Expect(scope).To(BeNil())
		}
	})

	It("SetWatchScopeFactory replaces the way the watch scope is resolved", func() {
		expected := &fakeScope{}
		app.SetWatchScopeFactory(func(_ context.Context, env *app.WatchScopeEnv) (driftdetection.WatchScope, error) {
			Expect(env.WatchNamespaces).To(Equal("team-a"))
			return expected, nil
		})

		scope, err := app.GetWatchScopeFactory()(context.TODO(), &app.WatchScopeEnv{WatchNamespaces: "team-a"})
		Expect(err).To(BeNil())
		Expect(scope).To(BeIdenticalTo(expected))
	})
})

type fakeScope struct{}

func (*fakeScope) Active() bool { return true }

func (*fakeScope) Includes(_ string) bool { return true }
