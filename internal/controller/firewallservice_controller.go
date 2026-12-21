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
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	l2smv1 "github.com/Networks-it-uc3m/L2S-M/api/v1"
	"github.com/Networks-it-uc3m/L2S-M/internal/env"
	"github.com/Networks-it-uc3m/L2S-M/internal/networkannotation"
	"github.com/Networks-it-uc3m/L2S-M/internal/protection"
	"github.com/Networks-it-uc3m/L2S-M/internal/sdnclient"
	"github.com/Networks-it-uc3m/L2S-M/internal/talpainterface"
	"github.com/Networks-it-uc3m/L2S-M/internal/utils"
	dp "github.com/Networks-it-uc3m/l2sm-switch/pkg/datapath"
)

// firewallServiceRetryInterval is how often a FirewallService in Error is checked again.
const firewallServiceRetryInterval = 30 * time.Second

// firewallServiceFinalizer makes Kubernetes wait, before deleting a FirewallService,
// until the operator has given the server back to the production network.
const firewallServiceFinalizer = "l2sm.l2sm.k8s.local/firewallservice-cleanup"

// FirewallServiceReconciler reconciles a FirewallService object
type FirewallServiceReconciler struct {
	client.Client
	Scheme         *runtime.Scheme
	InternalClient sdnclient.Client
}

// +kubebuilder:rbac:groups=l2sm.l2sm.k8s.local,resources=firewallservices,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=l2sm.l2sm.k8s.local,resources=firewallservices/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=l2sm.l2sm.k8s.local,resources=firewallservices/finalizers,verbs=update
// +kubebuilder:rbac:groups=l2sm.l2sm.k8s.local,resources=l2networks,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;update;patch;delete

