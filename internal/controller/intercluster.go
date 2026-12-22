package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"reflect"
	"regexp"
	"slices"
	"time"

	v1 "github.com/Networks-it-uc3m/L2S-M/api/v1"
	"github.com/Networks-it-uc3m/L2S-M/internal/dnsinterface"
	"github.com/Networks-it-uc3m/L2S-M/internal/sdnclient"
	talpa "github.com/Networks-it-uc3m/L2S-M/internal/talpainterface"
	pb "github.com/Networks-it-uc3m/L2S-M/internal/talpainterface/attachmentpb"
	"github.com/Networks-it-uc3m/L2S-M/internal/utils"
	dp "github.com/Networks-it-uc3m/l2sm-switch/pkg/datapath"
	"github.com/google/uuid"
	nettypes "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type attachmentRPC func(context.Context, string, talpa.Operation, *pb.Attachment) (*pb.State, error)
type attachment = v1.InterClusterAttachment

const (
	reserving = "Reserving"
	pending   = "Pending"
	attached  = "Attached"
	retiring  = "Retiring"
	detached  = "Detached"
)

func (r *L2NetworkReconciler) networksForNED(ctx context.Context, obj client.Object) []ctrl.Request {
	ned := obj.(*v1.NetworkEdgeDevice)
	var list v1.L2NetworkList
	if err := r.List(ctx, &list); err != nil {
		log.FromContext(ctx).Error(err, "list NED dependents")
		return nil
	}
	var result []ctrl.Request
	for i := range list.Items {
		n := &list.Items[i]
		a := n.Status.InterClusterAttachment
		if a != nil && a.NEDUID == string(ned.UID) || n.Spec.Provider != nil && ned.Spec.Provider != nil && n.Spec.Provider.Name == ned.Spec.Provider.Name {
			result = append(result, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(n)})
		}
	}
	return result
}

func (r *L2NetworkReconciler) store() allocationStore {
	return allocationStore{Client: r.Client, Reader: r.APIReader}
}

// Persist only our status fields. Check the API actually retained the record
// before making external changes (old schemas silently prune unknown fields).
func (r *L2NetworkReconciler) saveAttachment(ctx context.Context, n *v1.L2Network, a *attachment, managed bool, message string) error {
	key := client.ObjectKeyFromObject(n)
	store := r.store()
	status := v1.OfflineStatus
	if a != nil && a.Phase == attached && message == "" {
		status = v1.OnlineStatus
	}
	err := store.updateNetwork(ctx, key, func(current *v1.L2Network) error {
		if current.UID != n.UID || current.Generation != n.Generation || (current.DeletionTimestamp != nil) != (n.DeletionTimestamp != nil) || !reflect.DeepEqual(current.Status.InterClusterAttachment, n.Status.InterClusterAttachment) {
			return fmt.Errorf("network changed during attachment reconciliation")
		}
		s := &current.Status
		s.InterClusterAttachment = a
		s.AttachmentManaged = managed
		s.AttachmentError = message
		s.ProviderConnectivity = &status
		if current.Spec.Provider == nil && a == nil {
			s.ProviderConnectivity = nil
		}
		if status == v1.OnlineStatus {
			s.InternalConnectivity = &status
			s.ObservedGeneration = n.Generation
		} else {
			s.ObservedGeneration = 0
		}
		return nil
	})
	if err != nil {
		return err
	}
	var fresh v1.L2Network
	if err := store.reader().Get(ctx, key, &fresh); err != nil {
		return err
	}
	if fresh.UID != n.UID || fresh.Generation != n.Generation || (fresh.DeletionTimestamp != nil) != (n.DeletionTimestamp != nil) {
		return fmt.Errorf("network changed while persisting attachment")
	}
	if fresh.Status.AttachmentManaged != managed || !reflect.DeepEqual(fresh.Status.InterClusterAttachment, a) {
		return fmt.Errorf("attachment status was not persisted, verify L2Network CRD")
	}
	*n = fresh
	return nil
}

func (r *L2NetworkReconciler) attachmentFailure(ctx context.Context, n *v1.L2Network, err error) (ctrl.Result, error) {
	return ctrl.Result{}, errors.Join(err, r.saveAttachment(ctx, n, n.Status.InterClusterAttachment, n.Status.AttachmentManaged, err.Error()))
}

