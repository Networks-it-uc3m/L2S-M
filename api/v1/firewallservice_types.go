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

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Phases reported in FirewallServiceStatus.Phase.
const (
	// FirewallServicePhasePending means the operator is still creating the firewall
	// or isolating/releasing the server.
	FirewallServicePhasePending = "Pending"
	// FirewallServicePhaseReady means the firewall is ready, but active is false:
	// the server has not been isolated yet.
	FirewallServicePhaseReady = "Ready"
	// FirewallServicePhaseProtected means the server is isolated behind the firewall,
	// physically (node wiring) and logically (SDN controller).
	FirewallServicePhaseProtected = "Protected"
	// FirewallServicePhaseError means something failed; Message explains what.
	FirewallServicePhaseError = "Error"
)

// TrafficRule describes a kind of traffic the firewall lets through.
// Without Destination, it allows a service of the server: traffic to the server
// on Port and its replies. With Destination, it only allows traffic sent by the
// server to that address or range (for example 224.0.0.0/4, any multicast group),
// and nothing towards the server.
// Traffic that matches no rule is dropped by the firewall (ARP is always allowed).
type TrafficRule struct {
	// Allowed protocol.
	// +kubebuilder:validation:Enum=TCP;UDP;ICMP
	Protocol string `json:"protocol"`

	// Server port (TCP/UDP only). If omitted, any port is allowed.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	Port int32 `json:"port,omitempty"`

	// IPv4 address or CIDR the server sends this traffic to, e.g. 239.1.1.1 or
	// 224.0.0.0/4 (any multicast group). If set, the rule is one-way: from the server only.
	// +kubebuilder:validation:Pattern=`^([0-9]{1,3}\.){3}[0-9]{1,3}(/[0-9]{1,2})?$`
	// +optional
	Destination string `json:"destination,omitempty"`
}

// FirewallServiceSpec defines the desired state of FirewallService.
type FirewallServiceSpec struct {
	// Name of the production L2Network the server is attached to.
	// +kubebuilder:validation:MinLength=1
	Network string `json:"network"`

	// Selects the server pod to protect. It must match exactly one pod.
	PodSelector metav1.LabelSelector `json:"podSelector"`

	// Traffic the firewall lets through.
	// +kubebuilder:validation:MinItems=1
	AllowedTraffic []TrafficRule `json:"allowedTraffic"`

	// If false, the firewall is prepared but the server keeps talking to the switch directly.
	// If true, the server is isolated behind the firewall, inside the same production network.
	// +kubebuilder:default=false
	// +optional
	Active bool `json:"active,omitempty"`
}

// FirewallServiceStatus defines the observed state of FirewallService.
type FirewallServiceStatus struct {
	// Current phase: Pending, Ready, Protected or Error.
	// +optional
	Phase string `json:"phase,omitempty"`

	// Human-readable explanation of the current phase.
	// +optional
	Message string `json:"message,omitempty"`

	// Name of the server pod matched by the podSelector.
	// +optional
	ServerPod string `json:"serverPod,omitempty"`

	// True while the server is physically wired to the firewall only
	// (its switch cable is down and out of its bridge, and a veth joins that
	// bridge to the firewall).
	// +optional
	PhysicallyIsolated bool `json:"physicallyIsolated"`

	// True while the server switch port is out of the production network in the
	// SDN controller (second layer of the isolation).
	// +optional
	LogicallyIsolated bool `json:"logicallyIsolated"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Active",type=boolean,JSONPath=`.spec.active`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Server",type=string,JSONPath=`.status.serverPod`
// +kubebuilder:printcolumn:name="Isolated",type=boolean,JSONPath=`.status.physicallyIsolated`
// +kubebuilder:printcolumn:name="SDN",type=boolean,JSONPath=`.status.logicallyIsolated`

// FirewallService is the Schema for the firewallservices API.
// It isolates a server pod behind a transparent firewall inside its own L2Network.
type FirewallService struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   FirewallServiceSpec   `json:"spec,omitempty"`
	Status FirewallServiceStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// FirewallServiceList contains a list of FirewallService.
type FirewallServiceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []FirewallService `json:"items"`
}

func init() {
	SchemeBuilder.Register(&FirewallService{}, &FirewallServiceList{})
}
