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
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	l2smv1 "github.com/Networks-it-uc3m/L2S-M/api/v1"
	"github.com/Networks-it-uc3m/L2S-M/internal/networkannotation"
)

const (
	// FirewallSuffix is appended to the FirewallService name to build the firewall name.
	FirewallSuffix = "-firewall" // protect-server → protect-server-firewall
	// FirewallAppLabel is the value of the "app" label of every firewall pod.
	FirewallAppLabel = "firewall-service"
	// FirewallImage ships iptables, tc, iproute2 and curl, so nothing is installed at start-up.
	FirewallImage = "nicolaka/netshoot:v0.13"
)

// SDNController holds what the firewall needs to ask the SDN controller (ONOS)
// whether the production network exists before bridging.
type SDNController struct {
	URL  string // e.g. http://172.18.0.210:30000/onos
	Auth string // user:password
}

// FirewallName returns the name of the firewall Deployment of a FirewallService.
func FirewallName(sp *l2smv1.FirewallService) string {
	return sp.Name + FirewallSuffix
}

// FirewallRules translates the allowed traffic into iptables FORWARD rules,
// in both directions, for the given server IP.
func FirewallRules(serverIP string, allowed []l2smv1.TrafficRule) []string {
	rules := []string{}
	for _, traffic := range allowed {
		protocol := strings.ToLower(traffic.Protocol)
		if traffic.Destination != "" {
			// One-way: only what the server sends to that destination
			fromServer := fmt.Sprintf("iptables -A FORWARD -p %s -s %s -d %s", protocol, serverIP, traffic.Destination)
			if traffic.Port != 0 && protocol != "icmp" {
				fromServer += fmt.Sprintf(" --dport %d", traffic.Port)
			}
			rules = append(rules, fromServer+" -j ACCEPT")
			continue
		}
		toServer := fmt.Sprintf("iptables -A FORWARD -p %s -d %s", protocol, serverIP)
		fromServer := fmt.Sprintf("iptables -A FORWARD -p %s -s %s", protocol, serverIP)
		if traffic.Port != 0 && protocol != "icmp" {
			toServer += fmt.Sprintf(" --dport %d", traffic.Port)
			fromServer += fmt.Sprintf(" --sport %d", traffic.Port)
		}
		rules = append(rules, toServer+" -j ACCEPT", fromServer+" -j ACCEPT")
	}
	return rules
}

// firewallScript is the start-up script of the firewall container. Placeholders:
// production network, iptables rules.
// The firewall has a single L2S-M interface (net1, production network). Its leg
// towards the server (net2) does not come from L2S-M: rewire.sh creates it on
// attach (a veth between br0 and the server node bridge) and deletes it on detach.
// The bridge is only brought up while the production network exists in the SDN
// controller. br0 lives in the pod network namespace and outlives this script, so
// it is removed at start-up (a previous run may have left it behind) and on exit.
const firewallScript = `set -u
PRODUCTION=%[1]q
HEARTBEAT=/tmp/heartbeat

cleanup() { ip link del br0 2>/dev/null; }
trap 'cleanup; echo "$(date -u +%%T) br0 removed, exiting"; exit 0' TERM INT
trap cleanup EXIT
cleanup

# The liveness probe checks this file: if the loop stops writing it, the container is restarted
beat() { date +%%s > "$HEARTBEAT"; }

# -m 3: never wait more than 3 s for the SDN controller (a hung curl would freeze the loop)
network_ready() {
  curl -sf -m 3 -o /dev/null -u "$SDN_AUTH" "$SDN_URL/vnets/api/$PRODUCTION"
}

# sleep in the background so that SIGTERM is handled at once
pause() { sleep 5 & wait $!; }

echo "=== 0. L2S-M interface ==="
if ! ip link show net1 >/dev/null 2>&1; then
  echo "ERROR: net1 does not exist: L2S-M could not attach this pod to $PRODUCTION (no free interface on the node?)"
  exit 1
fi

echo "=== 1. Waiting for the production network in the SDN controller ==="
beat
until network_ready; do beat; pause; done

echo "=== 2. Transparent bridge: net1 (production); net2 (server side) is plugged in by rewire.sh ==="
ip addr flush dev net1
ip link add br0 type bridge
# No IGMP snooping: br0 passes every multicast frame and only iptables decides
ip link set br0 type bridge mcast_snooping 0
sysctl -qw net.ipv6.conf.br0.disable_ipv6=1
ip link set net1 master br0

echo "=== 3. Bridge traffic goes through iptables (br_netfilter) ==="
sysctl -w net.bridge.bridge-nf-call-iptables=1
sysctl -w net.bridge.bridge-nf-call-ip6tables=1

echo "=== 4. Filtering rules ==="
iptables -F FORWARD
iptables -P FORWARD DROP
%[2]s
ip6tables -F FORWARD
ip6tables -P FORWARD DROP

echo "=== 5. Drop SDN link discovery (0x8942) coming from the switch ==="
tc qdisc add dev net1 ingress 2>/dev/null
tc filter add dev net1 parent ffff: protocol 0x8942 u32 match u32 0 0 action drop 2>/dev/null
iptables -L FORWARD -v -n

echo "=== 6. Firewall running: bridge up only while the production network exists ==="
state=""
while true; do
  beat
  if network_ready; then new=up; else new=down; fi
  if [ "$new" != "$state" ]; then
    ip link set br0 $new
    echo "$(date -u +%%T) br0 $new"
    state=$new
  fi
  pause
done
`