func (r *L2NetworkReconciler) ensureNetwork(n *v1.L2Network, c sdnclient.Client) error {
	exists, err := c.CheckNetworkExists(n.Spec.Type, n.Name)
	if err != nil || exists {
		return err
	}
	return c.CreateNetwork(n.Spec.Type, sdnclient.VnetPayload{NetworkId: n.Name})
}

func (r *L2NetworkReconciler) provider(a *attachment) (sdnclient.Client, error) {
	if r.providerClient != nil {
		return r.providerClient(a.ProviderURL)
	}
	return sdnclient.NewClient(sdnclient.InternalType, sdnclient.ClientConfig{BaseURL: a.ProviderURL, Username: "karaf", Password: "karaf"})
}

func membership(c sdnclient.Client, n *v1.L2Network, endpoint string, want bool) error {
	reader, ok := c.(interface {
		HasEndpoint(string, string) (bool, error)
	})
	if !ok || endpoint == "" {
		return fmt.Errorf("cannot verify endpoint %q", endpoint)
	}
	present, err := reader.HasEndpoint(n.Name, endpoint)
	if err != nil || present == want {
		return err
	}
	change := c.DetachPodFromNetwork
	if want {
		change = c.AttachPodToNetwork
	}
	if err := change(n.Spec.Type, sdnclient.VnetPayload{NetworkId: n.Name, Port: []string{endpoint}}); err != nil {
		return err
	}
	present, err = reader.HasEndpoint(n.Name, endpoint)
	if err != nil {
		return err
	}
	if present != want {
		return fmt.Errorf("ONOS endpoint %s has not converged", endpoint)
	}
	return nil
}

func (r *L2NetworkReconciler) physical(ctx context.Context, a *attachment, op talpa.Operation) (string, error) {
	rpc := r.attachmentRPC
	if rpc == nil {
		rpc = talpa.Reconcile
	}
	state, err := rpc(ctx, a.Address, op, &pb.Attachment{SwitchName: a.Switch, Owner: a.ID, Bridge: a.Bridge})
	if err != nil {
		return "", err
	}
	if state.GetOfport() <= 0 || op == talpa.Ensure && (!state.Ready || !state.Present) || op == talpa.Detach && state.Present {
		return "", fmt.Errorf("Talpa did not confirm attachment state")
	}
	endpoint := fmt.Sprintf("of:%s/%d", dp.GenerateID(a.Switch), state.Ofport)
	if a.ProviderEndpoint != "" && endpoint != a.ProviderEndpoint {
		return "", fmt.Errorf("Talpa port differs from recorded endpoint")
	}
	return endpoint, nil
}

func nedLinkOwner(n *v1.L2Network, a *attachment) portOwner {
	o := networkPortOwner(n)
	o.Kind = "NEDLink"
	o.Scope = a.ID
	return o
}

func (r *L2NetworkReconciler) checkReservation(ctx context.Context, n *v1.L2Network, a *attachment) error {
	var nad nettypes.NetworkAttachmentDefinition
	if err := r.store().reader().Get(ctx, client.ObjectKey{Namespace: a.NADNamespace, Name: a.NADName}, &nad); err != nil {
		return err
	}
	var res portReservation
	if string(nad.UID) != a.NADUID || json.Unmarshal([]byte(nad.Annotations[portKey(a.Node)]), &res) != nil || res.Owner != nedLinkOwner(n, a) || res.Node != a.Node {
		return fmt.Errorf("NEDLink reservation changed on %s/%s", a.Node, a.NADName)
	}
	return nil
}

// Recover records written by the previous controller with an all-namespace
// list scope in place of the concrete NAD namespace. Never guess by name.
func (r *L2NetworkReconciler) resolveNADNamespace(ctx context.Context, n *v1.L2Network) error {
	old := n.Status.InterClusterAttachment
	if old == nil || old.NADName == "" || old.NADNamespace != "" {
		return nil
	}
	if old.NADUID == "" {
		return fmt.Errorf("missing NAD UID for %s", old.NADName)
	}
	var list nettypes.NetworkAttachmentDefinitionList
	if err := r.store().reader().List(ctx, &list); err != nil {
		return err
	}
	for _, nad := range list.Items {
		if nad.Name == old.NADName && string(nad.UID) == old.NADUID {
			a := *old
			a.NADNamespace = nad.Namespace
			return r.saveAttachment(ctx, n, &a, true, n.Status.AttachmentError)
		}
	}
	return fmt.Errorf("cannot locate original NAD %s with UID %s", old.NADName, old.NADUID)
}

