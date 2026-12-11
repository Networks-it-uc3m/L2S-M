package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	l2smv1 "github.com/Networks-it-uc3m/L2S-M/api/v1"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type ccipsRetryHarness struct {
	store ccipsTunnelStore
	run   func() (ctrl.Result, error)
	now   time.Time
}

func newCcipsRetryHarness(t *testing.T, kind string, tunnels []l2smv1.Tunnel) *ccipsRetryHarness {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := l2smv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	meta := metav1.ObjectMeta{Name: "retry", Namespace: "default", UID: "recipe-uid", Finalizers: []string{l2smFinalizer}}
	var owner client.Object
	if kind == "overlay" {
		owner = &l2smv1.CcipsOverlay{ObjectMeta: meta, Spec: l2smv1.CcipsOverlaySpec{ControllerIP: "192.0.2.10", Nodes: []string{"a", "b", "c"}, Tunnels: tunnels}}
	} else {
		owner = &l2smv1.CcipsInterOverlay{ObjectMeta: meta, Spec: l2smv1.CcipsInterOverlaySpec{ControllerIP: "192.0.2.10", Clusters: []l2smv1.Cluster{{Name: "a", Address: "192.0.2.1"}, {Name: "b", Address: "192.0.2.2"}, {Name: "c", Address: "192.0.2.3"}}, Tunnels: tunnels}}
	}
	objects := []client.Object{owner}
	for i, name := range []string{"a", "b", "c"} {
		objects = append(objects, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: fmt.Sprintf("192.0.2.%d", i+1)}}}})
	}
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	c := &atomicFakeClient{Client: base}
	h := &ccipsRetryHarness{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(owner)}
	cmName := "retry-tunnels"
	if kind == "overlay" {
		r := &CcipsOverlayReconciler{Client: c, APIReader: c, Scheme: scheme, Now: func() time.Time { return h.now }}
		h.run = func() (ctrl.Result, error) { return r.Reconcile(context.Background(), request) }
	} else {
		cmName = "retry-inter-tunnels"
		r := &CcipsInterOverlayReconciler{Client: c, APIReader: c, Scheme: scheme, Now: func() time.Time { return h.now }}
		h.run = func() (ctrl.Result, error) { return r.Reconcile(context.Background(), request) }
	}
	h.store = ccipsTunnelStore{Client: c, reader: c, scheme: scheme, owner: owner, name: cmName}
	return h
}
func ccipsResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}
func (h *ccipsRetryHarness) entry(t *testing.T, key string) StoredTunnel {
	t.Helper()
	_, entries, err := h.store.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return entries[key]
}
func setCcipsTransport(t *testing.T, transport interOverlayTransport) {
	t.Helper()
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = transport
}

func TestCcipsFailedTunnelRetriesAfterDelay(t *testing.T) {
	for _, kind := range []string{"overlay", "interoverlay"} {
		t.Run(kind, func(t *testing.T) {
			h := newCcipsRetryHarness(t, kind, []l2smv1.Tunnel{{EndpointA: "a", EndpointB: "b"}})
			posts := 0
			var keys []string
			setCcipsTransport(t, func(req *http.Request) (*http.Response, error) {
				posts++
				keys = append(keys, req.Header.Get("Idempotency-Key"))
				if posts == 1 {
					return ccipsResponse(503, "try later"), nil
				}
				return ccipsResponse(201, `{"id":"created-after-retry"}`), nil
			})
			result, err := h.run()
			if err != nil || result.RequeueAfter != 30*time.Second {
				t.Fatalf("failure not scheduled: %+v %v", result, err)
			}
			failed := h.entry(t, "a__b")
			if failed.State != "Failed" || failed.Attempts != 1 || !strings.Contains(failed.LastError, "503") || failed.NextAttemptAt == nil {
				t.Fatalf("failure not persisted: %+v", failed)
			}
			h.now = h.now.Add(29 * time.Second)
			result, err = h.run()
			if err != nil || posts != 1 || result.RequeueAfter != time.Second {
				t.Fatalf("early reconcile retried request: posts=%d result=%+v err=%v", posts, result, err)
			}
			h.now = h.now.Add(time.Second)
			result, err = h.run()
			if err != nil || posts != 2 || result.RequeueAfter != 0 {
				t.Fatalf("scheduled retry did not succeed: %+v %v posts=%d", result, err, posts)
			}
			created := h.entry(t, "a__b")
			if created.State != "Created" || created.ID != "created-after-retry" || created.NextAttemptAt != nil || created.LastError != "" || created.Attempts != 2 {
				t.Fatalf("success not persisted: %+v", created)
			}
			if len(keys) != 2 || keys[0] == "" || keys[0] != keys[1] {
				t.Fatal("request idempotency key was not stable across retries")
			}
			if _, err := h.run(); err != nil || posts != 2 {
				t.Fatal("completed tunnel was recreated", err)
			}
		})
	}
}

