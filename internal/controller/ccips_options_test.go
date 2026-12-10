package controller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	l2smv1 "github.com/Networks-it-uc3m/L2S-M/api/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestCcipsOptionalRequestSettings(t *testing.T) {
	for _, kind := range []string{"overlay", "interoverlay"} {
		for _, example := range []struct {
			name             string
			enc, intAlg      []string
			soft, hard       *l2smv1.CcipsLifetime
			wantEnc, wantInt []string
		}{
			{name: "omitted", wantEnc: []string{}, wantInt: []string{}},
			{name: "empty", enc: []string{}, intAlg: []string{}, wantEnc: []string{}, wantInt: []string{}},
			{name: "blank entries", enc: []string{"", " "}, intAlg: []string{""}, wantEnc: []string{}, wantInt: []string{}},
			{name: "custom", enc: []string{"aes-cbc", "aes-gcm"}, intAlg: []string{"sha2-256"}, soft: &l2smv1.CcipsLifetime{NTime: 1500}, hard: &l2smv1.CcipsLifetime{NTime: 3000}, wantEnc: []string{"aes-cbc", "aes-gcm"}, wantInt: []string{"sha2-256"}},
			{name: "only soft lifetime", soft: &l2smv1.CcipsLifetime{NTime: 0}, wantEnc: []string{}, wantInt: []string{}},
			{name: "only hard lifetime", hard: &l2smv1.CcipsLifetime{NTime: 3000}, wantEnc: []string{}, wantInt: []string{}},
		} {
			t.Run(kind+"/"+example.name, func(t *testing.T) {
				scheme := runtime.NewScheme()
				if err := corev1.AddToScheme(scheme); err != nil {
					t.Fatal(err)
				}
				if err := l2smv1.AddToScheme(scheme); err != nil {
					t.Fatal(err)
				}
				meta := metav1.ObjectMeta{Name: "ccips", Namespace: "default", Finalizers: []string{l2smFinalizer}}
				tunnels := []l2smv1.Tunnel{{EndpointA: "a", EndpointB: "b"}}
				var recipe client.Object
				var reconcile func(context.Context, ctrl.Request) (ctrl.Result, error)
				if kind == "overlay" {
					recipe = &l2smv1.CcipsOverlay{ObjectMeta: meta, Spec: l2smv1.CcipsOverlaySpec{ControllerIP: "192.0.2.10", Nodes: []string{"a", "b"}, Tunnels: tunnels, EncAlg: example.enc, IntAlg: example.intAlg, SoftLifetime: example.soft, HardLifetime: example.hard}}
				} else {
					recipe = &l2smv1.CcipsInterOverlay{ObjectMeta: meta, Spec: l2smv1.CcipsInterOverlaySpec{ControllerIP: "192.0.2.10", Clusters: []l2smv1.Cluster{{Name: "a", Address: "192.0.2.1"}, {Name: "b", Address: "192.0.2.2"}}, Tunnels: tunnels, EncAlg: example.enc, IntAlg: example.intAlg, SoftLifetime: example.soft, HardLifetime: example.hard}}
				}
				c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					// Match API-server timestamps; the pre-existing overlay
					// reconciler uses CreationTimestamp to distinguish create/update.
					obj.SetCreationTimestamp(metav1.Now())
					return c.Create(ctx, obj, opts...)
				}}).WithObjects(recipe,
					&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.0.2.1"}}}},
					&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "b"}, Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.0.2.2"}}}},
				).Build()
				if kind == "overlay" {
					r := &CcipsOverlayReconciler{Client: c, Scheme: scheme}
					reconcile = r.Reconcile
				} else {
					r := &CcipsInterOverlayReconciler{Client: c, Scheme: scheme}
					reconcile = r.Reconcile
				}
				previous := http.DefaultTransport
				t.Cleanup(func() { http.DefaultTransport = previous })
				posts := 0
				http.DefaultTransport = interOverlayTransport(func(req *http.Request) (*http.Response, error) {
					posts++
					if req.Method != "POST" || req.URL.Path != "/ccips" || req.Header.Get("Content-Type") != "application/json" {
						t.Fatalf("unexpected HTTP request: %v", req)
					}
					var wire map[string]json.RawMessage
					if err := json.NewDecoder(req.Body).Decode(&wire); err != nil {
						t.Fatal(err)
					}
					for key, want := range map[string][]string{"encAlg": example.wantEnc, "intAlg": example.wantInt} {
						var actual []string
						if err := json.Unmarshal(wire[key], &actual); err != nil {
							t.Fatal(err)
						}
						if !reflect.DeepEqual(actual, want) {
							t.Fatalf("%s=%s; want %v (empty arrays must not become null)", key, wire[key], want)
						}
					}
					for key, want := range map[string]*l2smv1.CcipsLifetime{"softLifetime": example.soft, "hardLifetime": example.hard} {
						value, present := wire[key]
						if !present {
							t.Fatalf("%s missing from CCIPS request", key)
						}
						if want == nil {
							fallback := 1500
							if key == "hardLifetime" {
								fallback = 3000
							}
							want = &l2smv1.CcipsLifetime{NTime: fallback}
						}
						var actual l2smv1.CcipsLifetime
						if err := json.Unmarshal(value, &actual); err != nil {
							t.Fatal(err)
						}
						if actual != *want {
							t.Fatalf("%s=%s; want %+v", key, value, want)
						}
					}
					return &http.Response{StatusCode: 201, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"id":"test-tunnel"}`))}, nil
				})
				if _, err := reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(recipe)}); err != nil {
					t.Fatal(err)
				}
				if posts != 1 {
					t.Fatalf("expected one tunnel request, got %d", posts)
				}
			})
		}
	}
}

func TestCcipsSettingsAcceptNullAndEmptyLists(t *testing.T) {
	for _, raw := range []string{`{}`, `{"encAlg":null,"intAlg":null,"softLifetime":null}`, `{"encAlg":[],"intAlg":[]}`, `{"encAlg":[""],"intAlg":[""]}`} {
		var spec l2smv1.CcipsOverlaySpec
		if err := json.Unmarshal([]byte(raw), &spec); err != nil {
			t.Fatal(err)
		}
		if len(ccipsAlgorithms(spec.EncAlg)) != 0 || len(ccipsAlgorithms(spec.IntAlg)) != 0 {
			t.Fatalf("blank algorithms should select none: %s", raw)
		}
	}
}
