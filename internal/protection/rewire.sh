#!/bin/sh
# =============================================================================
# rewire.sh — Physical isolation of a server behind its FirewallService firewall.
#
# Runs in a privileged pod with hostPID on the server node (image with ip and
# arping, e.g. nicolaka/netshoot). It uses the node's crictl and ip through
# "nsenter -t 1" and enters pod network namespaces through their PIDs.
#
# Every L2S-M attachment is a Linux bridge on the node with two cables:
#     pod ══cable══ [brN] ══cable══ switch (OVS, sps pod, interface SWITCH_IF)
#
# The firewall has a single L2S-M attachment (production network). Its leg
# towards the server is a veth created here, one per server bridge:
#     fw-brN (node, plugged into brN) <══> net2 (firewall, plugged into br0)
#
# Usage:
#   rewire.sh attach|detach|status SERVER_POD NAMESPACE SERVER_IF FW_POD SWITCH_IF
#
#   attach : the switch cable of the server bridge goes down AND out of the
#            bridge, then a new veth joins the server bridge and the firewall
#            bridge -> the only way out of the server is the firewall
#   detach : the veth is deleted (both ends go away), then the switch cable goes
#            back into the server bridge and up. It does not need the firewall:
#            FW_POD may be "-"
#   status : prints the current wiring
#   After attach/detach the server announces itself (gratuitous ARP) so that the
#   switches learn its new location at once.
#
# Example:
#   rewire.sh attach server default net1 protect-server-firewall-xxxx lsfa97d3
# =============================================================================
set -eu

[ $# -eq 6 ] || { echo "usage: $0 attach|detach|status SERVER_POD NAMESPACE SERVER_IF FW_POD SWITCH_IF" >&2; exit 2; }
ACTION=$1 SERVER_POD=$2 NS=$3 SERVER_IF=$4 FW_POD=$5 SWITCH_IF=$6

NODE="nsenter -t 1 -m -n"     # run a command with the node's files and network
FW_IF=net2                    # name of the firewall leg towards the server

die() { echo "ERROR: $*" >&2; exit 1; }

# PID (in the node) of a pod sandbox, given its crictl ID
sandbox_pid() {
  # Ask crictl for exactly info.pid (the JSON has several "pid" fields)
  pid=$($NODE crictl inspectp -o go-template --template '{{.info.pid}}' "$1")
  case "$pid" in ''|1|*[!0-9]*) die "cannot find the PID of pod sandbox $1 (got '$pid')" ;; esac
  echo "$pid"
}

# PID of a running pod, given its name and namespace
pod_pid() {
  id=$($NODE crictl pods --name "^$1\$" --namespace "$2" --state ready -q | head -1)
  [ -n "$id" ] || die "pod $2/$1 is not running on this node"
  sandbox_pid "$id"
}

# PID of the switch pod (sps) of this node that owns interface SWITCH_IF
switch_pid() {
  for id in $($NODE crictl pods --name '^sps-' --state ready -q); do
    pid=$(sandbox_pid "$id")
    if nsenter -t "$pid" -n ip link show "$SWITCH_IF" >/dev/null 2>&1; then
      echo "$pid"
      return 0
    fi
  done
  die "no switch pod on this node has interface $SWITCH_IF"
}

# Node-side name of the cable plugged into interface $2 of the network namespace of PID $1
node_peer() {
  # "3: net1@if47: <...>" -> 47 (index of the other end, on the node)
  idx=$(nsenter -t "$1" -n ip -o link show "$2" 2>/dev/null | sed -n 's/^[0-9]*: [^@]*@if\([0-9]*\):.*/\1/p')
  [ -n "$idx" ] || die "interface $2 not found (PID $1)"
  name=$($NODE ip -o link show | sed -n "s/^$idx: \([^@:]*\)[@:].*/\1/p")
  [ -n "$name" ] || die "no node interface with index $idx (peer of $2)"
  echo "$name"
}

# Bridge a node cable is plugged into (empty if none)
bridge_of() { $NODE ip -o link show dev "$1" | sed -n 's/.* master \([^ ]*\) .*/\1/p'; }

# Link state of a node cable (UP, DOWN, LOWERLAYERDOWN...)
state_of() { $NODE ip -o link show dev "$1" | sed -n 's/.* state \([A-Z]*\) .*/\1/p'; }

# MTU of a node cable
mtu_of() { $NODE ip -o link show dev "$1" | sed -n 's/.* mtu \([0-9]*\) .*/\1/p'; }

