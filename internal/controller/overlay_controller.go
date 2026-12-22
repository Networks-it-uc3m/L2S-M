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
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"time"

	l2smv1 "github.com/Networks-it-uc3m/L2S-M/api/v1"
	"github.com/Networks-it-uc3m/L2S-M/internal/lpminterface"
	"github.com/Networks-it-uc3m/L2S-M/internal/monitoringnetwork"
	"github.com/Networks-it-uc3m/L2S-M/internal/networkannotation"
	"github.com/Networks-it-uc3m/L2S-M/internal/talpainterface"
	"github.com/Networks-it-uc3m/L2S-M/internal/utils"
	nettypes "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	talpav1 "github.com/Networks-it-uc3m/l2sm-switch/api/v1"
)

// OverlayReconciler reconciles a Overlay object
type OverlayReconciler struct {
	APIReader client.Reader
	client.Client
	Scheme                  *runtime.Scheme
	MonitoringClientFactory monitoringnetwork.ClientFactory
}

var setOwnerKeyOverlay = ".metadata.controller.overlay"

// +kubebuilder:rbac:groups=core,resources=configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core,resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=replicasets,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=l2sm.l2sm.k8s.local,resources=overlays,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=l2sm.l2sm.k8s.local,resources=overlays/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=l2sm.l2sm.k8s.local,resources=overlays/finalizers,verbs=update
// +kubebuilder:rbac:groups=k8s.cni.cncf.io,resources=network-attachment-definitions,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=l2sm.l2sm.k8s.local,resources=overlays,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=l2sm.l2sm.k8s.local,resources=overlays/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=l2sm.l2sm.k8s.local,resources=overlays/finalizers,verbs=update

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the Overlay object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.17.0/pkg/reconcile
func (r *OverlayReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {

	var err error
	log := log.FromContext(ctx)

	overlay := &l2smv1.Overlay{}

	if err = r.Get(ctx, req.NamespacedName, overlay); err != nil {
		// we'll ignore not-found errors, since they can't be fixed by an immediate
		// requeue (we'll need to wait for a new notification), and we can get them
		// on deleted requests.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// name of our custom finalizer

	// examine DeletionTimestamp to determine if object is under deletion
	if overlay.ObjectMeta.DeletionTimestamp.IsZero() {
		// The object is not being deleted, so if it does not have our finalizer,
		// then lets add the finalizer and update the object. This is equivalent
		// to registering our finalizer.

		if !controllerutil.ContainsFinalizer(overlay, l2smFinalizer) {

			//if the object is new, we apply default fields in the first iteration
			err = applyOverlayDefaults(overlay)
			if err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to apply overlay defaults: %w", err)
			}

			controllerutil.AddFinalizer(overlay, l2smFinalizer)
			if err = r.Update(ctx, overlay); err != nil {
				return ctrl.Result{}, err
			}
			log.Info("Overlay created", "Overlay", overlay.Name)

		}
	} else {
		// The object is being deleted
		if controllerutil.ContainsFinalizer(overlay, l2smFinalizer) {
			ready, err := r.drainOverlay(ctx, overlay)
			if err != nil {
				return ctrl.Result{}, err
			}
			if !ready {
				return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
			}

			if overlay.Spec.Monitor != nil {
				if err = r.deleteMonitoringNetwork(overlay); err != nil {
					return ctrl.Result{}, err
				}
			}
			// remove our finalizer from the list and update it.
			controllerutil.RemoveFinalizer(overlay, l2smFinalizer)
			if err = r.Update(ctx, overlay); err != nil {
				return ctrl.Result{}, err
			}

		}
		log.Info("Overlay deleted", "Overlay", overlay.Name)
		// Stop reconciliation as the item is being deleted
		return ctrl.Result{}, nil
	}

	var switchReplicaSets appsv1.ReplicaSetList
	if err = r.List(ctx, &switchReplicaSets, client.InNamespace(req.Namespace), client.MatchingFields{setOwnerKeyOverlay: req.Name}); err != nil {
		log.Error(err, "unable to list child ReplicaSets")
		return ctrl.Result{}, err
	}

	if len(switchReplicaSets.Items) == 0 {
		if err = r.createExternalResources(ctx, overlay); err != nil {
			log.Error(err, "unable to create ReplicaSet")
			return ctrl.Result{}, err
		}
		log.Info("Overlay Launched")
		if overlay.Spec.Monitor != nil {
			if err = r.createMonitoringNetwork(overlay); err != nil {
				log.Error(err, "could not create monitoring network")
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{RequeueAfter: time.Second * 20}, nil
	}
	// else {

	// 	//b, _ := json.Marshal(netEdgeDevice.Spec.Neighbors)

	// }

	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *OverlayReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.APIReader = mgr.GetAPIReader()
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &appsv1.ReplicaSet{}, setOwnerKeyOverlay, func(rawObj client.Object) []string {
		// grab the replica set object, extract the owner...
		replicaSet := rawObj.(*appsv1.ReplicaSet)
		owner := metav1.GetControllerOf(replicaSet)
		if owner == nil {
			return nil
		}
		// ...make sure it's a ReplicaSet...
		if owner.APIVersion != apiGVStr || owner.Kind != "Overlay" {
			return nil
		}

		// ...and if so, return it
		return []string{owner.Name}
	}); err != nil {
		return err
	}
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &corev1.ConfigMap{}, setOwnerKeyOverlay, func(rawObj client.Object) []string {
		// grab the replica set object, extract the owner...
		configMap := rawObj.(*corev1.ConfigMap)
		owner := metav1.GetControllerOf(configMap)
		if owner == nil {
			return nil
		}
		// ...make sure it's a ReplicaSet...
		if owner.APIVersion != apiGVStr || owner.Kind != "Overlay" {
			return nil
		}

		// ...and if so, return it
		return []string{owner.Name}
	}); err != nil {
		return err
	}
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &corev1.Service{}, setOwnerKeyOverlay, func(rawObj client.Object) []string {
		// grab the replica set object, extract the owner...
		service := rawObj.(*corev1.Service)
		owner := metav1.GetControllerOf(service)
		if owner == nil {
			return nil
		}
		// ...make sure it's a ReplicaSet...
		if owner.APIVersion != apiGVStr || owner.Kind != "Overlay" {
			return nil
		}

		// ...and if so, return it
		return []string{owner.Name}
	}); err != nil {
		return err
	}
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &nettypes.NetworkAttachmentDefinition{}, setOwnerKeyOverlay, func(rawObj client.Object) []string {
		// grab the replica set object, extract the owner...
		netAttachDef := rawObj.(*nettypes.NetworkAttachmentDefinition)
		owner := metav1.GetControllerOf(netAttachDef)
		if owner == nil {
			return nil
		}
		// ...make sure it's a ReplicaSet...
		if owner.APIVersion != apiGVStr || owner.Kind != "Overlay" {
			return nil
		}

		// ...and if so, return it
		return []string{owner.Name}
	}); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&l2smv1.Overlay{}).
		Owns(&appsv1.ReplicaSet{}).
		Owns(&corev1.ConfigMap{}).
		Owns(&corev1.Service{}).
		Owns(&nettypes.NetworkAttachmentDefinition{}).
		Complete(r)
}

