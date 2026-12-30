// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netboxv1alpha1 "go.miloapis.com/netbox-provider/api/v1alpha1"
	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/netbox"
	"go.miloapis.com/netbox-provider/internal/plan"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Host addresses", func() {
	// The vendored Fleet CRD has no Device.spec.addresses. Applying them
	// would have Fleet prune them, and the Device would differ from its plan
	// on every pass, so none are written until Fleet serves the field.
	It("are not written to a Fleet that does not serve them, and nothing churns", func() {
		h := newHarness()
		h.server.Set(netbox.CollectionDevices, 1000, "primary_ip4", map[string]any{"id": float64(9200), "address": "203.0.113.10/24"})
		h.server.Add(netbox.CollectionIPAddresses, map[string]any{
			"id": float64(9200), "address": "203.0.113.10/24", "status": map[string]any{"value": "active"},
			"assigned_object_type": netbox.ObjectTypeInterface, "assigned_object_id": float64(2002),
		})
		h.withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		served, err := servedClaimSchema().CheckWriteSchema(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(served).To(BeFalse(), "the vendored Fleet CRD has no Device.spec.addresses")

		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		applies := len(h.recorder.Applies())
		Expect(applies).To(BeNumerically(">", 0))
		device := &unstructured.Unstructured{}
		device.SetGroupVersionKind(fleet.GVK(fleet.KindDevice))
		name := h.named(fleet.KindDevice, plan.SourceKey{Source: testSystem, Type: plan.TypeDevice, ID: "1000"})
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: h.namespace, Name: name}, device)).To(Succeed())
		Expect(device.Object["spec"]).NotTo(HaveKey("addresses"))
		Expect(h.source().Status.LastObservation.Counts).To(HaveKeyWithValue(netbox.CollectionIPAddresses, int32(4)), "the server's host address is read")

		h.r.Now = func() time.Time { return testNow.Add(time.Hour) }
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()).To(HaveLen(applies), "nothing is re-applied")
		Expect(condition(h.source(), ConditionApplied)).To(SatisfyAll(HaveField("Status", metav1.ConditionTrue), HaveField("Message", "no records to write")))
	})
})
