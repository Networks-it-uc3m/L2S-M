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

package protection

import (
	_ "embed"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	l2smv1 "github.com/Networks-it-uc3m/L2S-M/api/v1"
)

// rewireScript is rewire.sh, embedded in the operator binary at compile time.
//
//go:embed rewire.sh
var rewireScript string

const (
	// RewireAttach cuts the server bridge from the switch and joins it to the firewall
	// with a new veth.
	RewireAttach = "attach"
	// RewireDetach deletes that veth and puts the switch cable back.
	RewireDetach = "detach"
	// RewireAppLabel is the value of the "app" label of every rewire pod.
	RewireAppLabel = "firewall-service-rewire"
	// RewireNoFirewall is passed as the firewall pod when there is none running:
	// detach does not need it.
	RewireNoFirewall = "-"
)

// RewireTarget holds what rewire.sh needs to find the cables on the node.
type RewireTarget struct {
	Node        string // node of the server (and of the firewall)
	ServerPod   string // e.g. server
	ServerIf    string // server interface on the production network, e.g. net1
	FirewallPod string // e.g. protect-server-firewall-74fcd8d74c-spd7n, or RewireNoFirewall
	SwitchIf    string // switch-side interface of the server attachment, e.g. lsfa97d3
}

// RewirePodName returns the name of the rewire pod of a FirewallService for an action.
func RewirePodName(sp *l2smv1.FirewallService, action string) string {
	return sp.Name + "-rewire-" + action
}

// BuildRewirePod returns a one-shot pod that runs rewire.sh on the server node.
// It is privileged and uses the node PID namespace: it changes the node bridges
// (nsenter -t 1), enters the switch pod and the firewall to find and plug cables,
// and sends the server announcement from the server network namespace.
func BuildRewirePod(sp *l2smv1.FirewallService, action string, t RewireTarget) *corev1.Pod {
	privileged := true
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      RewirePodName(sp, action),
			Namespace: sp.Namespace,
			Labels: map[string]string{
				"app":                   RewireAppLabel,
				"l2sm/firewall-service": sp.Name,
			},
		},
		Spec: corev1.PodSpec{
			NodeName:      t.Node,
			HostPID:       true,
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name:  "rewire",
				Image: FirewallImage, // netshoot: has ip and arping
				// sh -c SCRIPT NAME ARGS... : NAME becomes $0, ARGS become $1, $2...
				Command: []string{"sh", "-c", rewireScript, "rewire.sh", action,
					t.ServerPod, sp.Namespace, t.ServerIf, t.FirewallPod, t.SwitchIf},
				SecurityContext: &corev1.SecurityContext{Privileged: &privileged},
			}},
		},
	}
}
