package controller

import (
	"context"
	v1 "github.com/Networks-it-uc3m/L2S-M/api/v1"
	nettypes "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Inter-cluster attachment status", func() {
	It("retains attachment identity and concurrent workload allocations in the API server", func() {
		ctx := context.Background()
		n := &v1.L2Network{ObjectMeta: metav1.ObjectMeta{GenerateName: "attachment-", Namespace: "default"}, Spec: v1.L2NetworkSpec{Type: v1.NetworkTypeVnet, NetworkCIDR: "10.10.0.0/24", Provider: &v1.ProviderSpec{Name: "idco", Domain: []string{"192.0.2.1"}}}}
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, n)).To(Succeed()) })
		r := &L2NetworkReconciler{Client: k8sClient}
		a := &attachment{ID: "owner", Phase: pending, NEDUID: "uid", NEDName: "ned", NEDNamespace: "default", Node: "worker", Address: "192.0.2.2:50051", Switch: "test", Provider: "idco", ProviderURL: "http://192.0.2.1/onos", NADNamespace: "default", NADName: "overlay-veth1", NADUID: "nad", Bridge: "br1", InternalEndpoint: "of:local/1", ProviderEndpoint: "of:remote/20001"}
		Expect(r.saveAttachment(ctx, n, a, true, "")).To(Succeed())
		_, err := r.store().reserveIPs(ctx, client.ObjectKeyFromObject(n), "workload", "uid", nil)
		Expect(err).NotTo(HaveOccurred())
		a.Phase = attached
		Expect(r.saveAttachment(ctx, n, a, true, "")).To(Succeed())
		Expect(n.Status.InterClusterAttachment).To(Equal(a))
		Expect(n.Status.ObservedGeneration).To(Equal(n.Generation))
		Expect(n.Status.PodAllocations).To(HaveLen(1))
	})
})

var _ = Describe("NAD namespace recovery", func() {
	It("recovers a pending record by UID across namespaces and rejects a replacement", func() {
		ctx := context.Background()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "switches-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, ns)).To(Succeed()) })
		nad := &nettypes.NetworkAttachmentDefinition{ObjectMeta: metav1.ObjectMeta{Name: "overlay-veth1", Namespace: ns.Name, Labels: map[string]string{"app": "l2sm"}}}
		Expect(k8sClient.Create(ctx, nad)).To(Succeed())
		n := &v1.L2Network{ObjectMeta: metav1.ObjectMeta{GenerateName: "pending-", Namespace: "default"}, Spec: v1.L2NetworkSpec{Type: v1.NetworkTypeVnet, Provider: &v1.ProviderSpec{Name: "idco", Domain: []string{"192.0.2.1"}}}}
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, n)).To(Succeed()) })
		r := &L2NetworkReconciler{Client: k8sClient}
		a := &attachment{ID: "owner", Phase: pending, NEDUID: "uid", NEDName: "ned", NEDNamespace: "default", Node: "worker", Address: "192.0.2.2:50051", Switch: "test", Provider: "idco", ProviderURL: "http://192.0.2.1/onos", NADName: nad.Name, NADUID: string(nad.UID), Bridge: "br1"}
		_, err := r.store().reservePort(ctx, ns.Name, a.Node, nedLinkOwner(n, a))
		Expect(err).NotTo(HaveOccurred())
		Expect(r.saveAttachment(ctx, n, a, true, "old controller")).To(Succeed())
		Expect(r.resolveNADNamespace(ctx, n)).To(Succeed())
		Expect(n.Status.InterClusterAttachment.NADNamespace).To(Equal(ns.Name))
		Expect(r.checkReservation(ctx, n, n.Status.InterClusterAttachment)).To(Succeed())
		a.NADUID = "another-uid"
		Expect(r.saveAttachment(ctx, n, a, true, "old controller")).To(Succeed())
		Expect(r.resolveNADNamespace(ctx, n)).To(HaveOccurred())
	})
})
