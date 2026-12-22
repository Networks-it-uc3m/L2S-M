package controller

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	v1 "github.com/Networks-it-uc3m/L2S-M/api/v1"
	"github.com/Networks-it-uc3m/L2S-M/internal/sdnclient"
	talpa "github.com/Networks-it-uc3m/L2S-M/internal/talpainterface"
	pb "github.com/Networks-it-uc3m/L2S-M/internal/talpainterface/attachmentpb"
	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestInterClusterLegacyRecoveryAndDrain(t *testing.T) {
	ctx := context.Background()
	store, n := allocationFixture(t, 3)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	overlay := &v1.Overlay{ObjectMeta: metav1.ObjectMeta{Name: "overlay", Namespace: "default", UID: "overlay-uid"}}
	var list nadv1.NetworkAttachmentDefinitionList
	must(store.List(ctx, &list))
	for i := range list.Items {
		nad := &list.Items[i]
		nad.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(overlay, v1.GroupVersion.WithKind("Overlay"))}
		must(store.Update(ctx, nad))
	}
	key := client.ObjectKeyFromObject(n)
	reload := func() { t.Helper(); n = &v1.L2Network{}; must(store.Get(ctx, key, n)) }
	reload()
	n.Generation = 1
	n.Spec.Provider = &v1.ProviderSpec{Name: "idco", Domain: []string{"192.0.2.1"}}
	n.Finalizers = []string{l2smFinalizer}
	must(store.Update(ctx, n))
	ned := &v1.NetworkEdgeDevice{
		ObjectMeta: metav1.ObjectMeta{Name: "ned", Namespace: n.Namespace, UID: "ned1", Finalizers: []string{l2smFinalizer}},
		Spec:       v1.NetworkEdgeDeviceSpec{Provider: n.Spec.Provider, NodeConfig: &v1.NodeConfigSpec{NodeName: "worker", IPAddress: "192.0.2.2"}},
	}
	must(store.Create(ctx, ned))
	in := &endpointFixture{members: map[string]bool{}}
	out := &endpointFixture{members: map[string]bool{"remote": true}}
	r := &L2NetworkReconciler{Client: store.Client, InternalClient: in, providerClient: func(string) (sdnclient.Client, error) { return out, nil }}
	a, err := r.desired(ctx, n)
	must(err)
	a.ID = "current"
	a.Phase = reserving
	must(r.saveAttachment(ctx, n, a, true, "legacy conflict"))
	first, err := store.reservePort(ctx, "", "worker", nedLinkOwner(n, a))
	must(err)
	if first.Name != "overlay-veth1" {
		t.Fatal(first.Name)
	}
	unavailable := true
	linked := false
	r.attachmentRPC = func(ctx context.Context, _ string, op talpa.Operation, req *pb.Attachment) (*pb.State, error) {
		if req.Owner != "current" {
			t.Fatal("unexpected owner replacement")
		}
		if unavailable {
			return nil, status.Error(codes.Unavailable, "transport unavailable")
		}
		if req.Bridge != "br3" {
			if op != talpa.Lookup {
				t.Fatal("attempt to change a legacy bridge")
			}
			switch req.Bridge {
			case "br1":
				return nil, status.Error(codes.Unknown, "legacy NED peer lspeer2 on br1 requires inventory")
			case "br2":
				return nil, status.Error(codes.AlreadyExists, "legacy NED peer lspeer7 on br2 requires inventory")
			default:
				t.Fatal(req.Bridge)
			}
		}
		if op == talpa.Ensure {
			linked = true
		}
		if op == talpa.Detach {
			if len(out.members) != 1 || !out.members["remote"] || len(in.members) != 0 {
				t.Fatal("incorrect cleanup order")
			}
			linked = false
		}
		return &pb.State{Present: linked, Ready: linked, Ofport: 20003}, nil
	}
	run := func() error { _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); return err }
	if run() == nil {
		t.Fatal("transport failure ignored")
	}
	previous, err := store.reservePort(ctx, "", "worker", nedLinkOwner(n, a))
	must(err)
	if previous.Name != first.Name {
		t.Fatal("transport failure displaced reservation")
	}
	unavailable = false
	must(run())
	must(run())
	reload()
	a = n.Status.InterClusterAttachment
	if a == nil || a.Bridge != "br3" || a.NADNamespace != "default" || a.Phase != attached || !linked || out.adds != 1 {
		t.Fatalf("bad recovery: %+v", a)
	}
	must((&AllocationRecovery{Client: store.Client}).sweep(ctx, time.Now().Add(time.Hour)))
	for _, owner := range []portOwner{podPortOwner("default", "pod", "pod-id", n.Name), networkPortOwner(n)} {
		if _, err := store.reservePort(ctx, "default", "worker", owner); err == nil {
			t.Fatal("legacy peer allocated to recipe")
		}
	}
	must(store.Get(ctx, client.ObjectKeyFromObject(first), first))
	var blocked portReservation
	must(json.Unmarshal([]byte(first.Annotations[portKey("worker")]), &blocked))
	if blocked.Owner.Kind != legacyNEDOwner || blocked.Owner.Name != "lspeer2" {
		t.Fatal(blocked)
	}
	// The same NAD is still available on another node.
	pod := podPortOwner("default", "firewall", "id", n.Name)
	other, err := store.reservePort(ctx, "default", "other", pod)
	must(err)
	ids, err := store.reservePort(ctx, "default", "other", networkPortOwner(n))
	must(err)
	or := &OverlayReconciler{Client: store.Client}
	drain := func() bool { ready, err := or.drainOverlay(ctx, overlay); must(err); return ready }
	if drain() {
		t.Fatal("overlay deleted with active attachments")
	}
	if _, err := store.reservePort(ctx, "default", "new", pod); err == nil {
		t.Fatal("new claim on draining overlay")
	}
	must(run())
	reload()
	if linked || n.Status.InterClusterAttachment != nil || !in.exists || drain() {
		t.Fatal("retirement damaged network or ignored live recipes")
	}
	must(store.releasePort(ctx, client.ObjectKeyFromObject(other), "other", pod))
	if drain() {
		t.Fatal("ignored IDS reservation")
	}
	must(store.releasePort(ctx, client.ObjectKeyFromObject(ids), "other", networkPortOwner(n)))
	if !drain() {
		t.Fatal("overlay did not drain")
	}
}

