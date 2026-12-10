// Copyright 2024 Universidad Carlos III de Madrid
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controller

import (
	"context"
	"fmt"

	"time"

	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	corev1 "k8s.io/api/core/v1"

	l2smv1 "github.com/Networks-it-uc3m/L2S-M/api/v1"

	"github.com/go-logr/logr"
)

// CcipsInterOverlayReconciler reconciles a CcipsInterOverlay object
type CcipsInterOverlayReconciler struct {
	client.Client
	Scheme    *runtime.Scheme
	APIReader client.Reader
	Now       func() time.Time
}

// +kubebuilder:rbac:groups=l2sm.l2sm.k8s.local,resources=ccipsinteroverlays,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=l2sm.l2sm.k8s.local,resources=ccipsinteroverlays/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=l2sm.l2sm.k8s.local,resources=ccipsinteroverlays/finalizers,verbs=update

func interConfigMapName(ccips *l2smv1.CcipsInterOverlay) string {
	return ccips.Name + "-inter-tunnels"
}

func (r *CcipsInterOverlayReconciler) getStoredTunnels(
	ctx context.Context,
	ccips *l2smv1.CcipsInterOverlay,
) (*corev1.ConfigMap, StoredTunnelMap, error) {

	return (ccipsTunnelStore{Client: r.Client, reader: r.APIReader, scheme: r.Scheme, owner: ccips, name: interConfigMapName(ccips)}).load(ctx)
}

func (r *CcipsInterOverlayReconciler) saveStoredTunnels(
	ctx context.Context,
	ccips *l2smv1.CcipsInterOverlay,
	cm *corev1.ConfigMap,
	stored StoredTunnelMap,
) error {

	return (ccipsTunnelStore{Client: r.Client, reader: r.APIReader, scheme: r.Scheme, owner: ccips, name: interConfigMapName(ccips)}).save(ctx, cm, stored)
}

func (r *CcipsInterOverlayReconciler) deleteOneStoredTunnel(
	ctx context.Context,
	ccips *l2smv1.CcipsInterOverlay,
	log logr.Logger,
) (bool, error) {
	return (ccipsTunnelStore{Client: r.Client, reader: r.APIReader, scheme: r.Scheme, owner: ccips, name: interConfigMapName(ccips)}).deleteOne(ctx, ccips.Spec.ControllerIP, log)
}

func (r *CcipsInterOverlayReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	ccips := &l2smv1.CcipsInterOverlay{}
	if err := r.Get(ctx, req.NamespacedName, ccips); err != nil {
		log.Error(err, "unable to fetch CcipsInterOverlay")
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// 1. Deletion path
	if !ccips.GetDeletionTimestamp().IsZero() {

		if controllerutil.ContainsFinalizer(ccips, l2smFinalizer) {
			done, err := r.deleteOneStoredTunnel(ctx, ccips, log)
			if err != nil {
				log.Error(err, "failed to delete external tunnel")
				return ctrl.Result{}, err
			}
			if !done {
				return ctrl.Result{Requeue: true}, nil
			}
			controllerutil.RemoveFinalizer(ccips, l2smFinalizer)
			if err := r.Update(ctx, ccips); err != nil {
				log.Error(err, "couldn't remove finalizer from ccips")
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}

	// 2. Ensure finalizer exists
	if !controllerutil.ContainsFinalizer(ccips, l2smFinalizer) {
		controllerutil.AddFinalizer(ccips, l2smFinalizer)
		if err := r.Update(ctx, ccips); err != nil {
			return ctrl.Result{}, err
		}

		// Return here and let the next reconcile do the real work
		return ctrl.Result{}, nil
	}

	_, storedTunnels, err := r.getStoredTunnels(ctx, ccips)

	if err != nil {
		return ctrl.Result{}, err
	}

	allStored := true

	for _, tunnel := range ccips.Spec.Tunnels {
		key := tunnelKey(tunnel.EndpointA, tunnel.EndpointB)
		if stored, exists := storedTunnels[key]; !exists || !ccipsCreated(stored) {
			allStored = false
			break
		}
	}

	if allStored {
		log.Info("all tunnels already stored, skipping")
		return ctrl.Result{}, nil
	}

	// 3. Normal reconcile logic starts here

	// Resolve cluster names to the explicitly configured CCIPs agent addresses.
	ipAddr := make(map[string]string)
	for _, cluster := range ccips.Spec.Clusters {
		if cluster.Name == "" || cluster.Address == "" {
			return ctrl.Result{}, fmt.Errorf("cluster name and CCIPs agent address must be non-empty")
		}
		if _, exists := ipAddr[cluster.Name]; exists {
			return ctrl.Result{}, fmt.Errorf("duplicate cluster name %s", cluster.Name)
		}
		ipAddr[cluster.Name] = cluster.Address
	}

	store := ccipsTunnelStore{Client: r.Client, reader: r.APIReader, scheme: r.Scheme, owner: ccips, name: interConfigMapName(ccips)}
	var nextAttemptAt time.Time
	for _, tunnel := range ccips.Spec.Tunnels {
		endpointA, endpointB := tunnel.EndpointA, tunnel.EndpointB
		ipA, ok := ipAddr[endpointA]
		if !ok || ipA == "" {
			return ctrl.Result{}, fmt.Errorf("missing IP for endpointA %s", endpointA)
		}
		ipB, ok := ipAddr[endpointB]
		if !ok || ipB == "" {
			return ctrl.Result{}, fmt.Errorf("missing IP for endpointB %s", endpointB)
		}
		reqBody := TunnelRequest{
			Nodes: []RequestNode{
				{IPData: ipA, IPControl: ipA},
				{IPData: ipB, IPControl: ipB},
			},
			EncAlg:       ccipsAlgorithms(ccips.Spec.EncAlg),
			IntAlg:       ccipsAlgorithms(ccips.Spec.IntAlg),
			SoftLifetime: ccipsLifetime(ccips.Spec.SoftLifetime, 1500),
			HardLifetime: ccipsLifetime(ccips.Spec.HardLifetime, 3000),
		}
		delay, err := store.createTunnel(ctx, endpointA, endpointB, fmt.Sprintf("http://%s:5000/ccips", ccips.Spec.ControllerIP), reqBody, r.Now, log)
		if err != nil {
			return ctrl.Result{}, err
		}
		if delay > 0 {
			due := ccipsNow(r.Now).Add(delay)
			if nextAttemptAt.IsZero() || due.Before(nextAttemptAt) {
				nextAttemptAt = due
			}
		}
	}
	result := ctrl.Result{}
	if !nextAttemptAt.IsZero() {
		result.RequeueAfter = nextAttemptAt.Sub(ccipsNow(r.Now))
		if result.RequeueAfter <= 0 {
			result.RequeueAfter = time.Millisecond
		}
	}
	return result, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *CcipsInterOverlayReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.APIReader = mgr.GetAPIReader()
	return ctrl.NewControllerManagedBy(mgr).
		For(&l2smv1.CcipsInterOverlay{}).
		Owns(&corev1.ConfigMap{}).
		Named("ccipsinteroverlay").
		Complete(r)
}
