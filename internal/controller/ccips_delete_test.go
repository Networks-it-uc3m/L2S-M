package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	l2smv1 "github.com/Networks-it-uc3m/L2S-M/api/v1"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func ccipsDeletingHarness(t *testing.T, kind string, entries StoredTunnelMap) *ccipsRetryHarness {
	t.Helper()
	h := newCcipsRetryHarness(t, kind, []l2smv1.Tunnel{{EndpointA: "a", EndpointB: "b"}})
	for key, value := range entries {
		value := value
		if err := h.store.mutate(context.Background(), key, func(StoredTunnel) (StoredTunnel, bool, error) { return value, true, nil }); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.store.Delete(context.Background(), h.store.owner); err != nil {
		t.Fatal(err)
	}
	return h
}
func ccipsOwnerStillExists(t *testing.T, h *ccipsRetryHarness) bool {
	t.Helper()
	owner := h.store.owner.DeepCopyObject().(client.Object)
	err := h.store.Get(context.Background(), client.ObjectKeyFromObject(owner), owner)
	if apierrors.IsNotFound(err) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return true
}
func TestCcipsDeleteAcceptsAlreadyAbsentTunnels(t *testing.T) {
	for _, kind := range []string{"overlay", "interoverlay"} {
		for _, status := range []int{204, 404, 410} {
			t.Run(fmt.Sprintf("%s/%d", kind, status), func(t *testing.T) {
				h := ccipsDeletingHarness(t, kind, StoredTunnelMap{"a__b": {ID: "remote-id", State: "Created"}})
				deletes := 0
				setCcipsTransport(t, func(req *http.Request) (*http.Response, error) {
					deletes++
					if req.Method != "DELETE" || req.URL.Path != "/ccips/remote-id" {
						t.Fatalf("unexpected request: %v", req)
					}
					if h.entry(t, "a__b").ID != "remote-id" {
						t.Fatal("entry removed before DELETE response")
					}
					return ccipsResponse(status, ""), nil
				})
				if _, err := h.run(); err != nil {
					t.Fatal(err)
				}
				if deletes != 1 || ccipsOwnerStillExists(t, h) || h.entry(t, "a__b").ID != "" {
					t.Fatal("completed deletion retained tunnel/finalizer")
				}
			})
		}
	}
}
func TestCcipsDeleteFailureKeepsEntryAndFinalizer(t *testing.T) {
	for _, kind := range []string{"overlay", "interoverlay"} {
		t.Run(kind, func(t *testing.T) {
			h := ccipsDeletingHarness(t, kind, StoredTunnelMap{"a__b": {ID: "remote-id", State: "Created"}})
			setCcipsTransport(t, func(*http.Request) (*http.Response, error) { return ccipsResponse(503, "try later"), nil })
			if _, err := h.run(); err == nil {
				t.Fatal("DELETE failure ignored")
			}
			if !ccipsOwnerStillExists(t, h) || h.entry(t, "a__b").ID != "remote-id" {
				t.Fatal("DELETE failure discarded remote cleanup state")
			}
		})
	}
}
func TestCcipsDeleteRetriesLocalConflictWithoutRepeatingHTTP(t *testing.T) {
	for _, kind := range []string{"overlay", "interoverlay"} {
		t.Run(kind, func(t *testing.T) {
			h := ccipsDeletingHarness(t, kind, StoredTunnelMap{"a__b": {ID: "remote-id", State: "Created"}})
			deletes := 0
			setCcipsTransport(t, func(*http.Request) (*http.Response, error) {
				deletes++
				cm, _, err := h.store.load(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				cm.Annotations = map[string]string{"test": "concurrent metadata update"}
				if err := h.store.Update(context.Background(), cm); err != nil {
					t.Fatal(err)
				}
				return ccipsResponse(204, ""), nil
			})
			if _, err := h.run(); err != nil {
				t.Fatal(err)
			}
			if deletes != 1 || ccipsOwnerStillExists(t, h) {
				t.Fatal("ConfigMap conflict repeated DELETE or kept finalizer")
			}
		})
	}
}
func TestCcipsDeleteRetainsUncertainNoIDEntries(t *testing.T) {
	for _, kind := range []string{"overlay", "interoverlay"} {
		for _, entry := range []StoredTunnel{
			{State: "Pending", AttemptID: "in-flight", CreationOutcome: ccipsOutcomeNotCreated},
			{State: "Failed", CreationOutcome: ccipsOutcomeUnknown},
			{State: "Pending"}, {State: "Failed"}, {State: "Created"},
		} {
			t.Run(kind+"/"+entry.State+"/"+entry.CreationOutcome, func(t *testing.T) {
				h := ccipsDeletingHarness(t, kind, StoredTunnelMap{"a__b": entry})
				setCcipsTransport(t, func(*http.Request) (*http.Response, error) {
					t.Fatal("cannot issue DELETE without a recovered remote ID")
					return nil, nil
				})
				if _, err := h.run(); err == nil || !strings.Contains(err.Error(), "cleanup blocked") {
					t.Fatalf("ambiguous entry not reported: %v", err)
				}
				_, entries, err := h.store.load(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				if !ccipsOwnerStillExists(t, h) || len(entries) != 1 {
					t.Fatal("ambiguous entry/finalizer silently discarded")
				}
			})
		}
	}
}
func TestCcipsDeleteCanCleanDefinitivelyRejectedCreation(t *testing.T) {
	for _, kind := range []string{"overlay", "interoverlay"} {
		t.Run(kind, func(t *testing.T) {
			h := newCcipsRetryHarness(t, kind, []l2smv1.Tunnel{{EndpointA: "a", EndpointB: "b"}})
			posts := 0
			setCcipsTransport(t, func(req *http.Request) (*http.Response, error) {
				posts++
				if req.Method != "POST" {
					t.Fatal("unexpected DELETE for rejected creation")
				}
				return ccipsResponse(400, "invalid request"), nil
			})
			if _, err := h.run(); err != nil {
				t.Fatal(err)
			}
			if !ccipsDefinitelyNotCreated(h.entry(t, "a__b")) {
				t.Fatal("explicit rejection not classified as non-creation")
			}
			if err := h.store.Delete(context.Background(), h.store.owner); err != nil {
				t.Fatal(err)
			}
			if _, err := h.run(); err != nil {
				t.Fatal(err)
			}
			if posts != 1 || ccipsOwnerStillExists(t, h) {
				t.Fatal("definitively rejected request blocked overlay deletion")
			}
		})
	}
}
func TestCcipsRejectionDoesNotEraseEarlierUncertainCreation(t *testing.T) {
	h := newCcipsRetryHarness(t, "overlay", []l2smv1.Tunnel{{EndpointA: "a", EndpointB: "b"}})
	calls := 0
	setCcipsTransport(t, func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return nil, fmt.Errorf("response lost after POST")
		}
		return ccipsResponse(400, "retry rejected"), nil
	})
	if _, err := h.run(); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(30 * time.Second)
	if _, err := h.run(); err != nil {
		t.Fatal(err)
	}
	if h.entry(t, "a__b").CreationOutcome != ccipsOutcomeUnknown {
		t.Fatal("later rejection erased uncertain earlier attempt")
	}
	if err := h.store.Delete(context.Background(), h.store.owner); err != nil {
		t.Fatal(err)
	}
	if _, err := h.run(); err == nil {
		t.Fatal("uncertain history was discarded")
	}
	if !ccipsOwnerStillExists(t, h) {
		t.Fatal("removed finalizer despite uncertain history")
	}
}
func TestCcipsDeleteRecoversWhenMissingIDBecomesAvailable(t *testing.T) {
	for _, kind := range []string{"overlay", "interoverlay"} {
		t.Run(kind, func(t *testing.T) {
			h := ccipsDeletingHarness(t, kind, StoredTunnelMap{"a__b": {State: "Pending"}, "b__c": {State: "Created", ID: "known-id"}})
			deletes := 0
			setCcipsTransport(t, func(*http.Request) (*http.Response, error) { deletes++; return ccipsResponse(204, ""), nil })
			if _, err := h.run(); err != nil {
				t.Fatal("unknown entry prevented cleaning a known ID", err)
			}
			if deletes != 1 || !ccipsOwnerStillExists(t, h) {
				t.Fatal("known tunnel not cleaned or unresolved finalizer removed")
			}
			if _, err := h.run(); err == nil {
				t.Fatal("unresolved entry was not retained")
			}
			if err := h.store.mutate(context.Background(), "a__b", func(entry StoredTunnel) (StoredTunnel, bool, error) {
				entry.ID = "recovered-id"
				entry.State = "Created"
				return entry, true, nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := h.run(); err != nil {
				t.Fatal(err)
			}
			if deletes != 2 || ccipsOwnerStillExists(t, h) {
				t.Fatal("cleanup did not resume after ID recovery")
			}
		})
	}
}
func TestCcipsNoPOSTIsSentAfterDeletionBegins(t *testing.T) {
	h := ccipsDeletingHarness(t, "overlay", nil)
	setCcipsTransport(t, func(*http.Request) (*http.Response, error) { t.Fatal("POST raced with deletion"); return nil, nil })
	_, err := h.store.createTunnel(context.Background(), "a", "b", "http://192.0.2.10:5000/ccips", TunnelRequest{}, func() time.Time { return h.now }, logr.Discard())
	if err != nil {
		t.Fatal(err)
	}
	if !ccipsDefinitelyNotCreated(h.entry(t, "a__b")) {
		t.Fatal("suppressed POST was not recorded as non-creation")
	}
}

type ccipsDeletionWriteFailure struct {
	client.Client
	failed bool
}

func (c *ccipsDeletionWriteFailure) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if cm, ok := obj.(*corev1.ConfigMap); ok && !c.failed {
		var entries StoredTunnelMap
		if err := json.Unmarshal([]byte(cm.Data["tunnels.json"]), &entries); err == nil && len(entries) == 0 {
			c.failed = true
			return apierrors.NewServiceUnavailable("injected write failure after remote DELETE")
		}
	}
	return c.Client.Update(ctx, obj, opts...)
}
func TestCcipsRepeatedDelete404CompletesAfterLostResponseOrWriteFailure(t *testing.T) {
	for _, kind := range []string{"overlay", "interoverlay"} {
		for _, fault := range []string{"lost response", "write unavailable"} {
			t.Run(kind+"/"+fault, func(t *testing.T) {
				h := ccipsDeletingHarness(t, kind, StoredTunnelMap{"a__b": {ID: "remote-id", State: "Created"}})
				if fault == "write unavailable" {
					atomic := h.store.Client.(*atomicFakeClient)
					atomic.Client = &ccipsDeletionWriteFailure{Client: atomic.Client}
				}
				calls := 0
				setCcipsTransport(t, func(*http.Request) (*http.Response, error) {
					calls++
					if calls == 1 {
						if fault == "lost response" {
							return nil, fmt.Errorf("response lost after remote deletion")
						}
						return ccipsResponse(204, ""), nil
					}
					return ccipsResponse(404, "already absent"), nil
				})
				if _, err := h.run(); err == nil {
					t.Fatal("expected simulated failure after remote deletion")
				}
				if !ccipsOwnerStillExists(t, h) || h.entry(t, "a__b").ID != "remote-id" {
					t.Fatal("first failed cleanup lost recovery state")
				}
				if _, err := h.run(); err != nil {
					t.Fatalf("404 prevented idempotent completion: %v", err)
				}
				if calls != 2 || ccipsOwnerStillExists(t, h) {
					t.Fatal("retry did not finish deletion")
				}
			})
		}
	}
}
