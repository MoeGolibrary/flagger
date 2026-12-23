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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

func TestFinalizer_MetadataOnly(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after []string
		add           bool
	}{
		{"add", nil, []string{finalizer}, true},
		{"append", []string{"other.example/controller"}, []string{"other.example/controller", finalizer}, true},
		{"remove", []string{finalizer, "other.example/controller"}, []string{"other.example/controller"}, false},
		{"remove last", []string{finalizer}, []string{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cd := newDeploymentTestCanary()
			cd.ResourceVersion = "10"
			cd.Finalizers = tc.before
			cd.Spec.RevertOnDeletion = tc.add
			original := cd.DeepCopy()
			client := fakeFlagger.NewSimpleClientset(cd)
			ctrl := &Controller{flaggerClient: client}

			change := ctrl.removeFinalizer
			if tc.add {
				change = ctrl.addFinalizer
			}
			require.NoError(t, change(cd))
			require.Equal(t, original, cd, "the informer object must not be modified")

			actions := client.Actions()
			require.Len(t, actions, 1)
			require.Equal(t, "patch", actions[0].GetVerb())
			patch := actions[0].(k8sTesting.PatchAction)
			require.Equal(t, types.MergePatchType, patch.GetPatchType())
			require.Empty(t, patch.GetSubresource())
			// Check the actual wire payload. A typed fake can drop explicit false
			// values on its own, masking an accidental rewrite of the spec.
			want, err := json.Marshal(tc.after)
			require.NoError(t, err)
			require.JSONEq(t, fmt.Sprintf(`{"metadata":{"resourceVersion":"10","finalizers":%s}}`, want), string(patch.GetPatch()))

			current, err := client.FlaggerV1beta1().Canaries(cd.Namespace).Get(context.Background(), cd.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.ElementsMatch(t, tc.after, current.Finalizers)
			client.ClearActions()
			require.NoError(t, change(current))
			require.Empty(t, client.Actions())
		})
	}
}

func TestFinalizer_Conflict(t *testing.T) {
	for _, add := range []bool{true, false} {
		t.Run(fmt.Sprintf("add=%t", add), func(t *testing.T) {
			cd := newDeploymentTestCanary()
			cd.ResourceVersion = "10"
			cd.Spec.RevertOnDeletion = add
			change := (*Controller).addFinalizer
			want := []string{"other.example/controller", finalizer}
			if !add {
				cd.Finalizers = []string{finalizer}
				change = (*Controller).removeFinalizer
				want = []string{"other.example/controller"}
			}
			// Another controller added its own finalizer after the informer read.
			latest := cd.DeepCopy()
			latest.ResourceVersion = "11"
			latest.Finalizers = append(latest.Finalizers, "other.example/controller")
			client := fakeFlagger.NewSimpleClientset(latest)
			ctrl := &Controller{flaggerClient: client}
			attempts := 0
			client.PrependReactor("patch", "canaries", func(a k8sTesting.Action) (bool, runtime.Object, error) {
				attempts++
				if attempts == 1 {
					return true, nil, apierrors.NewConflict(a.GetResource().GroupResource(), cd.Name, errors.New("stale version"))
				}
				return false, nil, nil
			})
			require.NoError(t, change(ctrl, cd))
			require.Equal(t, 2, attempts)
			actions := client.Actions()
			require.Len(t, actions, 3)
			require.Equal(t, "get", actions[1].GetVerb())
			require.Contains(t, string(actions[2].(k8sTesting.PatchAction).GetPatch()), `"resourceVersion":"11"`)
			current, err := client.FlaggerV1beta1().Canaries(cd.Namespace).Get(context.Background(), cd.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, want, current.Finalizers)
		})
	}
}

func TestFinalizer_PatchError(t *testing.T) {
	cd := newDeploymentTestCanary()
	cd.Spec.RevertOnDeletion = true
	client := fakeFlagger.NewSimpleClientset(cd)
	ctrl := &Controller{flaggerClient: client}
	failure := errors.New("patch denied")
	client.PrependReactor("patch", "canaries", func(k8sTesting.Action) (bool, runtime.Object, error) {
		return true, nil, failure
	})
	require.ErrorIs(t, ctrl.addFinalizer(cd), failure)
	cd.Finalizers = []string{finalizer}
	require.ErrorIs(t, ctrl.removeFinalizer(cd), failure)
	require.Len(t, client.Actions(), 2)
}

func TestFinalizer_StaleAdd(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*flaggerv1.Canary)
	}{
		{"already added", func(cd *flaggerv1.Canary) { cd.Finalizers = []string{finalizer} }},
		{"replacement", func(cd *flaggerv1.Canary) { cd.UID = "replacement" }},
		{"opted out", func(cd *flaggerv1.Canary) { cd.Spec.RevertOnDeletion = false }},
		{"deleting", func(cd *flaggerv1.Canary) { now := metav1.Now(); cd.DeletionTimestamp = &now }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cd := newDeploymentTestCanary()
			cd.Spec.RevertOnDeletion = true
			cd.ResourceVersion = "10"
			latest := cd.DeepCopy()
			latest.ResourceVersion = "11"
			tc.mutate(latest)
			client := fakeFlagger.NewSimpleClientset(latest)
			client.PrependReactor("patch", "canaries", func(a k8sTesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewConflict(a.GetResource().GroupResource(), cd.Name, errors.New("stale version"))
			})
			ctrl := &Controller{flaggerClient: client}
			require.NoError(t, ctrl.addFinalizer(cd))
			require.Len(t, client.Actions(), 2)
			require.Equal(t, "get", client.Actions()[1].GetVerb())
		})
	}
}
