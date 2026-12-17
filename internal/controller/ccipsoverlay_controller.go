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

	// "math/rand"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	l2smv1 "github.com/Networks-it-uc3m/L2S-M/api/v1"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// CcipsOverlayReconciler reconciles a CcipsOverlay object
type CcipsOverlayReconciler struct {
	client.Client
	Scheme    *runtime.Scheme
	APIReader client.Reader
	Now       func() time.Time
}

type Lifetime = l2smv1.CcipsLifetime

type RequestNode struct {
	IPData    string `json:"ipData"`
	IPControl string `json:"ipControl"`
}

type TunnelRequest struct {
	Nodes        []RequestNode `json:"nodes"`
	EncAlg       []string      `json:"encAlg"`
	IntAlg       []string      `json:"intAlg"`
	SoftLifetime *Lifetime     `json:"softLifetime,omitempty"`
	HardLifetime *Lifetime     `json:"hardLifetime,omitempty"`
}

type StoredTunnel struct {
	ID              string       `json:"id"`
	EndpointA       string       `json:"endpointA"`
	EndpointB       string       `json:"endpointB"`
	State           string       `json:"state"`
	Attempts        int          `json:"attempts,omitempty"`
	AttemptID       string       `json:"attemptId,omitempty"`
	RequestKey      string       `json:"requestKey,omitempty"`
	LastAttemptAt   *metav1.Time `json:"lastAttemptAt,omitempty"`
	NextAttemptAt   *metav1.Time `json:"nextAttemptAt,omitempty"`
	LastError       string       `json:"lastError,omitempty"`
	CreationOutcome string       `json:"creationOutcome,omitempty"`
}

type StoredTunnelMap map[string]StoredTunnel

type CreateTunnelResponse struct {
	ID string `json:"id"`
}

// +kubebuilder:rbac:groups=l2sm.l2sm.k8s.local,resources=ccipsoverlays,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=l2sm.l2sm.k8s.local,resources=ccipsoverlays/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=l2sm.l2sm.k8s.local,resources=ccipsoverlays/finalizers,verbs=update

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the CcipsOverlay object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.23.3/pkg/reconcile

func tunnelKey(a, b string) string {
	return a + "__" + b
}

// func randomID(n int) string {
// 	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
// 	b := make([]byte, n)
// 	for i := range b {
// 		b[i] = letters[rand.Intn(len(letters))]
// 	}
// 	return string(b)
// }

func configMapName(ccips *l2smv1.CcipsOverlay) string {
	return ccips.Name + "-tunnels"
}

func (r *CcipsOverlayReconciler) getStoredTunnels(
	ctx context.Context,
	ccips *l2smv1.CcipsOverlay,
) (*corev1.ConfigMap, StoredTunnelMap, error) {

	return (ccipsTunnelStore{Client: r.Client, reader: r.APIReader, scheme: r.Scheme, owner: ccips, name: configMapName(ccips)}).load(ctx)
}

func (r *CcipsOverlayReconciler) saveStoredTunnels(
	ctx context.Context,
	ccips *l2smv1.CcipsOverlay,
	cm *corev1.ConfigMap,
	stored StoredTunnelMap,
) error {

	return (ccipsTunnelStore{Client: r.Client, reader: r.APIReader, scheme: r.Scheme, owner: ccips, name: configMapName(ccips)}).save(ctx, cm, stored)
}

func (r *CcipsOverlayReconciler) deleteOneStoredTunnel(
	ctx context.Context,
	ccips *l2smv1.CcipsOverlay,
	log logr.Logger,
) (bool, error) {
	return (ccipsTunnelStore{Client: r.Client, reader: r.APIReader, scheme: r.Scheme, owner: ccips, name: configMapName(ccips)}).deleteOne(ctx, ccips.Spec.ControllerIP, log)
}

func (r *CcipsOverlayReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	ccips := &l2smv1.CcipsOverlay{}
	if err := r.Get(ctx, req.NamespacedName, ccips); err != nil {
		log.Error(err, "unable to fetch CcipsOverlay")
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

	// Resolve node IPs
	ipAddr := make(map[string]string)

	for _, nodeName := range ccips.Spec.Nodes {
		node := &corev1.Node{}
		if err := r.Get(ctx, types.NamespacedName{Name: nodeName}, node); err != nil {
			log.Error(err, "unable to fetch Node", "node", nodeName)
			return ctrl.Result{}, err
		}

		for _, addr := range node.Status.Addresses {
			if addr.Type == corev1.NodeInternalIP {
				ipAddr[nodeName] = addr.Address
				break
			}
		}

		if _, ok := ipAddr[nodeName]; !ok {
			return ctrl.Result{}, fmt.Errorf("node %s has no InternalIP", nodeName)
		}

		log.Info("resolved node IP", "node", nodeName, "ip", ipAddr[nodeName])
	}

	store := ccipsTunnelStore{Client: r.Client, reader: r.APIReader, scheme: r.Scheme, owner: ccips, name: configMapName(ccips)}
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
func (r *CcipsOverlayReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.APIReader = mgr.GetAPIReader()
	return ctrl.NewControllerManagedBy(mgr).
		For(&l2smv1.CcipsOverlay{}).
		Owns(&corev1.ConfigMap{}).
		Named("ccipsoverlay").
		Complete(r)
}