// Reconcile makes sure the firewall of a FirewallService exists and, according to
// spec.active, isolates the server behind it, inside the production network:
// physically (node wiring, rewire.sh) and logically (its switch port out of the
// production network in the SDN controller, second layer).
func (r *FirewallServiceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := logf.FromContext(ctx)

	// Fetch the FirewallService that triggered this reconciliation
	var sp l2smv1.FirewallService
	if err := r.Get(ctx, req.NamespacedName, &sp); err != nil {
		// Deleted in the meantime: nothing to do
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	logger.Info("Reconciling FirewallService", "active", sp.Spec.Active)

	// Being deleted: give the server back before Kubernetes removes the children
	if !sp.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &sp)
	}
	// Make sure our finalizer is there (from the very first Reconcile)
	if controllerutil.AddFinalizer(&sp, firewallServiceFinalizer) {
		if err := r.Update(ctx, &sp); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil // the update triggers a new Reconcile
	}

	// 1. The production network must exist (the server and the firewall live in it)
	var network l2smv1.L2Network
	err := r.Get(ctx, types.NamespacedName{Name: sp.Spec.Network, Namespace: sp.Namespace}, &network)
	if apierrors.IsNotFound(err) {
		return r.setErrorStatus(ctx, &sp, fmt.Sprintf("L2Network %s does not exist", sp.Spec.Network))
	} else if err != nil {
		return ctrl.Result{}, err
	}

	// 2. The podSelector must match exactly one pod
	selector, err := metav1.LabelSelectorAsSelector(&sp.Spec.PodSelector)
	if err != nil {
		return r.setErrorStatus(ctx, &sp, fmt.Sprintf("invalid podSelector: %v", err))
	}
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(sp.Namespace),
		client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return ctrl.Result{}, err
	}
	if len(pods.Items) != 1 {
		return r.setErrorStatus(ctx, &sp, fmt.Sprintf("podSelector matches %d pods (expected exactly 1)", len(pods.Items)))
	}
	server := pods.Items[0]

	// 3. The server must be attached to the production network (its annotation never
	// changes: isolating it does not move it to another network)
	serverNetworks, err := podNetworkNames(&server)
	if err != nil {
		return r.setErrorStatus(ctx, &sp, fmt.Sprintf("cannot read %s annotation of pod %s: %v",
			networkannotation.L2SM_NETWORK_ANNOTATION, server.Name, err))
	}
	if !slices.Contains(serverNetworks, sp.Spec.Network) {
		return r.setErrorStatus(ctx, &sp, fmt.Sprintf("pod %s is not attached to %s (attached to: %v)",
			server.Name, sp.Spec.Network, serverNetworks))
	}

	// 4. Make sure the firewall exists (created and owned by this FirewallService),
	// on the server node, with the server IP in the production network
	serverIP, err := podNetworkIP(&server, sp.Spec.Network)
	if err != nil {
		return r.setErrorStatus(ctx, &sp, fmt.Sprintf("cannot get the IP of pod %s: %v", server.Name, err))
	}
	if server.Spec.NodeName == "" {
		return r.setErrorStatus(ctx, &sp, fmt.Sprintf("pod %s is not scheduled on a node yet", server.Name))
	}
	firewallName := protection.FirewallName(&sp)
	var firewall corev1.Pod
	err = r.Get(ctx, types.NamespacedName{Name: firewallName, Namespace: sp.Namespace}, &firewall)
	if apierrors.IsNotFound(err) {
		newFirewall := protection.BuildFirewall(&sp, serverIP, server.Spec.NodeName, sdnController())
		if err := controllerutil.SetControllerReference(&sp, newFirewall, r.Scheme); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Create(ctx, newFirewall); err != nil {
			return ctrl.Result{}, err
		}
		logger.Info("Firewall created", "firewall", firewallName, "node", server.Spec.NodeName, "serverIP", serverIP)
	} else if err != nil {
		return ctrl.Result{}, err
	} else if !metav1.IsControlledBy(&firewall, &sp) {
		return r.setErrorStatus(ctx, &sp, fmt.Sprintf("pod %s already exists and is not owned by this FirewallService", firewallName))
	} else if firewall.Status.Phase == corev1.PodFailed {
		// Nobody replaces a bare pod: delete it, the next Reconcile creates it again
		if err := r.Delete(ctx, &firewall); client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
		logger.Info("Failed firewall pod deleted, it will be created again", "firewall", firewallName)
	}
	firewallReady := firewall.DeletionTimestamp == nil && firewallPodReady(&firewall)

	// 5. Isolate or release the server according to spec.active. The status remembers
	//    what has been done, and is saved after each layer.
	//    active=true : (a) rewire attach (physical)  then (b) server port out of production (logical)
	//    active=false: (a) server port back in production then (b) rewire detach
	physical := sp.Status.PhysicallyIsolated
	logical := sp.Status.LogicallyIsolated
	switch {
	case sp.Spec.Active && (!physical || !logical):
		// Never isolate the server behind a closed door
		if !firewallReady {
			return ctrl.Result{}, r.setStatus(ctx, &sp, l2smv1.FirewallServicePhasePending,
				"waiting for the firewall before isolating the server", server.Name)
		}
		if !physical {
			done, err := r.runRewire(ctx, &sp, &server, protection.RewireAttach)
			if err != nil {
				return r.setErrorStatus(ctx, &sp, fmt.Sprintf("physical isolation failed: %v", err))
			}
			if !done {
				return ctrl.Result{}, r.setStatus(ctx, &sp, l2smv1.FirewallServicePhasePending,
					"isolating the server (rewire attach running)", server.Name)
			}
			physical = true
			sp.Status.PhysicallyIsolated = true
			if err := r.Status().Update(ctx, &sp); err != nil {
				return ctrl.Result{}, err
			}
			logger.Info("Server physically isolated behind the firewall", "server", server.Name)
		}
		if !logical {
			if err := r.setServerPort(&server, &network, false); err != nil {
				return r.setErrorStatus(ctx, &sp, fmt.Sprintf("cannot take pod %s out of %s: %v", server.Name, sp.Spec.Network, err))
			}
			logical = true
			sp.Status.LogicallyIsolated = true
			if err := r.Status().Update(ctx, &sp); err != nil {
				return ctrl.Result{}, err
			}
			logger.Info("Server port taken out of the production network", "server", server.Name, "network", sp.Spec.Network)
		}
	case !sp.Spec.Active && (physical || logical):
		if logical {
			if err := r.setServerPort(&server, &network, true); err != nil {
				return r.setErrorStatus(ctx, &sp, fmt.Sprintf("cannot put pod %s back into %s: %v", server.Name, sp.Spec.Network, err))
			}
			logical = false
			sp.Status.LogicallyIsolated = false
			if err := r.Status().Update(ctx, &sp); err != nil {
				return ctrl.Result{}, err
			}
			logger.Info("Server port back in the production network", "server", server.Name, "network", sp.Spec.Network)
		}
		if physical {
			done, err := r.runRewire(ctx, &sp, &server, protection.RewireDetach)
			if err != nil {
				return r.setErrorStatus(ctx, &sp, fmt.Sprintf("reconnecting the server failed: %v", err))
			}
			if !done {
				return ctrl.Result{}, r.setStatus(ctx, &sp, l2smv1.FirewallServicePhasePending,
					"reconnecting the server (rewire detach running)", server.Name)
			}
			physical = false
			sp.Status.PhysicallyIsolated = false
			if err := r.Status().Update(ctx, &sp); err != nil {
				return ctrl.Result{}, err
			}
			logger.Info("Server physically reconnected to the switch", "server", server.Name)
		}
	}

	// 6. Report the resulting state
	phase, message := l2smv1.FirewallServicePhasePending, "waiting for the firewall to start"
	switch {
	case physical && logical && firewallReady:
		phase, message = l2smv1.FirewallServicePhaseProtected, "server isolated behind the firewall"
	case physical && logical:
		message = "server isolated but the firewall bridge is down (service unreachable)"
	case physical || logical:
		message = "server partially isolated"
	case firewallReady:
		phase, message = l2smv1.FirewallServicePhaseReady, "firewall running; server not isolated yet"
	}
	if err := r.setStatus(ctx, &sp, phase, message, server.Name); err != nil {
		return ctrl.Result{}, err
	}
	logger.Info("FirewallService reconciled", "phase", phase, "message", message, "server", server.Name,
		"physicallyIsolated", physical, "logicallyIsolated", logical)
	return ctrl.Result{}, nil
}

