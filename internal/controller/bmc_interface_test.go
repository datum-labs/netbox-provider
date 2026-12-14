// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netboxv1alpha1 "go.miloapis.com/netbox-provider/api/v1alpha1"
	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/netbox"
	"go.miloapis.com/netbox-provider/internal/plan"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("BMC interface addresses", func() {
	deviceName := plan.Name(plan.SourceKey{Source: testSystem, Type: plan.TypeDevice, ID: "1000"}, fleet.KindDevice)
	endpoint := func(h *harness) string {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(fleet.GVK(fleet.KindDevice))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: h.namespace, Name: deviceName}, obj)).To(Succeed())
		value, _, _ := unstructured.NestedString(obj.Object, "spec", "bmc", "endpoint")
		return value
	}

	It("writes the address on the interface the mapping names, and the out-of-band IP without one", func() {
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		h.server.Add(netbox.CollectionInterfaces, map[string]any{
			"id": float64(2090), "device": map[string]any{"id": float64(1000)}, "name": "bmc0", "type": map[string]any{"value": "1000base-t"},
		})
		h.server.Add(netbox.CollectionIPAddresses, map[string]any{
			"id": float64(9100), "address": "192.0.2.50/24", "assigned_object_type": netbox.ObjectTypeInterface, "assigned_object_id": float64(2090),
		})

		// The mapping names no BMC interface yet.
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(endpoint(h)).To(Equal("https://192.0.2.10:443"))

		var mapping netboxv1alpha1.NetBoxMapping
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: h.namespace, Name: "example"}, &mapping)).To(Succeed())
		mapping.Spec.BMC.InterfaceNames = []string{"bmc0"}
		mapping.Spec.Revision = "example-reviewed-2"
		Expect(k8sClient.Update(ctx, &mapping)).To(Succeed())
		h.r.Now = func() time.Time { return testNow.Add(time.Hour) }
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(endpoint(h)).To(Equal("https://192.0.2.50:443"))

		// The address leaves the interface: the out-of-band IP is used again.
		h.server.Remove(netbox.CollectionIPAddresses, 9100)
		h.r.Now = func() time.Time { return testNow.Add(2 * time.Hour) }
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(endpoint(h)).To(Equal("https://192.0.2.10:443"))
	})

	It("never writes a deprecated out-of-band IP, and leaves the endpoint it wrote", func() {
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		h.server.Set(netbox.CollectionIPAddresses, 9000, "status", map[string]any{"value": "deprecated", "label": "Deprecated"})
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(endpoint(h)).To(BeEmpty())

		h.server.Set(netbox.CollectionIPAddresses, 9000, "status", map[string]any{"value": "active", "label": "Active"})
		h.r.Now = func() time.Time { return testNow.Add(time.Hour) }
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(endpoint(h)).To(Equal("https://192.0.2.10:443"))

		h.server.Set(netbox.CollectionIPAddresses, 9000, "status", map[string]any{"value": "deprecated", "label": "Deprecated"})
		h.r.Now = func() time.Time { return testNow.Add(2 * time.Hour) }
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(endpoint(h)).To(Equal("https://192.0.2.10:443"))
	})
})