// BuildFirewall returns the firewall Deployment of a FirewallService: one privileged
// pod on the server node with a single L2S-M interface (net1, production network).
// rewire.sh adds its second leg (net2, towards the server) when the server is isolated.
func BuildFirewall(sp *l2smv1.FirewallService, serverIP, serverNode string, sdn SDNController) *appsv1.Deployment {
	labels := map[string]string{
		"app":                   FirewallAppLabel,
		"l2sm":                  "true",
		"l2sm/firewall-service": sp.Name,
	}
	networks := networkannotation.MultusAnnotationToString([]networkannotation.NetworkAnnotation{
		{Name: sp.Spec.Network}, // net1
	})
	script := fmt.Sprintf(firewallScript, sp.Spec.Network,
		strings.Join(FirewallRules(serverIP, sp.Spec.AllowedTraffic), "\n"))

	replicas := int32(1)
	privileged := true

	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      FirewallName(sp),
			Namespace: sp.Namespace,
			Labels:    labels,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			// Never two firewalls at once: both would bridge towards the same server
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{
				"app":                   FirewallAppLabel,
				"l2sm/firewall-service": sp.Name,
			}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      labels,
					Annotations: map[string]string{networkannotation.L2SM_NETWORK_ANNOTATION: networks},
				},
				Spec: corev1.PodSpec{
					NodeName: serverNode,
					Containers: []corev1.Container{{
						Name:            "firewall",
						Image:           FirewallImage,
						Command:         []string{"/bin/sh", "-c", script},
						SecurityContext: &corev1.SecurityContext{Privileged: &privileged},
						Env: []corev1.EnvVar{
							{Name: "SDN_URL", Value: sdn.URL},
							{Name: "SDN_AUTH", Value: sdn.Auth},
						},
						ReadinessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{
								// Ready only while br0 is up (net1 plugged in, production network exists)
								Command: []string{"sh", "-c", `[ "$(cat /sys/class/net/br0/operstate 2>/dev/null)" = up ]`},
							}},
							PeriodSeconds: 5,
						},
						LivenessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{
								// The watch loop writes a heartbeat every 5 s; if it stops, restart the container
								Command: []string{"sh", "-c", `[ $(( $(date +%s) - $(cat /tmp/heartbeat 2>/dev/null || echo 0) )) -lt 30 ]`},
							}},
							InitialDelaySeconds: 10,
							PeriodSeconds:       10,
						},
					}},
				},
			},
		},
	}
}
