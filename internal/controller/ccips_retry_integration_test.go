package controller

import (
	"context"
	"sync"
	"time"

	l2smv1 "github.com/Networks-it-uc3m/L2S-M/api/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ = Describe("CCIPS retry state", func() {
	It("claims exclusively and persists retry recovery through API-server resource versions", func() {
		ctx := context.Background()
		recipe := &l2smv1.CcipsOverlay{ObjectMeta: metav1.ObjectMeta{GenerateName: "ccips-retry-", Namespace: "default"}, Spec: l2smv1.CcipsOverlaySpec{ControllerIP: "192.0.2.10", Nodes: []string{}, Tunnels: []l2smv1.Tunnel{}}}
		Expect(k8sClient.Create(ctx, recipe)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, recipe)).To(Succeed()) })
		store := ccipsTunnelStore{Client: k8sClient, reader: k8sClient, scheme: k8sClient.Scheme(), owner: recipe, name: recipe.Name + "-tunnels"}
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		var workers sync.WaitGroup
		claims := make(chan StoredTunnel, 10)
		failures := make(chan error, 10)
		for i := 0; i < 10; i++ {
			workers.Add(1)
			go func() {
				defer workers.Done()
				attempt, _, err := store.claim(ctx, "a__b", "a", "b", "stable-request-key", now)
				claims <- attempt
				failures <- err
			}()
		}
		workers.Wait()
		close(claims)
		close(failures)
		for err := range failures {
			Expect(err).NotTo(HaveOccurred())
		}
		count := 0
		for claim := range claims {
			if claim.AttemptID != "" {
				count++
			}
		}
		Expect(count).To(Equal(1))
		cm, entries, err := store.load(ctx)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, cm)).To(Succeed()) })
		Expect(entries["a__b"].State).To(Equal("Pending"))
		Expect(entries["a__b"].Attempts).To(Equal(1))
		// Simulate a restarted reconciler after the old attempt lease expires.
		now = now.Add(ccipsPendingTimeout)
		attempt, wait, err := store.claim(ctx, "a__b", "a", "b", "stable-request-key", now)
		Expect(err).NotTo(HaveOccurred())
		Expect(wait).To(BeZero())
		Expect(attempt.Attempts).To(Equal(2))
		Expect(store.finish(ctx, "a__b", attempt, "", context.DeadlineExceeded, now)).To(Succeed())
		_, entries, err = store.load(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(entries["a__b"].State).To(Equal("Failed"))
		Expect(entries["a__b"].LastError).To(ContainSubstring("deadline"))
		attempt, wait, err = store.claim(ctx, "a__b", "a", "b", "stable-request-key", now)
		Expect(err).NotTo(HaveOccurred())
		Expect(attempt.AttemptID).To(BeEmpty())
		Expect(wait).To(Equal(time.Minute))
		now = now.Add(wait)
		attempt, _, err = store.claim(ctx, "a__b", "a", "b", "stable-request-key", now)
		Expect(err).NotTo(HaveOccurred())
		Expect(store.finish(ctx, "a__b", attempt, "created-id", nil, now)).To(Succeed())
		_, entries, err = store.load(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(entries["a__b"].State).To(Equal("Created"))
		Expect(entries["a__b"].ID).To(Equal("created-id"))
		Expect(entries["a__b"].NextAttemptAt).To(BeNil())
	})
})
