/*
Copyright 2020 The Flux authors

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

package controller

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8sTesting "k8s.io/client-go/testing"

	flaggerv1 "github.com/fluxcd/flagger/pkg/apis/flagger/v1beta1"
	fakeFlagger "github.com/fluxcd/flagger/pkg/client/clientset/versioned/fake"
)

func TestFinalizer_hasFinalizer(t *testing.T) {
	c := newDeploymentTestCanary()
	require.False(t, hasFinalizer(c))

	c.Finalizers = append(c.Finalizers, finalizer)
	require.True(t, hasFinalizer(c))
}

func TestFinalizer_addFinalizer(t *testing.T) {
	cs := fakeFlagger.NewSimpleClientset(newDeploymentTestCanary())
	// prepend so it is evaluated over the catch all *
	cs.PrependReactor("patch", "canaries", func(action k8sTesting.Action) (handled bool, ret runtime.Object, err error) {
		return true, nil, fmt.Errorf("failed to add finalizer to canary %s", "testCanary")
	})

	m := fixture{
		canary:        newDeploymentTestCanary(),
		flaggerClient: cs,
		ctrl:          &Controller{flaggerClient: cs},
	}

	tables := []struct {
		mock   fixture
		canary *flaggerv1.Canary
		expErr bool
	}{
		{newDeploymentFixture(nil), newDeploymentTestCanary(), false},
		{m, m.canary, true},
	}

	for _, table := range tables {
		err := table.mock.ctrl.addFinalizer(table.canary)

		if table.expErr {
			require.NotNil(t, err)
		} else {
			require.Nil(t, err)
		}
	}
}

func TestFinalizer_removeFinalizer(t *testing.T) {
	withFinalizer := newDeploymentTestCanary()
	withFinalizer.Finalizers = append(withFinalizer.Finalizers, finalizer)

	cs := fakeFlagger.NewSimpleClientset(withFinalizer)
	// prepend so it is evaluated over the catch all *
	cs.PrependReactor("patch", "canaries", func(action k8sTesting.Action) (handled bool, ret runtime.Object, err error) {
		return true, nil, fmt.Errorf("failed to add finalizer to canary %s", "testCanary")
	})
	m := fixture{
		canary:        withFinalizer,
		flaggerClient: cs,
		ctrl:          &Controller{flaggerClient: cs},
	}

	tables := []struct {
		mock   fixture
		canary *flaggerv1.Canary
		expErr bool
	}{
		{newDeploymentFixture(nil), withFinalizer, false},
		{m, m.canary, true},
	}

	for _, table := range tables {
		err := table.mock.ctrl.removeFinalizer(table.canary)
		if table.expErr {
			require.NotNil(t, err)
		} else {
			require.Nil(t, err)
		}
	}
}

func TestFinalizer_MetadataPatchOnConflict(t *testing.T) {
	for _, tc := range []struct {
		name         string
		change       func(*Controller, *flaggerv1.Canary) error
		before       []string
		first, retry string
	}{
		{"add", (*Controller).addFinalizer, nil, `["finalizer.flagger.app"]`, `["other.example/controller","finalizer.flagger.app"]`},
		{"remove", (*Controller).removeFinalizer, []string{finalizer}, `[]`, `["other.example/controller"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cd := newDeploymentTestCanary()
			cd.ResourceVersion = "10"
			cd.Finalizers = tc.before
			latest := cd.DeepCopy()
			latest.ResourceVersion = "11"
			latest.Finalizers = append(latest.Finalizers, "other.example/controller")
			client := fakeFlagger.NewSimpleClientset(latest)
			first := true
			client.PrependReactor("patch", "canaries", func(a k8sTesting.Action) (bool, runtime.Object, error) {
				if first {
					first = false
					return true, nil, apierrors.NewConflict(a.GetResource().GroupResource(), cd.Name, fmt.Errorf("stale version"))
				}
				return false, nil, nil
			})

			require.NoError(t, tc.change(&Controller{flaggerClient: client}, cd))
			actions := client.Actions()
			require.Len(t, actions, 3)
			// Check the entire patch so an accidental spec write fails the test.
			checkPatch := func(action k8sTesting.Action, version, finalizers string) {
				t.Helper()
				require.Equal(t, "patch", action.GetVerb())
				patch := action.(k8sTesting.PatchAction)
				require.Equal(t, types.MergePatchType, patch.GetPatchType())
				want := fmt.Sprintf(`{"metadata":{"resourceVersion":%q,"finalizers":%s}}`, version, finalizers)
				require.JSONEq(t, want, string(patch.GetPatch()))
			}
			checkPatch(actions[0], cd.ResourceVersion, tc.first)
			require.Equal(t, "get", actions[1].GetVerb())
			checkPatch(actions[2], latest.ResourceVersion, tc.retry)
		})
	}
}