func TestLegacyDiagnosticIsSpecific(t *testing.T) {
	for _, err := range []error{
		status.Error(codes.AlreadyExists, "legacy NED peer lspeer2 on br10 requires inventory"),
		status.Error(codes.Unavailable, "legacy NED peer lspeer2 on br1 requires inventory"),
		status.Error(codes.Unknown, "foreign OVS interface"),
	} {
		if legacyPeer(err, "br1") != "" {
			t.Fatalf("unsafe fallback on %v", err)
		}
	}
}

// Requires a private NED at localhost with br1 occupied by a legacy peer,
// br2 free and switch br-1614f2ad. Never target a live node.
func TestIsolatedTalpaRecovery(t *testing.T) {
	if os.Getenv("L2SM_ISOLATED_TALPA") != "1" {
		t.Skip("requires disposable NED")
	}
	ctx := context.Background()
	store, n := allocationFixture(t, 2)
	in := &endpointFixture{members: map[string]bool{}}
	out := &endpointFixture{members: map[string]bool{"remote": true}}
	r := &L2NetworkReconciler{Client: store.Client, InternalClient: in, providerClient: func(string) (sdnclient.Client, error) { return out, nil }}
	a := &attachment{ID: "test-wire", Phase: reserving, Node: "worker", Switch: "br-1614f2ad", Address: "127.0.0.1:50051"}
	if err := r.saveAttachment(ctx, n, a, true, ""); err != nil {
		t.Fatal(err)
	}
	n.Spec.Provider = &v1.ProviderSpec{Domain: []string{"192.0.2.1"}}
	if err := store.Update(ctx, n); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := r.ensureAttachment(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	actual := n.Status.InterClusterAttachment
	if actual.Bridge != "br2" || actual.Phase != attached || actual.NADNamespace != "default" || actual.ProviderEndpoint != "of:4b27f51f4ed8204a/20002" || out.adds != 1 {
		t.Fatalf("unexpected result %+v", actual)
	}
	if err := r.retire(ctx, n); err != nil {
		t.Fatal(err)
	}
	if len(out.members) != 1 || !out.members["remote"] || len(in.members) != 0 {
		t.Fatal("incorrect cleanup")
	}
}