// finalize releases the server (logical, then physical) and removes the finalizer,
// so that Kubernetes can delete the FirewallService and then its child, the firewall.
// While the finalizer is there the firewall stays alive (detach does not need it anyway).
func (r *FirewallServiceReconciler) finalize(ctx context.Context, sp *l2smv1.FirewallService) (ctrl.Result, error) {
	logger := logf.FromContext(ctx)
	if !controllerutil.ContainsFinalizer(sp, firewallServiceFinalizer) {
		return ctrl.Result{}, nil
	}
	logger.Info("Releasing the server before deleting the FirewallService")

	server, err := r.serverPod(ctx, sp)
	if err != nil {
		return r.setErrorStatus(ctx, sp, fmt.Sprintf("cannot release the server: %v", err))
	}
	if server != nil {
		// 1. Logical: server port back into the production network
		if sp.Status.LogicallyIsolated {
			var production l2smv1.L2Network
			err := r.Get(ctx, types.NamespacedName{Name: sp.Spec.Network, Namespace: sp.Namespace}, &production)
			if err != nil && !apierrors.IsNotFound(err) {
				return r.setErrorStatus(ctx, sp, fmt.Sprintf("cannot release the server: %v", err))
			}
			if err == nil { // without the network there is nothing to put the port back into
				if err := r.setServerPort(server, &production, true); err != nil {
					return r.setErrorStatus(ctx, sp, fmt.Sprintf("cannot put pod %s back into %s: %v", server.Name, sp.Spec.Network, err))
				}
				logger.Info("Server port back in the production network", "server", server.Name)
			}
			sp.Status.LogicallyIsolated = false
			if err := r.Status().Update(ctx, sp); err != nil {
				return ctrl.Result{}, err
			}
		}

		// 2. Physical: firewall cable deleted, switch cable back and up
		if sp.Status.PhysicallyIsolated {
			done, err := r.runRewire(ctx, sp, server, protection.RewireDetach)
			if err != nil {
				return r.setErrorStatus(ctx, sp, fmt.Sprintf("reconnecting the server failed: %v", err))
			}
			if !done {
				return ctrl.Result{}, nil // the rewire pod status change will trigger a new Reconcile
			}
			sp.Status.PhysicallyIsolated = false
			if err := r.Status().Update(ctx, sp); err != nil {
				return ctrl.Result{}, err
			}
			logger.Info("Server physically reconnected to the switch", "server", server.Name)
		}
	}

	// 3. Done: let Kubernetes delete the FirewallService (and then the firewall)
	controllerutil.RemoveFinalizer(sp, firewallServiceFinalizer)
	if err := r.Update(ctx, sp); err != nil {
		return ctrl.Result{}, err
	}
	logger.Info("Server released, FirewallService can be deleted")
	return ctrl.Result{}, nil
}