func (r *OverlayReconciler) monitoringClientFactory() monitoringnetwork.ClientFactory {
	if r.MonitoringClientFactory != nil {
		return r.MonitoringClientFactory
	}

	return monitoringnetwork.DefaultClientFactory{}
}

func (r *OverlayReconciler) createMonitoringNetwork(overlay *l2smv1.Overlay) error {
	client, err := r.monitoringClientFactory().Internal()
	if err != nil {
		return err
	}

	manager := monitoringnetwork.Manager{Client: client}
	return manager.Ensure(overlay.Name, l2smv1.OVERLAY_PROVIDER, overlay.Spec.Topology.Nodes)
}

func (r *OverlayReconciler) deleteMonitoringNetwork(overlay *l2smv1.Overlay) error {
	client, err := r.monitoringClientFactory().Internal()
	if err != nil {
		return err
	}

	manager := monitoringnetwork.Manager{Client: client}
	return manager.Delete(overlay.Name)
}

// Fence new allocations before releasing the overlay finalizer. Owned NADs
// are garbage collected together with the other owner-referenced children.
// Never delete by a label alone or dismantle pod/IDS/firewall wiring here.
func (r *OverlayReconciler) drainOverlay(ctx context.Context, overlay *l2smv1.Overlay) (bool, error) {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	var list nettypes.NetworkAttachmentDefinitionList
	if err := reader.List(ctx, &list, client.InNamespace(overlay.Namespace)); err != nil {
		return false, err
	}
	ready := true
	for i := range list.Items {
		nad := &list.Items[i]
		if !metav1.IsControlledBy(nad, overlay) {
			continue
		}
		if nad.Annotations[drainingAnnotation] == "" {
			base := nad.DeepCopy()
			if nad.Annotations == nil {
				nad.Annotations = map[string]string{}
			}
			nad.Annotations[drainingAnnotation] = string(overlay.UID)
			if err := r.Patch(ctx, nad, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
				return false, err
			}
		}
		for key, raw := range nad.Annotations {
			if !strings.HasPrefix(key, reservationPrefix) {
				continue
			}
			var claim portReservation
			if err := json.Unmarshal([]byte(raw), &claim); err != nil {
				return false, fmt.Errorf("read reservation on %s: %w", nad.Name, err)
			}
			if claim.Owner.Kind != legacyNEDOwner {
				ready = false
			}
		}
		// Preserve older pod reservations that only have a used-<node> label.
		for label, value := range nad.Labels {
			if node, ok := strings.CutPrefix(label, networkannotation.NET_ATTACH_LABEL_PREFIX); ok && value == "true" && nad.Annotations[portKey(node)] == "" {
				ready = false
			}
		}
	}
	return ready, nil
}

