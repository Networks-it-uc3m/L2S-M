package controller

import (
	"context"
	"errors"
	"testing"

	v1 "github.com/Networks-it-uc3m/L2S-M/api/v1"
	"github.com/Networks-it-uc3m/L2S-M/internal/sdnclient"
	talpa "github.com/Networks-it-uc3m/L2S-M/internal/talpainterface"
	pb "github.com/Networks-it-uc3m/L2S-M/internal/talpainterface/attachmentpb"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type endpointFixture struct {
	sdnclient.Client
	exists, offline bool
	members         map[string]bool
	adds            int
}

func (c *endpointFixture) CheckNetworkExists(v1.NetworkType, string) (bool, error) {
	return c.exists, nil
}
func (c *endpointFixture) CreateNetwork(v1.NetworkType, any) error    { c.exists = true; return nil }
func (c *endpointFixture) DeleteNetwork(v1.NetworkType, string) error { c.exists = false; return nil }
func (c *endpointFixture) HasEndpoint(_, port string) (bool, error) {
	if c.offline {
		return false, errors.New("ONOS unavailable")
	}
	return c.members[port], nil
}
func (c *endpointFixture) AttachPodToNetwork(_ v1.NetworkType, config any) error {
	c.adds++
	c.members[config.(sdnclient.VnetPayload).Port[0]] = true
	return nil
}
func (c *endpointFixture) DetachPodFromNetwork(_ v1.NetworkType, config any) error {
	delete(c.members, config.(sdnclient.VnetPayload).Port[0])
	return nil
}
func TestInterClusterLifecycle(t *testing.T) {
	ctx := context.Background()
	store, n := allocationFixture(t, 1)
	key := client.ObjectKeyFromObject(n)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	reload := func() { t.Helper(); n = &v1.L2Network{}; must(store.Get(ctx, key, n)) }
	reload()
	n.Generation = 1
	n.Spec.Provider = &v1.ProviderSpec{Name: "idco", Domain: []string{"192.0.2.1"}}
	must(store.Update(ctx, n))
	ned := &v1.NetworkEdgeDevice{ObjectMeta: metav1.ObjectMeta{Name: "ned", Namespace: n.Namespace, UID: "ned1", Finalizers: []string{l2smFinalizer}}, Spec: v1.NetworkEdgeDeviceSpec{Provider: n.Spec.Provider, NodeConfig: &v1.NodeConfigSpec{NodeName: "worker", IPAddress: "192.0.2.2"}}}
	must(store.Create(ctx, ned))
	in := &endpointFixture{members: map[string]bool{}}
	out := &endpointFixture{members: map[string]bool{"remote": true}}
	var owner string
	lost := true
	r := &L2NetworkReconciler{Client: store.Client, InternalClient: in, SwitchesNamespace: "default", providerClient: func(string) (sdnclient.Client, error) { return out, nil }}
	r.attachmentRPC = func(ctx context.Context, _ string, op talpa.Operation, req *pb.Attachment) (*pb.State, error) {
		if owner != "" && owner != req.Owner {
			t.Fatal("owner changed before cleanup")
		}
		switch op {
		case talpa.Ensure:
			owner = req.Owner
			if lost {
				lost = false
				return nil, errors.New("lost reply after creation")
			}
		case talpa.Detach:
			if len(in.members) != 0 || len(out.members) != 1 || !out.members["remote"] {
				t.Fatal("unsafe detach order")
			}
			owner = ""
		}
		return &pb.State{Ready: owner != "", Present: owner != "", Ofport: 20001}, nil
	}
	run := func() error { _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); return err }
	if run() == nil {
		t.Fatal("lost response should retry")
	}
	reload()
	if n.Status.InterClusterAttachment == nil || n.Status.InterClusterAttachment.ID != owner || n.Status.AttachmentError == "" || *n.Status.ProviderConnectivity == v1.OnlineStatus {
		t.Fatal(n.Status)
	}
	_, err := store.reserveIPs(ctx, key, "workload", "uid", nil)
	must(err)
	must(run())
	must(run())
	reload()
	a := n.Status.InterClusterAttachment
	if a.Phase != attached || *n.Status.ProviderConnectivity != v1.OnlineStatus || n.Status.ObservedGeneration != 1 || out.adds != 1 || in.adds != 1 || len(n.Status.PodAllocations) != 1 {
		t.Fatalf("attachment %+v, status %+v", a, n.Status)
	}
	delete(out.members, a.ProviderEndpoint)
	must(run())
	if out.adds != 2 || in.adds != 1 {
		t.Fatal("did not repair just the missing port")
	}
	must(store.Delete(ctx, ned))
	out.offline = true
	if run() == nil {
		t.Fatal("provider outage during NED retirement")
	}
	reload()
	must(r.checkReservation(ctx, n, a))
	if owner == "" || len(in.members) != 1 || *n.Status.ProviderConnectivity == v1.OnlineStatus {
		t.Fatal("premature cleanup or stale status")
	}
	out.offline = false
	must(run())
	reload()
	if owner != "" || n.Status.InterClusterAttachment != nil || !in.exists || len(n.Status.PodAllocations) != 1 {
		t.Fatal("retirement lost network state")
	}
	must(store.Get(ctx, client.ObjectKeyFromObject(ned), ned))
	ned.Finalizers = nil
	must(store.Update(ctx, ned))
	ned.ObjectMeta = metav1.ObjectMeta{Name: "ned", Namespace: n.Namespace, UID: "ned2", Finalizers: []string{l2smFinalizer}}
	must(store.Create(ctx, ned))
	must(run())
	reload()
	if n.Status.InterClusterAttachment.NEDUID != "ned2" || owner == a.ID {
		t.Fatal("replacement reused old identity")
	}
	must(store.Delete(ctx, n))
	must(run())
	if owner != "" || in.exists || !out.exists || !out.members["remote"] {
		t.Fatal("unsafe network deletion")
	}
	_, err = store.reservePort(ctx, "default", "worker", podPortOwner("default", "pod", "uid2", "other"))
	must(err)
}