// serverPod returns the pod matched by the podSelector, or nil if there is none
// (nothing to release). More than one pod is an error.
func (r *FirewallServiceReconciler) serverPod(ctx context.Context, sp *l2smv1.FirewallService) (*corev1.Pod, error) {
	selector, err := metav1.LabelSelectorAsSelector(&sp.Spec.PodSelector)
	if err != nil {
		return nil, err
	}
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(sp.Namespace),
		client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return nil, err
	}
	switch len(pods.Items) {
	case 0:
		return nil, nil
	case 1:
		return &pods.Items[0], nil
	default:
		return nil, fmt.Errorf("podSelector matches %d pods", len(pods.Items))
	}
}

// runRewire gathers the wiring data and runs rewire.sh with the given action in a
// one-shot pod on the server node. It returns true once that pod has finished OK.
func (r *FirewallServiceReconciler) runRewire(ctx context.Context, sp *l2smv1.FirewallService,
	server *corev1.Pod, action string) (bool, error) {
	target, err := r.rewireTarget(ctx, sp, server, action)
	if err != nil {
		return false, err
	}
	return r.rewire(ctx, sp, action, target)
}

// rewireTarget finds everything rewire.sh needs: node, server interface, firewall pod
// and the switch-side interface of the server attachment (named by L2S-M from the
// node, the overlay provider and the port number). Detach does not need the
// firewall: if it is gone, the server is reconnected anyway.
func (r *FirewallServiceReconciler) rewireTarget(ctx context.Context, sp *l2smv1.FirewallService,
	server *corev1.Pod, action string) (protection.RewireTarget, error) {
	serverIf, port, err := podInterface(server, sp.Spec.Network)
	if err != nil {
		return protection.RewireTarget{}, fmt.Errorf("server: %w", err)
	}
	target := protection.RewireTarget{
		Node:        server.Spec.NodeName,
		ServerPod:   server.Name,
		ServerIf:    serverIf,
		FirewallPod: protection.RewireNoFirewall,
		SwitchIf:    talpainterface.GetIfName(server.Spec.NodeName, l2smv1.OVERLAY_PROVIDER, port),
	}
	fw, err := r.firewallPod(ctx, sp)
	if err != nil {
		if action == protection.RewireDetach {
			return target, nil // no firewall: reconnect the server anyway
		}
		return protection.RewireTarget{}, err
	}
	// A node bridge can only join cables of the same node
	if fw.Spec.NodeName != server.Spec.NodeName {
		return protection.RewireTarget{}, fmt.Errorf("firewall on node %s but server on node %s: physical isolation needs both on the same node",
			fw.Spec.NodeName, server.Spec.NodeName)
	}
	target.FirewallPod = fw.Name
	return target, nil
}

// rewire runs one rewire action in its own pod: creates it if missing, waits while it
// runs, deletes it once it has succeeded (returns true). A failed pod is kept so that
// its logs can be read (kubectl logs <pod>); deleting it by hand retries the action.
func (r *FirewallServiceReconciler) rewire(ctx context.Context, sp *l2smv1.FirewallService,
	action string, target protection.RewireTarget) (bool, error) {
	// Never two rewire pods at once: wait for (and clean up) the opposite action
	other := protection.RewireDetach
	if action == protection.RewireDetach {
		other = protection.RewireAttach
	}
	var otherPod corev1.Pod
	err := r.Get(ctx, types.NamespacedName{Name: protection.RewirePodName(sp, other), Namespace: sp.Namespace}, &otherPod)
	if err == nil {
		if otherPod.Status.Phase != corev1.PodSucceeded && otherPod.Status.Phase != corev1.PodFailed {
			return false, nil
		}
		if err := r.Delete(ctx, &otherPod); client.IgnoreNotFound(err) != nil {
			return false, err
		}
	} else if !apierrors.IsNotFound(err) {
		return false, err
	}

	var pod corev1.Pod
	err = r.Get(ctx, types.NamespacedName{Name: protection.RewirePodName(sp, action), Namespace: sp.Namespace}, &pod)
	if apierrors.IsNotFound(err) {
		newPod := protection.BuildRewirePod(sp, action, target)
		if err := controllerutil.SetControllerReference(sp, newPod, r.Scheme); err != nil {
			return false, err
		}
		if err := r.Create(ctx, newPod); err != nil {
			return false, err
		}
		logf.FromContext(ctx).Info("Rewire pod created", "pod", newPod.Name, "action", action,
			"serverIf", target.ServerIf, "firewall", target.FirewallPod, "switchIf", target.SwitchIf)
		return false, nil
	} else if err != nil {
		return false, err
	}

	switch pod.Status.Phase {
	case corev1.PodSucceeded:
		if err := r.Delete(ctx, &pod); client.IgnoreNotFound(err) != nil {
			return false, err
		}
		return true, nil
	case corev1.PodFailed:
		return false, fmt.Errorf("rewire %s failed: see 'kubectl logs %s', delete that pod to retry", action, pod.Name)
	default:
		return false, nil // still running: the pod status change will trigger a new Reconcile
	}
}