type OverlayConfigJson struct {
	ControllerIp string `json:"ControllerIp"`
}

type TopologySwitchJson struct {
	Nodes []NodeJson    `json:"Nodes"`
	Links []l2smv1.Link `json:"Links"`
}

type NodeJson struct {
	Name   string `json:"name"`
	NodeIP string `json:"nodeIP"`
}

// createExternalResources is the main orchestrator.
// It calls helpers to build objects, then creates them in the cluster.
func (r *OverlayReconciler) createExternalResources(ctx context.Context, overlay *l2smv1.Overlay) error {

	var extResources []client.Object

	// 1. Build and Create the ConfigMap
	configMap, err := r.buildTopologyConfigMap(overlay)
	if err != nil {
		return fmt.Errorf("failed to build config map: %w", err)
	}
	extResources = append(extResources, configMap)
	// 2. Build and Create Network Attachment Definitions
	netAttachDefs, err := r.buildNetworkAttachmentDefinitions(overlay)
	if err != nil {
		return fmt.Errorf("failed to build net attach defs: %w", err)
	}
	for _, nad := range netAttachDefs {
		extResources = append(extResources, nad)
	}

	// 3. Build and Create Node Resources (ReplicaSets and Services)
	replicaSets, services, err := r.buildNodeResources(overlay, configMap.Name)
	if err != nil {
		return fmt.Errorf("failed to build node resources: %w", err)
	}
	for _, rs := range replicaSets {
		extResources = append(extResources, rs)
	}

	for _, svc := range services {
		extResources = append(extResources, svc)

	}

	if overlay.Spec.Monitor != nil {
		var targets []string
		for _, node := range overlay.Spec.Topology.Nodes {
			// Target the service created in buildNodeResources (port 8090 for lpm-collector)
			name := utils.GenerateSwitchPodName(overlay.Name, node, utils.SlicePacketSwitch)
			serviceName := utils.GenerateServiceName(name)
			// Format: "service-name:8090"
			targets = append(targets, fmt.Sprintf("%s:8090", serviceName))
		}
		var method string
		var config map[string]string

		// if exporter metrics is set, we want ot export the metrics, else we are not building that thing
		if overlay.Spec.Monitor.ExportMetrics != nil {
			method = overlay.Spec.Monitor.ExportMetrics.Method
			config = overlay.Spec.Monitor.ExportMetrics.Config
			lpmExporter := lpminterface.NewExporter(method, overlay.Namespace, config)

			// Build exporter resources. Disclaimer: exporter is the prometheus exporter that retrieves metric from the collector instances.
			exporterDeployment, exporterConfig, exporterService, err := lpmExporter.BuildResources(overlay.Spec.Monitor.ExportMetrics.ServiceAccount, targets)
			if err != nil {
				return fmt.Errorf("failed to build monitoring resources: %w", err)
			}
			extResources = append(extResources, exporterDeployment, exporterConfig, exporterService)
		}

		collectorBuildOptions := lpminterface.CollectorBuildOptions{

			SpreadFactor: &overlay.Spec.Monitor.SpreadFactor,
		}
		if overlay.Spec.Monitor.NetworkCIDR != nil {
			collectorBuildOptions.NetworkCIDR = overlay.Spec.Monitor.NetworkCIDR
		}
		monCont, monCMs, err := lpminterface.BuildMonitoringCollectorResources(
			overlay,
			collectorBuildOptions)
		if err != nil {
			return fmt.Errorf("failed to build collector monitoring resources; continuing without monitoring %w", err)
		}
		for _, rs := range replicaSets {
			lpminterface.AddLPMConfigMapToSps(&rs.Spec.Template.Spec)
			rs.Spec.Template.Spec.Containers = append(rs.Spec.Template.Spec.Containers, *monCont)
			lpminterface.AttachCollectorConfigToReplicaSet(&rs.Spec.Template.Spec, rs.Name)
		}
		for _, cm := range monCMs {
			extResources = append(extResources, cm)
		}
	}

	for _, obj := range extResources {
		if err := controllerutil.SetControllerReference(overlay, obj, r.Scheme); err != nil {
			return fmt.Errorf("failed to set controller reference to obj %s: %w", obj.GetName(), err)
		}
		if err := r.Client.Create(ctx, obj); err != nil {
			return fmt.Errorf("failed to create %s %s: %w", obj.GetObjectKind().GroupVersionKind().Kind, obj.GetName(), err)
		}
	}

	return nil
}