func (r *L2NetworkReconciler) retire(ctx context.Context, n *v1.L2Network) error {
	if !n.Status.AttachmentManaged {
		return fmt.Errorf("legacy inter-cluster network requires ownership inventory before cleanup")
	}
	if n.Status.InterClusterAttachment == nil {
		return nil
	}
	if err := r.resolveNADNamespace(ctx, n); err != nil {
		return err
	}
	a := *n.Status.InterClusterAttachment
	if a.Phase != detached {
		if a.NADName != "" {
			if err := r.checkReservation(ctx, n, &a); err != nil {
				return err
			}
			a.Phase = retiring
			if err := r.saveAttachment(ctx, n, &a, true, ""); err != nil {
				return err
			}
			// A failed Ensure can leave a partial veth. Lookup must still prove
			// ownership or absence before touching either controller.
			if _, err := r.physical(ctx, &a, talpa.Lookup); err != nil {
				return err
			}
			if a.ProviderEndpoint != "" {
				provider, err := r.provider(&a)
				if err != nil {
					return err
				}
				if err := membership(provider, n, a.ProviderEndpoint, false); err != nil {
					return err
				}
				if err := membership(r.InternalClient, n, a.InternalEndpoint, false); err != nil {
					return err
				}
			}
			if _, err := r.physical(ctx, &a, talpa.Detach); err != nil {
				return err
			}
		}
		// No external work is allowed after this checkpoint, even if a port is
		// reused immediately after release and the status update needs a retry.
		a.Phase = detached
		if err := r.saveAttachment(ctx, n, &a, true, ""); err != nil {
			return err
		}
	}
	owner := nedLinkOwner(n, &a)
	if a.NADName != "" {
		if err := r.store().releasePort(ctx, client.ObjectKey{Namespace: a.NADNamespace, Name: a.NADName}, a.Node, owner); err != nil {
			return err
		}
	} else {
		// Crash between reservation and persisting the NAD name.
		if err := r.store().releaseOwnedPorts(ctx, a.NADNamespace, owner); err != nil {
			return err
		}
	}
	return r.saveAttachment(ctx, n, nil, true, "")
}

func (r *L2NetworkReconciler) desired(ctx context.Context, n *v1.L2Network) (*attachment, error) {
	p := n.Spec.Provider
	if p == nil {
		return nil, nil
	}
	if len(p.Domain) == 0 || p.Domain[0] == "" || p.Name == "" {
		return nil, fmt.Errorf("provider name and domain required")
	}
	var list v1.NetworkEdgeDeviceList
	if err := r.store().reader().List(ctx, &list); err != nil {
		return nil, err
	}
	var a *attachment
	for _, ned := range list.Items {
		if ned.Spec.Provider == nil || ned.Spec.Provider.Name != p.Name || ned.DeletionTimestamp != nil {
			continue
		}
		if a != nil {
			return nil, fmt.Errorf("ambiguous NED for %s", p.Name)
		}
		node := ned.Spec.NodeConfig
		if node == nil || node.NodeName == "" || node.IPAddress == "" || !slices.Contains(ned.Finalizers, l2smFinalizer) {
			return nil, fmt.Errorf("NED %s not initialized", ned.Name)
		}
		sw := dp.GetSwitchName(dp.DatapathParams{NodeName: node.NodeName, ProviderName: p.Name})
		a = &attachment{
			NEDUID: string(ned.UID), NEDNamespace: ned.Namespace, NEDName: ned.Name,
			Node: node.NodeName, Switch: sw, Address: net.JoinHostPort(node.IPAddress, "50051"),
			Provider: p.Name, ProviderURL: "http://" + net.JoinHostPort(p.Domain[0], utils.DefaultIfEmpty(p.SDNPort, "30808")) + "/onos",
			NADNamespace: r.SwitchesNamespace,
		}
	}
	return a, nil
}