// firewallPod returns the running firewall pod of a FirewallService.
func (r *FirewallServiceReconciler) firewallPod(ctx context.Context, sp *l2smv1.FirewallService) (*corev1.Pod, error) {
	var fwPods corev1.PodList
	if err := r.List(ctx, &fwPods, client.InNamespace(sp.Namespace), client.MatchingLabels{
		"app":                   protection.FirewallAppLabel,
		"l2sm/firewall-service": sp.Name,
	}); err != nil {
		return nil, err
	}
	for i := range fwPods.Items {
		p := &fwPods.Items[i]
		if p.DeletionTimestamp == nil && p.Status.Phase == corev1.PodRunning {
			return p, nil
		}
	}
	return nil, fmt.Errorf("no running firewall pod")
}

// firewallPodReady reports whether the firewall pod is Ready: its readiness probe
// passes only while br0 is up (net1 plugged in and the production network in ONOS).
func firewallPodReady(pod *corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

// podInterface returns the interface name (net1, net2...) and the switch port number
// of the pod attachment to the given L2Network. Multus names the interfaces net1,
// net2... in annotation order, and every L2S-M attachment overlay-...-vethN is port N
// of the node switch (and node bridge brN).
func podInterface(pod *corev1.Pod, network string) (string, int, error) {
	l2smNetworks, err := networkannotation.ExtractNetworks(
		pod.Annotations[networkannotation.L2SM_NETWORK_ANNOTATION], pod.Namespace)
	if err != nil {
		return "", 0, err
	}
	multusNetworks, err := networkannotation.ExtractNetworks(
		pod.Annotations[networkannotation.MULTUS_ANNOTATION_KEY], pod.Namespace)
	if err != nil {
		return "", 0, err
	}
	if len(multusNetworks) != len(l2smNetworks) {
		return "", 0, fmt.Errorf("pod %s: mismatched l2sm and Multus annotations", pod.Name)
	}
	index := networkAnnotationIndex(l2smNetworks, network)
	if index == -1 {
		return "", 0, fmt.Errorf("pod %s is not attached to %s", pod.Name, network)
	}
	portNumber, err := utils.GetPortNumberFromNetAttachDef(multusNetworks[index].Name)
	if err != nil {
		return "", 0, err
	}
	port, err := strconv.Atoi(portNumber)
	if err != nil {
		return "", 0, fmt.Errorf("pod %s: port number %q of %s is not a number", pod.Name, portNumber, multusNetworks[index].Name)
	}
	return fmt.Sprintf("net%d", index+1), port, nil
}

// sdnPort returns the SDN controller port of the pod attachment to the given network:
// the switch of its node + the port number of its attachment, e.g. of:fa97dd6bd2e32553/1.
func sdnPort(pod *corev1.Pod, network string) (string, error) {
	_, port, err := podInterface(pod, network)
	if err != nil {
		return "", err
	}
	ofID := fmt.Sprintf("of:%s", dp.GenerateID(dp.GetSwitchName(dp.DatapathParams{
		NodeName: pod.Spec.NodeName, ProviderName: l2smv1.OVERLAY_PROVIDER})))
	return fmt.Sprintf("%s/%d", ofID, port), nil
}

// setServerPort takes the server switch port out of the production network in the SDN
// controller (attached=false) or puts it back (attached=true). Out of every network the
// switch forwards nothing through that port: the second layer of the isolation. The pod
// annotation does not change: the server still belongs to the production network.
func (r *FirewallServiceReconciler) setServerPort(pod *corev1.Pod, network *l2smv1.L2Network, attached bool) error {
	port, err := sdnPort(pod, network.Name)
	if err != nil {
		return err
	}
	payload := sdnclient.VnetPayload{NetworkId: network.Name, Port: []string{port}}
	if attached {
		if err := r.InternalClient.AttachPodToNetwork(network.Spec.Type, payload); err != nil {
			return fmt.Errorf("could not attach port %s to %s: %w", port, network.Name, err)
		}
		return nil
	}
	if err := r.InternalClient.DetachPodFromNetwork(network.Spec.Type, payload); err != nil {
		return fmt.Errorf("could not detach port %s from %s: %w", port, network.Name, err)
	}
	return nil
}

// setStatus writes the phase, message and server pod in the status.
func (r *FirewallServiceReconciler) setStatus(ctx context.Context, sp *l2smv1.FirewallService, phase, message, serverPod string) error {
	sp.Status.Phase = phase
	sp.Status.Message = message
	sp.Status.ServerPod = serverPod
	return r.Status().Update(ctx, sp)
}

// setErrorStatus sets the Error phase and its reason in the status, and asks to be
// reconciled again later (the user may create the missing network or pod meanwhile).
func (r *FirewallServiceReconciler) setErrorStatus(ctx context.Context, sp *l2smv1.FirewallService, msg string) (ctrl.Result, error) {
	logf.FromContext(ctx).Info("FirewallService not ready", "reason", msg)
	sp.Status.Phase = l2smv1.FirewallServicePhaseError
	sp.Status.Message = msg
	sp.Status.ServerPod = ""
	if err := r.Status().Update(ctx, sp); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: firewallServiceRetryInterval}, nil
}