func TestInterClusterLegacyAndScopedRelease(t *testing.T) {
	ctx := context.Background()
	store, n := allocationFixture(t, 2)
	r := &L2NetworkReconciler{Client: store.Client, SwitchesNamespace: "default"}
	if err := r.retire(ctx, n); err == nil {
		t.Fatal("untracked attachment retired without inventory")
	}
	old := nedLinkOwner(n, &attachment{ID: "first"})
	next := nedLinkOwner(n, &attachment{ID: "second"})
	if _, err := store.reservePort(ctx, "default", "worker", old); err != nil {
		t.Fatal(err)
	}
	keep, err := store.reservePort(ctx, "default", "worker", next)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.releaseOwnedPorts(ctx, "default", old); err != nil {
		t.Fatal(err)
	}
	if err := r.checkReservation(ctx, n, &attachment{ID: "second", NADNamespace: "default", NADName: keep.Name, Node: "worker"}); err != nil {
		t.Fatal(err)
	}
}

func TestInterClusterRejectsAmbiguousNED(t *testing.T) {
	ctx := context.Background()
	store, n := allocationFixture(t, 0)
	n.Spec.Provider = &v1.ProviderSpec{Name: "idco", Domain: []string{"192.0.2.1"}}
	for _, name := range []string{"a", "b"} {
		ned := &v1.NetworkEdgeDevice{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Finalizers: []string{l2smFinalizer}},
			Spec:       v1.NetworkEdgeDeviceSpec{Provider: n.Spec.Provider, NodeConfig: &v1.NodeConfigSpec{NodeName: name, IPAddress: "192.0.2.2"}},
		}
		if err := store.Create(ctx, ned); err != nil {
			t.Fatal(err)
		}
	}
	r := &L2NetworkReconciler{Client: store.Client}
	if _, err := r.desired(ctx, n); err == nil {
		t.Fatal("ambiguous NED accepted")
	}
}