// -----------------------------------------------------------------------------
// Helper Methods
// -----------------------------------------------------------------------------

// buildTopologyConfigMap constructs the ConfigMap containing topology.json and config.json
func (r *OverlayReconciler) buildTopologyConfigMap(overlay *l2smv1.Overlay) (*corev1.ConfigMap, error) {
	// Construct Topology Object
	topologySwitch := talpav1.Topology{}

	// Populate Nodes
	for _, nodeName := range overlay.Spec.Topology.Nodes {
		node := talpav1.Node{
			Name:   nodeName,
			NodeIP: utils.GenerateServiceName(utils.GenerateSwitchPodName(overlay.ObjectMeta.Name, nodeName, utils.SlicePacketSwitch)),
		}
		topologySwitch.Nodes = append(topologySwitch.Nodes, node)
	}

	// Populate Links
	for _, overlayLink := range overlay.Spec.Topology.Links {
		link := talpav1.Link{
			EndpointNodeA: overlayLink.EndpointA,
			EndpointNodeB: overlayLink.EndpointB,
		}
		topologySwitch.Links = append(topologySwitch.Links, link)
	}

	// Construct Settings Object
	overlayConfig := talpav1.Settings{
		ControllerIP:     overlay.Spec.Provider.Domain,
		ControllerPort:   overlay.Spec.Provider.OFPort,
		InterfacesNumber: overlay.Spec.InterfaceNumber,
		ProviderName:     l2smv1.OVERLAY_PROVIDER,
	}

	// Marshal JSONs
	topologyJSON, err := json.Marshal(topologySwitch)
	if err != nil {
		return nil, err
	}
	configJSON, err := json.Marshal(overlayConfig)
	if err != nil {
		return nil, err
	}

	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-topology", overlay.Name),
			Namespace: overlay.Namespace,
		},
		Data: map[string]string{
			"topology.json": string(topologyJSON),
			"config.json":   string(configJSON),
		},
	}

	return configMap, nil
}

// buildNetworkAttachmentDefinitions creates the Multus definitions for the interfaces
func (r *OverlayReconciler) buildNetworkAttachmentDefinitions(overlay *l2smv1.Overlay) ([]*nettypes.NetworkAttachmentDefinition, error) {
	var defs []*nettypes.NetworkAttachmentDefinition

	for i := 1; i <= overlay.Spec.InterfaceNumber; i++ {
		configSpec := fmt.Sprintf(`{
            "cniVersion": "0.3.0",
            "type": "bridge",
            "bridge": "%sbr%d",
            "mtu": 1400,
            "device": "%s-veth%d",
            "ipam": { "type":"static" }
        }`, "", i, overlay.Name, i)

		nad := &nettypes.NetworkAttachmentDefinition{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("%s-veth%d", overlay.Name, i),
				Namespace: overlay.Namespace,
				Labels:    map[string]string{"app": "l2sm", "overlay": overlay.Name},
			},
			Spec: nettypes.NetworkAttachmentDefinitionSpec{
				Config: configSpec,
			},
		}

		defs = append(defs, nad)
	}
	return defs, nil
}

