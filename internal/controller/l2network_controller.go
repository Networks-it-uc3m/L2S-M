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
	"slices"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"

	l2smv1 "github.com/Networks-it-uc3m/L2S-M/api/v1"
	"github.com/Networks-it-uc3m/L2S-M/internal/env"
	"github.com/Networks-it-uc3m/L2S-M/internal/sdnclient"
	"github.com/Networks-it-uc3m/L2S-M/internal/utils"
)

// L2NetworkReconciler reconciles a L2Network object
type L2NetworkReconciler struct {
	client.Client
	APIReader client.Reader
	Log       logr.Logger
	Scheme    *runtime.Scheme

	// Manages interactions with the onos SDN Controller.
	InternalClient    sdnclient.Client
	SwitchesNamespace string
	attachmentRPC     attachmentRPC
	providerClient    func(string) (sdnclient.Client, error)
}

//+kubebuilder:rbac:groups=l2sm.l2sm.k8s.local,resources=l2networks,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=l2sm.l2sm.k8s.local,resources=l2networks/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=l2sm.l2sm.k8s.local,resources=l2networks/finalizers,verbs=update

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the L2Network object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.17.0/pkg/reconcile
func (r *L2NetworkReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// log := r.Log.WithValues("l2network", req.NamespacedName)

	// Fetch the L2Network instance
	network := &l2smv1.L2Network{}

	err := (allocationStore{Client: r.Client, Reader: r.APIReader}).reader().Get(ctx, req.NamespacedName, network)
	if err != nil {
		logger.Error(err, "unable to fetch L2Network")
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Check if the object is being deleted
	if network.GetDeletionTimestamp() != nil {
		if slices.Contains(network.GetFinalizers(), l2smFinalizer) {
			done, err := r.deleteIDS(ctx, network)
			if err != nil {
				return ctrl.Result{}, err
			}
			if !done {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			if network.Spec.Provider != nil || network.Status.InterClusterAttachment != nil {
				if err := r.retire(ctx, network); err != nil {
					return r.attachmentFailure(ctx, network, err)
				}
			}
			// The object is being deleted
			exists, checkErr := r.InternalClient.CheckNetworkExists(network.Spec.Type, network.Name)
			if checkErr != nil {
				return ctrl.Result{}, checkErr
			}
			if exists {
				if err := r.InternalClient.DeleteNetwork(network.Spec.Type, network.Name); err != nil {
					// If fail to delete the external dependency here, return with error
					// so that it can be retried
					logger.Error(err, "couldn't delete network in sdn controller")
					return ctrl.Result{}, err
				}
			}

			if err := (allocationStore{Client: r.Client, Reader: r.APIReader}).releaseOwnedPorts(ctx, r.SwitchesNamespace, networkPortOwner(network)); err != nil {
				return ctrl.Result{}, err
			}
			// Remove our finalizer from the list and update it.
			network.SetFinalizers(utils.RemoveString(network.GetFinalizers(), l2smFinalizer))
			if err := r.Update(ctx, network); err != nil {
				logger.Error(err, "couldn't remove finalizer to l2network")
				return ctrl.Result{}, err
			}
		}

		// Stop reconciliation as the item is being deleted
		return ctrl.Result{}, nil
	}

	// A finalizer protects cleanup. It does not certify that setup succeeded.
	if network.Spec.Provider != nil || network.Status.InterClusterAttachment != nil {
		return r.reconcileInter(ctx, network)
	}
	if !slices.Contains(network.GetFinalizers(), l2smFinalizer) {
		if err := r.ensureNetwork(network, r.InternalClient); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.updateControllerStatus(ctx, network, l2smv1.OfflineStatus); err != nil {
			return ctrl.Result{}, err
		}
		network.SetFinalizers(append(network.GetFinalizers(), l2smFinalizer))
		if err := r.Update(ctx, network); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.ensureIDS(ctx, network); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.updateControllerStatus(ctx, network, l2smv1.OnlineStatus); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *L2NetworkReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.APIReader = mgr.GetAPIReader()
	var err error

	// Initialize the InternalClient with the base URL of the SDN controller
	clientConfig := sdnclient.ClientConfig{BaseURL: fmt.Sprintf("http://%s:%s/onos", env.GetControllerIP(), env.GetControllerPort()), Username: "karaf", Password: "karaf"}

	r.InternalClient, err = sdnclient.NewClient(sdnclient.InternalType, clientConfig)
	if err != nil {
		r.Log.Error(err, "failed to initiate session with sdn controller")
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&l2smv1.L2Network{}). // Watch for changes to primary resource L2Network
		Watches(&l2smv1.NetworkEdgeDevice{}, handler.EnqueueRequestsFromMapFunc(r.networksForNED)).
		Complete(r)
}

func (r *L2NetworkReconciler) updateControllerStatus(ctx context.Context, network *l2smv1.L2Network, status l2smv1.ConnectivityStatus) error {

	store := allocationStore{Client: r.Client, Reader: r.APIReader}
	err := store.updateNetwork(ctx, client.ObjectKeyFromObject(network), func(current *l2smv1.L2Network) error {
		current.Status.InternalConnectivity = &status
		return nil
	})
	if err != nil {
		return err
	}
	return store.reader().Get(ctx, client.ObjectKeyFromObject(network), network)

}