func sameTarget(a, b *attachment) bool {
	return b != nil && a.NEDUID == b.NEDUID && a.Address == b.Address && a.Switch == b.Switch && a.ProviderURL == b.ProviderURL && (b.NADNamespace == "" || a.NADNamespace == b.NADNamespace)
}

// An overlay may be deleted while the network survives. Retire only the
// physical attachment and leave the network and its workload allocations intact.
func (r *L2NetworkReconciler) attachmentDraining(ctx context.Context, n *v1.L2Network, a *attachment) (bool, error) {
	if a.Phase == detached || a.Phase == retiring {
		return true, nil
	}
	if a.NADName != "" {
		var nad nettypes.NetworkAttachmentDefinition
		if err := r.store().reader().Get(ctx, client.ObjectKey{Namespace: a.NADNamespace, Name: a.NADName}, &nad); err != nil {
			return false, err
		}
		return nad.Annotations[drainingAnnotation] != "", nil
	}
	// A failed preflight may already have reserved a NAD without saving its name.
	var list nettypes.NetworkAttachmentDefinitionList
	if err := r.store().reader().List(ctx, &list, client.InNamespace(a.NADNamespace), client.MatchingLabels{"app": "l2sm"}); err != nil {
		return false, err
	}
	for _, nad := range list.Items {
		if nad.Annotations[drainingAnnotation] == "" {
			continue
		}
		var claim portReservation
		if json.Unmarshal([]byte(nad.Annotations[portKey(a.Node)]), &claim) == nil && claim.Owner == nedLinkOwner(n, a) {
			return true, nil
		}
	}
	return false, nil
}

func (r *L2NetworkReconciler) reconcileInter(ctx context.Context, n *v1.L2Network) (ctrl.Result, error) {
	fail := func(err error) (ctrl.Result, error) { return r.attachmentFailure(ctx, n, err) }
	if !slices.Contains(n.Finalizers, l2smFinalizer) {
		if err := r.saveAttachment(ctx, n, nil, true, ""); err != nil {
			return ctrl.Result{}, err
		}
		n.Finalizers = append(n.Finalizers, l2smFinalizer)
		if err := r.Update(ctx, n); err != nil {
			return ctrl.Result{}, err
		}
	} else if !n.Status.AttachmentManaged {
		return fail(fmt.Errorf("legacy network requires attachment inventory before reconciliation"))
	}
	if err := r.resolveNADNamespace(ctx, n); err != nil {
		return fail(err)
	}
	old := n.Status.InterClusterAttachment
	if old != nil {
		var ned v1.NetworkEdgeDevice
		err := r.store().reader().Get(ctx, client.ObjectKey{Namespace: old.NEDNamespace, Name: old.NEDName}, &ned)
		if err != nil && !apierrors.IsNotFound(err) {
			return fail(err)
		}
		draining, err := r.attachmentDraining(ctx, n, old)
		if err != nil {
			return fail(err)
		}
		if draining || ned.DeletionTimestamp != nil || string(ned.UID) != old.NEDUID || n.Spec.Provider == nil {
			if err := r.retire(ctx, n); err != nil {
				return fail(err)
			}
			return ctrl.Result{Requeue: true}, nil
		}
	}
	target, err := r.desired(ctx, n)
	if err != nil {
		return fail(err)
	}
	if old != nil && !sameTarget(old, target) {
		if err := r.retire(ctx, n); err != nil {
			return fail(err)
		}
		return ctrl.Result{Requeue: true}, nil
	}
	if target == nil {
		return fail(fmt.Errorf("waiting for an active NED"))
	}
	if old == nil {
		target.ID = uuid.NewString()
		target.Phase = reserving
		if err := r.saveAttachment(ctx, n, target, true, ""); err != nil {
			return ctrl.Result{}, err
		}
		// Close the race with a NED finalizer that observed no dependents.
		fresh, err := r.desired(ctx, n)
		if err != nil {
			return fail(err)
		}
		if !sameTarget(target, fresh) {
			return fail(fmt.Errorf("NED changed during reservation"))
		}
	}
	if err := r.ensureAttachment(ctx, n); err != nil {
		return fail(err)
	}
	return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
}