// podNetworkNames returns the names of the L2Networks listed in the pod's
// l2sm/networks annotation, parsed with the same helper used by the rest of L2S-M.
func podNetworkNames(pod *corev1.Pod) ([]string, error) {
	networks, err := networkannotation.ExtractNetworks(
		pod.Annotations[networkannotation.L2SM_NETWORK_ANNOTATION], pod.Namespace)
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, network := range networks {
		names = append(names, network.Name)
	}
	return names, nil
}

// podNetworkIP returns the IP (without mask) of the pod in the given L2Network,
// as written in its l2sm/networks annotation.
func podNetworkIP(pod *corev1.Pod, network string) (string, error) {
	networks, err := networkannotation.ExtractNetworks(
		pod.Annotations[networkannotation.L2SM_NETWORK_ANNOTATION], pod.Namespace)
	if err != nil {
		return "", err
	}
	for _, entry := range networks {
		if entry.Name == network && len(entry.IPAddresses) > 0 {
			return strings.Split(entry.IPAddresses[0], "/")[0], nil
		}
	}
	return "", fmt.Errorf("no IP for network %s in the %s annotation",
		network, networkannotation.L2SM_NETWORK_ANNOTATION)
}

// sdnController returns the SDN controller address and credentials,
// built the same way as in the other L2S-M controllers.
func sdnController() protection.SDNController {
	return protection.SDNController{
		URL:  fmt.Sprintf("http://%s:%s/onos", env.GetControllerIP(), env.GetControllerPort()),
		Auth: "karaf:karaf",
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *FirewallServiceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.InternalClient == nil {
		clientConfig := sdnclient.ClientConfig{
			BaseURL:  fmt.Sprintf("http://%s:%s/onos", env.GetControllerIP(), env.GetControllerPort()),
			Username: "karaf", Password: "karaf"}
		internalClient, err := sdnclient.NewClient(sdnclient.InternalType, clientConfig)
		if err != nil {
			return err
		}
		r.InternalClient = internalClient
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&l2smv1.FirewallService{}).
		Owns(&corev1.Pod{}). // the firewall pod and the one-shot rewire pods
		Named("firewallservice").
		Complete(r)
}
