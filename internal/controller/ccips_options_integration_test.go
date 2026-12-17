package controller

import (
	"context"
	"fmt"

	l2smv1 "github.com/Networks-it-uc3m/L2S-M/api/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

var _ = Describe("CCIPS optional policy fields", func() {
	It("accepts omitted, blank and configured settings in both CRDs", func() {
		ctx := context.Background()
		for _, kind := range []string{"CcipsOverlay", "CcipsInterOverlay"} {
			for index, settings := range []map[string]interface{}{
				{},
				{"encAlg": nil, "intAlg": nil, "softLifetime": nil, "hardLifetime": nil},
				{"encAlg": []interface{}{}, "intAlg": []interface{}{}},
				{"encAlg": []interface{}{""}, "intAlg": []interface{}{" "}},
				{"encAlg": []interface{}{"aes-cbc"}, "intAlg": []interface{}{"sha2-256"}, "softLifetime": map[string]interface{}{"nTime": int64(1234)}, "hardLifetime": map[string]interface{}{"nTime": int64(5678)}},
				{"softLifetime": map[string]interface{}{"nTime": int64(0)}},
				{"hardLifetime": map[string]interface{}{"nTime": int64(9000)}},
			} {
				spec := map[string]interface{}{"controllerIp": "192.0.2.10", "tunnels": []interface{}{}}
				if kind == "CcipsOverlay" {
					spec["nodes"] = []interface{}{}
				} else {
					spec["cluster"] = []interface{}{}
				}
				for key, value := range settings {
					spec[key] = value
				}
				obj := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": l2smv1.GroupVersion.String(), "kind": kind, "metadata": map[string]interface{}{"generateName": fmt.Sprintf("ccips-policy-%d-", index), "namespace": "default"}, "spec": spec}}
				Expect(k8sClient.Create(ctx, obj)).To(Succeed(), "%s case %d", kind, index)
				DeferCleanup(func() { Expect(k8sClient.Delete(ctx, obj)).To(Succeed()) })
				if index == 0 {
					for _, key := range []string{"encAlg", "intAlg"} {
						value, found, err := unstructured.NestedSlice(obj.Object, "spec", key)
						Expect(err).NotTo(HaveOccurred())
						Expect(found).To(BeTrue())
						Expect(value).To(BeEmpty())
					}
				}
				for key, fallback := range map[string]int64{"softLifetime": 1500, "hardLifetime": 3000} {
					actual, found, err := unstructured.NestedInt64(obj.Object, "spec", key, "nTime")
					Expect(err).NotTo(HaveOccurred())
					Expect(found).To(BeTrue())
					want := fallback
					if explicit, ok := settings[key].(map[string]interface{}); ok {
						want = explicit["nTime"].(int64)
					}
					Expect(actual).To(Equal(want), "%s case %d %s", kind, index, key)
				}
			}
			invalid := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": l2smv1.GroupVersion.String(), "kind": kind, "metadata": map[string]interface{}{"generateName": "ccips-invalid-", "namespace": "default"}, "spec": map[string]interface{}{"nodes": []interface{}{}, "cluster": []interface{}{}, "tunnels": []interface{}{}, "softLifetime": map[string]interface{}{"nTime": int64(-1)}}}}
			Expect(apierrors.IsInvalid(k8sClient.Create(ctx, invalid))).To(BeTrue(), "negative lifetime must be rejected")
		}
	})
})