func TestCcipsPendingEntriesEventuallyRecover(t *testing.T) {
	for _, kind := range []string{"overlay", "interoverlay"} {
		for _, legacy := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/legacy=%v", kind, legacy), func(t *testing.T) {
				h := newCcipsRetryHarness(t, kind, []l2smv1.Tunnel{{EndpointA: "a", EndpointB: "b"}})
				pending := StoredTunnel{EndpointA: "a", EndpointB: "b", State: "Pending", Attempts: 1, AttemptID: "old-process"}
				wait := ccipsPendingTimeout
				if !legacy {
					due := metav1.NewTime(h.now.Add(wait))
					pending.NextAttemptAt = &due
				} else {
					wait = 30 * time.Second
				}
				if err := h.store.mutate(context.Background(), "a__b", func(StoredTunnel) (StoredTunnel, bool, error) { return pending, true, nil }); err != nil {
					t.Fatal(err)
				}
				posts := 0
				setCcipsTransport(t, func(*http.Request) (*http.Response, error) {
					posts++
					return ccipsResponse(201, `{"id":"recovered"}`), nil
				})
				result, err := h.run()
				if err != nil || result.RequeueAfter != wait || posts != 0 {
					t.Fatalf("pending request was not protected/scheduled: %+v %v posts=%d", result, err, posts)
				}
				h.now = h.now.Add(wait)
				if _, err := h.run(); err != nil || posts != 1 {
					t.Fatalf("pending entry never recovered: %v posts=%d", err, posts)
				}
			})
		}
	}
}

func TestCcipsPersistsEarlierSuccessWhenLaterTunnelFails(t *testing.T) {
	for _, kind := range []string{"overlay", "interoverlay"} {
		t.Run(kind, func(t *testing.T) {
			h := newCcipsRetryHarness(t, kind, []l2smv1.Tunnel{{EndpointA: "a", EndpointB: "b"}, {EndpointA: "b", EndpointB: "c"}})
			calls := map[string]int{}
			setCcipsTransport(t, func(req *http.Request) (*http.Response, error) {
				var payload TunnelRequest
				if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
					t.Fatal(err)
				}
				source := payload.Nodes[0].IPData
				calls[source]++
				if source == "192.0.2.2" && calls[source] == 1 {
					return ccipsResponse(500, "failure"), nil
				}
				return ccipsResponse(201, fmt.Sprintf(`{"id":"%s-tunnel"}`, source)), nil
			})
			if _, err := h.run(); err != nil {
				t.Fatal(err)
			}
			if h.entry(t, "a__b").ID == "" || h.entry(t, "b__c").State != "Failed" {
				t.Fatal("successful ID lost when a later tunnel failed")
			}
			h.now = h.now.Add(30 * time.Second)
			if _, err := h.run(); err != nil {
				t.Fatal(err)
			}
			if calls["192.0.2.1"] != 1 || calls["192.0.2.2"] != 2 {
				t.Fatalf("successful tunnel was retried: %v", calls)
			}
		})
	}
}

func TestCcipsInvalidAndLostResponsesAreRetryable(t *testing.T) {
	for _, failure := range []string{"transport", "read", "invalid JSON", "missing ID", "HTTP 400"} {
		t.Run(failure, func(t *testing.T) {
			h := newCcipsRetryHarness(t, "overlay", []l2smv1.Tunnel{{EndpointA: "a", EndpointB: "b"}})
			setCcipsTransport(t, func(*http.Request) (*http.Response, error) {
				switch failure {
				case "transport":
					return nil, fmt.Errorf("connection refused")
				case "read":
					response := ccipsResponse(201, "")
					response.Body = ccipsBrokenBody{}
					return response, nil
				case "invalid JSON":
					return ccipsResponse(201, "invalid"), nil
				case "missing ID":
					return ccipsResponse(201, `{}`), nil
				default:
					return ccipsResponse(400, "bad request"), nil
				}
			})
			result, err := h.run()
			if err != nil || result.RequeueAfter != 30*time.Second || h.entry(t, "a__b").State != "Failed" {
				t.Fatalf("error left Pending forever: %+v %v", result, err)
			}
		})
	}
}

type ccipsBrokenBody struct{}

func (ccipsBrokenBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
func (ccipsBrokenBody) Close() error             { return nil }

func TestCcipsRetryBackoffIsCapped(t *testing.T) {
	for i, want := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 5 * time.Minute, 5 * time.Minute} {
		if got := ccipsRetryDelay(i + 1); got != want {
			t.Fatalf("attempt %d: got %s want %s", i+1, got, want)
		}
	}
}