func (r *L2NetworkReconciler) ensureAttachment(ctx context.Context, n *v1.L2Network) error {
	a := *n.Status.InterClusterAttachment
	if err := r.ensureNetwork(n, r.InternalClient); err != nil {
		return err
	}
	provider, err := r.provider(&a)
	if err != nil {
		return err
	}
	if err := r.ensureNetwork(n, provider); err != nil {
		return err
	}
	for a.Phase == reserving {
		nad, err := r.store().reservePort(ctx, a.NADNamespace, a.Node, nedLinkOwner(n, &a))
		if err != nil {
			return err
		}
		if nad.Annotations[drainingAnnotation] != "" {
			return fmt.Errorf("NAD %s is draining", nad.Name)
		}
		port, err := utils.GetPortNumberFromNetAttachDef(nad.Name)
		if err != nil {
			return err
		}
		sw := dp.GetSwitchName(dp.DatapathParams{NodeName: a.Node, ProviderName: v1.OVERLAY_PROVIDER})
		a.NADNamespace = nad.Namespace
		a.NADName, a.NADUID, a.Bridge = nad.Name, string(nad.UID), "br"+port
		a.InternalEndpoint = "of:" + dp.GenerateID(sw) + "/" + port
		// Do a read-only check before recording permission to mutate.
		// An incompatible Talpa can still be cleaned up while Reserving.
		candidate, err := r.physical(ctx, &a, talpa.Lookup)
		if peer := legacyPeer(err, a.Bridge); peer != "" {
			// No Ensure or ONOS membership write has been attempted in Reserving.
			// Change ownership atomically: never expose the bridge as a free pod port.
			if err := r.store().blockLegacyPeer(ctx, nad, a.Node, nedLinkOwner(n, &a), peer); err != nil {
				return err
			}
			log.FromContext(ctx).Info("Skipping occupied NED bridge", "node", a.Node, "bridge", a.Bridge, "peer", peer)
			continue
		}
		if err != nil {
			return err
		}
		for _, check := range []struct {
			c    sdnclient.Client
			port string
		}{{r.InternalClient, a.InternalEndpoint}, {provider, candidate}} {
			reader, ok := check.c.(interface {
				HasEndpoint(string, string) (bool, error)
			})
			if !ok {
				return fmt.Errorf("cannot inspect ONOS port")
			}
			present, err := reader.HasEndpoint(n.Name, check.port)
			if err != nil {
				return err
			}
			if present {
				return fmt.Errorf("pre-existing endpoint %s requires ownership inventory", check.port)
			}
		}
		a.Phase = pending
		if err := r.saveAttachment(ctx, n, &a, true, ""); err != nil {
			return err
		}
	}
	if err := r.checkReservation(ctx, n, &a); err != nil {
		return err
	}
	endpoint, err := r.physical(ctx, &a, talpa.Ensure)
	if err != nil {
		return err
	}
	if a.ProviderEndpoint == "" {
		a.ProviderEndpoint = endpoint
		if err := r.saveAttachment(ctx, n, &a, true, ""); err != nil {
			return err
		}
	}
	if err := membership(r.InternalClient, n, a.InternalEndpoint, true); err != nil {
		return err
	}
	if err := membership(provider, n, endpoint, true); err != nil {
		return err
	}
	if err := r.ensureIDS(ctx, n); err != nil {
		return err
	}
	if a.Phase != attached {
		if err := dnsinterface.AddServerToLocalCoreDNS(r.Client, n.Name, n.Spec.Provider.Domain[0], n.Spec.Provider.DNSPort); err != nil {
			log.FromContext(ctx).Error(err, "optional DNS forwarding unavailable")
		}
	}
	a.Phase = attached
	return r.saveAttachment(ctx, n, &a, true, "")
}

// Earlier Talpa releases used Unknown for the same specific diagnostic.
// Other failures (including RPC outages) must retain their reservation.
var legacyDiagnostic = regexp.MustCompile("^legacy NED peer (lspeer[0-9]+) on (br[0-9]+) requires inventory$")

func legacyPeer(err error, bridge string) string {
	if err == nil {
		return ""
	}
	st, ok := status.FromError(err)
	if !ok || (st.Code() != codes.AlreadyExists && st.Code() != codes.Unknown) {
		return ""
	}
	match := legacyDiagnostic.FindStringSubmatch(st.Message())
	if match == nil || match[2] != bridge {
		return ""
	}
	return match[1]
}