# Does a node interface exist?
exists() { $NODE ip link show dev "$1" >/dev/null 2>&1; }

# Gratuitous ARP from the server: "this IP is here" (switches update their tables)
announce() {
  addr=$(nsenter -t "$SRV_PID" -n ip -o -4 addr show "$SERVER_IF" | sed -n 's/.* inet \([0-9.]*\)\/.*/\1/p' | head -1)
  if [ -z "$addr" ]; then echo "WARNING: $SERVER_IF has no IPv4 address, not announced"; return 0; fi
  if nsenter -t "$SRV_PID" -n arping -U -c 2 -I "$SERVER_IF" "$addr" >/dev/null 2>&1; then
    echo "server announced: $addr on $SERVER_IF"
  else
    echo "WARNING: arping failed, the switches may need a while to find the server"
  fi
}

# --- Find the cables -----------------------------------------------------------
SRV_PID=$(pod_pid "$SERVER_POD" "$NS")
SRV=$(node_peer "$SRV_PID" "$SERVER_IF")
SRV_BR=$(bridge_of "$SRV")
[ -n "$SRV_BR" ] || die "server cable $SRV is not plugged into any bridge"

# The switch cable is found from the switch side (its name there is known), so it
# is found whether or not it is plugged into the server bridge
SPS_PID=$(switch_pid)
SWITCH=$(node_peer "$SPS_PID" "$SWITCH_IF")

VETH="fw-$SRV_BR"     # node end of the firewall leg (one per server bridge)
TMP="fwx-$SRV_BR"     # other end, before it moves into the firewall and becomes net2

status() {
  sb=$(bridge_of "$SWITCH")
  if exists "$VETH"; then fw="$VETH (in $(bridge_of "$VETH"))"; else fw="none"; fi
  echo "server bridge $SRV_BR: server=$SRV switch=$SWITCH ($(state_of "$SWITCH"), in ${sb:-no bridge}) firewall cable=$fw"
}

# --- Act -----------------------------------------------------------------------
# ORDER MATTERS: the server bridge must never reach the switch AND the firewall at
# the same time. The firewall's other leg is also on the switch, so that would be
# two paths between the same places: an L2 loop (network storm).
case "$ACTION" in
  attach)
    [ "$FW_POD" != "-" ] || die "attach needs the firewall pod"
    FW_PID=$(pod_pid "$FW_POD" "$NS")
    nsenter -t "$FW_PID" -n ip link show br0 >/dev/null 2>&1 || die "firewall $FW_POD has no br0 yet"

    # 1. cut the server from the switch: link down AND out of the bridge
    $NODE ip link set "$SWITCH" down
    if [ "$(bridge_of "$SWITCH")" = "$SRV_BR" ]; then
      $NODE ip link set "$SWITCH" nomaster
    fi

    # 2. then plug the firewall in with a new cable
    if ! exists "$VETH"; then
      if exists "$TMP"; then $NODE ip link del "$TMP"; fi    # left by an interrupted run
      mtu=$(mtu_of "$SRV")
      $NODE ip link add "$VETH" mtu "$mtu" type veth peer name "$TMP" mtu "$mtu"
      $NODE ip link set "$TMP" netns "$FW_PID"
      nsenter -t "$FW_PID" -n ip link set "$TMP" name "$FW_IF"
    elif ! nsenter -t "$FW_PID" -n ip link show "$FW_IF" >/dev/null 2>&1; then
      die "$VETH exists but firewall $FW_POD has no $FW_IF (cable of another firewall?)"
    fi
    nsenter -t "$FW_PID" -n ip link set "$FW_IF" master br0
    nsenter -t "$FW_PID" -n ip link set "$FW_IF" up
    $NODE ip link set "$VETH" master "$SRV_BR"
    $NODE ip link set "$VETH" up
    status
    announce
    ;;
  detach)
    # 1. unplug the firewall first: deleting one end of a veth deletes both
    if exists "$VETH"; then
      $NODE ip link del "$VETH"
    fi
    # 2. then reconnect the switch
    if [ "$(bridge_of "$SWITCH")" != "$SRV_BR" ]; then
      $NODE ip link set "$SWITCH" master "$SRV_BR"
    fi
    $NODE ip link set "$SWITCH" up
    status
    announce
    ;;
  status) status ;;
  *) die "unknown action $ACTION (attach|detach|status)" ;;
esac