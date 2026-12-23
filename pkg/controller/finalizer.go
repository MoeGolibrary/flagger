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
	"slices"
	"time"

	"go.uber.org/zap/zapcore"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"

	flaggerv1 "github.com/fluxcd/flagger/pkg/apis/flagger/v1beta1"
)

const finalizer = "finalizer.flagger.app"

func (c *Controller) finalize(old interface{}) error {
	canary, ok := old.(*flaggerv1.Canary)
	if !ok {
		return fmt.Errorf("received unexpected object: %v", old)
	}

	_, err := c.flaggerClient.FlaggerV1beta1().Canaries(canary.Namespace).Get(context.TODO(), canary.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get query error: %w", err)
	}

	// Retrieve a controller
	canaryController := c.canaryFactory.Controller(canary.Spec.TargetRef.Kind)

	// Set the status to terminating if not already in that state
	if canary.Status.Phase != flaggerv1.CanaryPhaseTerminating {
		if err := canaryController.SetStatusPhase(canary, flaggerv1.CanaryPhaseTerminating); err != nil {
			return fmt.Errorf("failed to update status: %w", err)
		}

		// record event
		c.recordEventInfof(canary, "Terminating canary %s.%s", canary.Name, canary.Namespace)
	}

	// Resume target scaler so that the targetRef Deployment is not stuck at 0 replicas.
	if canary.Spec.AutoscalerRef != nil {
		scalerReconciler := c.canaryFactory.ScalerReconciler(canary.Spec.AutoscalerRef.Kind)
		if scalerReconciler != nil {
			if err = scalerReconciler.ResumeTargetScaler(canary); err != nil {
				return fmt.Errorf("failed to resume target scaler during finalizing: %w", err)
			}
		}
	}

	// Revert the Kubernetes deployment or daemonset
	err = canaryController.Finalize(canary)
	if err != nil {
		return fmt.Errorf("failed to revert target: %w", err)
	}
	c.logger.Infof("%s.%s kind %s reverted", canary.Name, canary.Namespace, canary.Spec.TargetRef.Kind)

	// Ensure that targetRef has met a ready state
	c.logger.Infof("Checking if canary is ready %s.%s", canary.Name, canary.Namespace)
	backoff := wait.Backoff{
		Duration: time.Second * 3,
		Factor:   2,
		Cap:      canary.GetAnalysisInterval(),
		Steps:    4,
	}
	retry.OnError(backoff, func(err error) bool {
		return err.Error() == "retriable error"
	}, func() error {
		retriable, err := canaryController.IsCanaryReady(canary)
		if err != nil && retriable {
			return errors.New("retriable error")
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("canary not ready during finalizing: %w", err)
	}

	labelSelector, labelValue, ports, _, err := canaryController.GetMetadata(canary)
	if err != nil {
		return fmt.Errorf("failed to get metadata for router finalizing: %w", err)
	}

	// Revert the Kubernetes service
	router := c.routerFactory.KubernetesRouter(canary.Spec.TargetRef.Kind, labelSelector, labelValue, ports)
	if err := router.Finalize(canary); err != nil {
		return fmt.Errorf("failed revert router: %w", err)
	}
	c.logCanaryEvent(canary, fmt.Sprintf("%s.%s router reverted", canary.Name, canary.Namespace), zapcore.InfoLevel)

	// Revert the mesh objects
	if err := c.revertMesh(canary); err != nil {
		return fmt.Errorf("failed to revert mesh: %w", err)
	}

	c.logCanaryEvent(canary, fmt.Sprintf("Finalization complete for %s.%s", canary.Name, canary.Namespace), zapcore.InfoLevel)
	return nil
}

// revertMesh reverts defined mesh provider based upon the implementation's respective Finalize method.
// If the Finalize method encounters and error that is returned, else revert is considered successful.
func (c *Controller) revertMesh(r *flaggerv1.Canary) error {
	provider := c.meshProvider
	if r.Spec.Provider != "" {
		provider = r.Spec.Provider
	}

	meshRouter := c.routerFactory.MeshRouter(provider, "")
	if err := meshRouter.Finalize(r); err != nil {
		return fmt.Errorf("meshRouter.Finlize failed: %w", err)
	}

	c.logCanaryEvent(r, fmt.Sprintf("%s.%s mesh provider %s reverted", r.Name, r.Namespace, provider), zapcore.InfoLevel)
	return nil
}

func hasFinalizer(canary *flaggerv1.Canary) bool {
	return slices.Contains(canary.Finalizers, finalizer)
}

func (c *Controller) addFinalizer(canary *flaggerv1.Canary) error {
	return c.setFinalizer(canary, true)
}

func (c *Controller) removeFinalizer(canary *flaggerv1.Canary) error {
	return c.setFinalizer(canary, false)
}

// setFinalizer avoids round-tripping the typed spec, which can drop explicit
// false values and introduce defaults on fields owned by other controllers.
func (c *Controller) setFinalizer(canary *flaggerv1.Canary, present bool) error {
	client := c.flaggerClient.FlaggerV1beta1().Canaries(canary.Namespace)
	current := canary
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		if current == nil {
			latest, err := client.Get(context.TODO(), canary.Name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			// Leave a replacement object or a changed policy to its own reconciliation.
			if latest.UID != canary.UID || latest.Spec.RevertOnDeletion != canary.Spec.RevertOnDeletion {
				return nil
			}
			current = latest
		}
		if hasFinalizer(current) == present || (present && current.DeletionTimestamp != nil) {
			return nil
		}

		finalizers := slices.Clone(current.Finalizers)
		if present {
			finalizers = append(finalizers, finalizer)
		} else {
			finalizers = slices.DeleteFunc(finalizers, func(f string) bool { return f == finalizer })
		}

		// A merge patch replaces the whole array. Guard it with the version
		// used to build it and refresh the list on conflict.
		patch, err := json.Marshal(map[string]any{
			"metadata": map[string]any{
				"resourceVersion": current.ResourceVersion,
				"finalizers":      finalizers,
			},
		})
		if err != nil {
			return err
		}
		_, err = client.Patch(context.TODO(), canary.Name, types.MergePatchType, patch, metav1.PatchOptions{})
		current = nil
		return err
	})
	if err != nil {
		return fmt.Errorf("patch finalizers for canary %s.%s: %w", canary.Name, canary.Namespace, err)
	}
	return nil
}