// buildNodeResources constructs the ReplicaSets and Headless Services for every node in the topology
func (r *OverlayReconciler) buildNodeResources(overlay *l2smv1.Overlay, configMapName string) ([]*appsv1.ReplicaSet, []*corev1.Service, error) {
	var replicaSets []*appsv1.ReplicaSet
	var services []*corev1.Service

	// Prepare Volume Mounts (shared across all containers)
	volumeMounts := []corev1.VolumeMount{
		{
			Name:      "config",
			MountPath: "/etc/l2sm/",
			ReadOnly:  true,
		},
	}

	// Update containers to include the volume mount
	containers := make([]corev1.Container, len(overlay.Spec.SwitchTemplate.Spec.Containers))
	for i, container := range overlay.Spec.SwitchTemplate.Spec.Containers {
		// Deep copy or append to new slice to avoid mutating original spec if shared
		c := container
		c.VolumeMounts = append(c.VolumeMounts, volumeMounts...)
		containers[i] = c
	}

	// Define Volumes
	volumes := []corev1.Volume{
		{
			Name: "config",
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: configMapName},
					Items: []corev1.KeyToPath{
						{Key: "topology.json", Path: "topology.json"},
						{Key: "config.json", Path: "config.json"},
					},
				},
			},
		},
	}

	for _, node := range overlay.Spec.Topology.Nodes {

		switchInterfacesAnnotations := GenerateAnnotations(overlay.Name, node, l2smv1.OVERLAY_PROVIDER, overlay.Spec.InterfaceNumber)
		name := utils.GenerateSwitchPodName(overlay.Name, node, utils.SlicePacketSwitch)
		serviceName := utils.GenerateServiceName(name)

		// 1. Create ReplicaSet
		replicaSet := &appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:        utils.GenerateReplicaSetName(name),
				Namespace:   overlay.Namespace,
				Labels:      make(map[string]string),
				Annotations: make(map[string]string),
			},
			Spec: appsv1.ReplicaSetSpec{
				Replicas: utils.Int32Ptr(1),
				Selector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"app": name},
				},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{"app": name},
						Annotations: map[string]string{
							networkannotation.MULTUS_ANNOTATION_KEY: switchInterfacesAnnotations,
						},
					},
					Spec: corev1.PodSpec{
						InitContainers: overlay.Spec.SwitchTemplate.Spec.InitContainers,
						Containers:     containers,
						Volumes:        volumes,
						HostNetwork:    overlay.Spec.SwitchTemplate.Spec.HostNetwork,
						NodeSelector:   map[string]string{corev1.LabelHostname: node},
						Tolerations:    []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
					},
				},
			},
		}

		// Apply Template Annotations/Labels
		maps.Copy(replicaSet.Annotations, overlay.Spec.SwitchTemplate.Annotations)
		maps.Copy(replicaSet.Labels, overlay.Spec.SwitchTemplate.Labels)
		replicaSets = append(replicaSets, replicaSet)

		// 2. Create Service
		service := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      serviceName,
				Namespace: overlay.Namespace,
				Labels:    map[string]string{"app": name},
			},
			Spec: corev1.ServiceSpec{
				ClusterIP: "None",
				Selector:  map[string]string{"app": name},
				Ports: []corev1.ServicePort{
					{Name: "http", Port: 80},
				},
			},
		}
		services = append(services, service)
	}

	return replicaSets, services, nil
}

func applyOverlayDefaults(overlay *l2smv1.Overlay) error {
	if overlay == nil {
		return fmt.Errorf("overlay is nil")
	}

	if overlay.Spec.SwitchTemplate == nil {
		template, err := talpainterface.DefaultSwitchTemplate(talpainterface.SwitchTemplateModeSPS)
		if err != nil {
			return err
		}
		overlay.Spec.SwitchTemplate = template
	}

	return nil
}