func TestCcipsClaimsAreExclusive(t *testing.T) {
	h := newCcipsRetryHarness(t, "overlay", nil)
	var workers sync.WaitGroup
	claims := make(chan StoredTunnel, 10)
	failures := make(chan error, 10)
	for i := 0; i < 10; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			claim, _, err := h.store.claim(context.Background(), "a__b", "a", "b", "request-key", h.now)
			claims <- claim
			failures <- err
		}()
	}
	workers.Wait()
	close(claims)
	close(failures)
	for err := range failures {
		if err != nil {
			t.Fatal(err)
		}
	}
	count := 0
	for claim := range claims {
		if claim.AttemptID != "" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly one POST claim, got %d", count)
	}
}

type ccipsConflictClient struct {
	client.Client
	conflicts int
}

func (c *ccipsConflictClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if cm, ok := obj.(*corev1.ConfigMap); ok && c.conflicts == 0 {
		var entries StoredTunnelMap
		_ = json.Unmarshal([]byte(cm.Data["tunnels.json"]), &entries)
		if ccipsCreated(entries["a__b"]) {
			c.conflicts++
			return conflict("configmaps", cm.Name)
		}
	}
	return c.Client.Update(ctx, obj, opts...)
}
func TestCcipsCompletionConflictDoesNotRepeatPOST(t *testing.T) {
	h := newCcipsRetryHarness(t, "overlay", nil)
	h.store.Client = &ccipsConflictClient{Client: h.store.Client}
	posts := 0
	setCcipsTransport(t, func(*http.Request) (*http.Response, error) {
		posts++
		return ccipsResponse(201, `{"id":"known-id"}`), nil
	})
	if _, err := h.store.createTunnel(context.Background(), "a", "b", "http://192.0.2.10:5000/ccips", TunnelRequest{}, func() time.Time { return h.now }, logr.Discard()); err != nil {
		t.Fatal(err)
	}
	if posts != 1 || h.entry(t, "a__b").ID != "known-id" {
		t.Fatal("completion conflict lost the successful response or retried POST")
	}
}

func TestCcipsSlowLaterTunnelDoesNotRestartEarlierRetryDelay(t *testing.T) {
	h := newCcipsRetryHarness(t, "interoverlay", []l2smv1.Tunnel{{EndpointA: "a", EndpointB: "b"}, {EndpointA: "b", EndpointB: "c"}})
	setCcipsTransport(t, func(req *http.Request) (*http.Response, error) {
		var payload TunnelRequest
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if payload.Nodes[0].IPData == "192.0.2.1" {
			return ccipsResponse(503, "retry"), nil
		}
		h.now = h.now.Add(10 * time.Second)
		return ccipsResponse(201, `{"id":"second"}`), nil
	})
	result, err := h.run()
	if err != nil || result.RequeueAfter != 20*time.Second {
		t.Fatalf("retry delay was restarted after later request: %+v %v", result, err)
	}
}

func TestCcipsCreationResponseFormats(t *testing.T) {
	const id = "7d645cd3-0428-46d8-b43a-982675f90ab7"
	for _, kind := range []string{"overlay", "interoverlay"} {
		for _, body := range []string{`"` + id + `"`, `{"id":"` + id + `"}`} {
			t.Run(kind+"/"+body, func(t *testing.T) {
				h := newCcipsRetryHarness(t, kind, []l2smv1.Tunnel{{EndpointA: "a", EndpointB: "b"}})
				posts := 0
				setCcipsTransport(t, func(req *http.Request) (*http.Response, error) {
					posts++
					return ccipsResponse(http.StatusOK, body), nil
				})
				for i := 0; i < 2; i++ {
					result, err := h.run()
					if err != nil || result.RequeueAfter != 0 || result.Requeue {
						t.Fatalf("unexpected reconciliation result: %+v, %v", result, err)
					}
				}
				entry := h.entry(t, "a__b")
				if !ccipsCreated(entry) || entry.ID != id || entry.NextAttemptAt != nil || posts != 1 {
					t.Fatalf("successful ID not persisted or POST repeated: entry=%+v posts=%d", entry, posts)
				}
			})
		}
	}
}

func TestCcipsCreationRejectsInvalidIDs(t *testing.T) {
	for _, body := range []string{`""`, `"   "`, `null`, `{}`, `{"id":" "}`, `123`, `[]`, `"unterminated`, `"id" {}`} {
		t.Run(body, func(t *testing.T) {
			setCcipsTransport(t, func(req *http.Request) (*http.Response, error) {
				return ccipsResponse(http.StatusOK, body), nil
			})
			id, err := postCcipsTunnel(context.Background(), "http://ccips.test/ccips", []byte(`{}`), "key")
			if err == nil || id != "" {
				t.Fatalf("invalid response accepted: id=%q err=%v", id, err)
			}
		})
	}
}
