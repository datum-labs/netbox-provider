// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"encoding/json"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netboxv1alpha1 "go.miloapis.com/netbox-provider/api/v1alpha1"
	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/plan"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("display name annotation", func() {
	rackName := testName(fleet.KindRack, plan.SourceKey{Source: testSystem, Type: plan.TypeRack, ID: "100"})

	ownsDisplayName := func(obj *unstructured.Unstructured, manager string) bool {
		for _, entry := range obj.GetManagedFields() {
			if entry.Manager != manager || entry.Subresource != "" {
				continue
			}
			var tree map[string]any
			Expect(json.Unmarshal(entry.FieldsV1.GetRawBytes(), &tree)).To(Succeed())
			if _, found, _ := unstructured.NestedFieldNoCopy(tree, "f:metadata", "f:annotations", "f:"+plan.AnnotationDisplayName); found {
				return true
			}
		}
		return false
	}
	later := func(h *harness, d time.Duration) *netboxv1alpha1.NetBoxSource {
		h.r.Now = func() time.Time { return testNow.Add(d) }
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		return h.source()
	}
	rack := func(h *harness) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(fleet.GVK(fleet.KindRack))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: h.namespace, Name: rackName}, obj)).To(Succeed())
		return obj
	}

	It("stamps every written record with its NetBox name, applied by netbox-provider", func() {
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		later(h, 0)
		total := 0
		for _, kind := range fleet.WriteKinds {
			for _, obj := range h.list(kind) {
				total++
				if kind == fleet.KindDevice {
					// Fleet names a Device only by its ID.
					Expect(obj.GetAnnotations()).NotTo(HaveKey(plan.AnnotationDisplayName), obj.GetName())
					Expect(obj.Object["spec"]).NotTo(HaveKey("displayName"), obj.GetName())
					continue
				}
				Expect(obj.GetAnnotations()).To(HaveKeyWithValue(plan.AnnotationDisplayName, Not(BeEmpty())), obj.GetName())
				Expect(ownsDisplayName(&obj, plan.FieldManager)).To(BeTrue(), obj.GetName())
			}
		}
		Expect(total).To(Equal(19))
		Expect(rack(h).GetAnnotations()).To(HaveKeyWithValue(plan.AnnotationDisplayName, "Example Rack 01"))
	})

	It("adds the display name to records written without it, as one update each", func() {
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		seeded, devices := 0, 0
		candidates := fixturePlan(h).Candidates
		for _, kind := range fleet.WriteKinds {
			for _, c := range candidates {
				if c.Kind != kind || c.Action != plan.ActionCreate {
					continue
				}
				if kind == fleet.KindDevice {
					devices++
				}
				obj := c.Object.DeepCopy()
				annotations := obj.GetAnnotations()
				delete(annotations, plan.AnnotationDisplayName)
				obj.SetAnnotations(annotations)
				annotations[plan.AnnotationAppliedDigest] = plan.AppliedDigest(obj)
				obj.SetAnnotations(annotations)
				Expect(k8sClient.Apply(ctx, client.ApplyConfigurationFromUnstructured(obj), client.FieldOwner(plan.FieldManager))).To(Succeed())
				seeded++
			}
		}
		Expect(seeded).To(Equal(19))

		s := later(h, time.Hour)
		Expect(s.Status.Plan.Created).To(BeZero())
		Expect(s.Status.Plan.Updated).To(Equal(int32(seeded-devices)), "a Device has no display name to gain")
		Expect(s.Status.Plan.Quarantined).To(BeZero())
		for _, kind := range fleet.WriteKinds {
			for _, obj := range h.list(kind) {
				Expect(ownsDisplayName(&obj, plan.FieldManager)).To(Equal(kind != fleet.KindDevice), obj.GetName())
			}
		}
		Expect(later(h, 2*time.Hour).Status.Plan.Unchanged).To(Equal(int32(seeded)))
	})

	It("leaves a display name another manager set, without a conflict", func() {
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		later(h, 0)
		patch := []byte(`{"metadata":{"annotations":{"` + plan.AnnotationDisplayName + `":"Operator chosen"}}}`)
		Expect(k8sClient.Patch(ctx, rack(h), client.RawPatch(types.MergePatchType, patch), client.FieldOwner("example-operator"))).To(Succeed())

		s := later(h, time.Hour)
		Expect(recordFor(s, "dcim/racks/100", fleet.KindRack).State).To(Equal(netboxv1alpha1.RecordStateUpdated))
		Expect(s.Status.Plan.Quarantined).To(BeZero())
		r := rack(h)
		Expect(r.GetAnnotations()).To(HaveKeyWithValue(plan.AnnotationDisplayName, "Operator chosen"))
		Expect(ownsDisplayName(r, plan.FieldManager)).To(BeFalse())
		Expect(ownsDisplayName(r, "example-operator")).To(BeTrue())

		Expect(later(h, 2*time.Hour).Status.Plan.Unchanged).To(Equal(int32(19)))
	})

	It("removes the display name it applied to a Device before Devices lost theirs, and keeps a Rack's", func() {
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		deviceName := testName(fleet.KindDevice, plan.SourceKey{Source: testSystem, Type: plan.TypeDevice, ID: "1000"})
		for _, kind := range fleet.WriteKinds {
			for _, c := range fixturePlan(h).Candidates {
				if c.Kind != kind || c.Action != plan.ActionCreate || kind == fleet.KindCable {
					continue
				}
				obj := c.Object.DeepCopy()
				if kind == fleet.KindDevice {
					// What an earlier version of this controller applied.
					annotations := obj.GetAnnotations()
					annotations[plan.AnnotationDisplayName] = "example-server-a"
					obj.SetAnnotations(annotations)
					Expect(unstructured.SetNestedField(obj.Object, "example-server-a", "spec", "displayName")).To(Succeed())
					annotations[plan.AnnotationAppliedDigest] = plan.AppliedDigest(obj)
					obj.SetAnnotations(annotations)
				}
				Expect(k8sClient.Apply(ctx, client.ApplyConfigurationFromUnstructured(obj), client.FieldOwner(plan.FieldManager))).To(Succeed())
			}
		}

		s := later(h, time.Hour)
		Expect(recordFor(s, "dcim/devices/1000", fleet.KindDevice).State).To(Equal(netboxv1alpha1.RecordStateUpdated))
		Expect(recordFor(s, "dcim/racks/100", fleet.KindRack).State).To(Equal(netboxv1alpha1.RecordStateUnchanged))
		Expect(s.Status.Plan.Quarantined).To(BeZero())
		device := &unstructured.Unstructured{}
		device.SetGroupVersionKind(fleet.GVK(fleet.KindDevice))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: h.namespace, Name: deviceName}, device)).To(Succeed())
		Expect(device.GetAnnotations()).NotTo(HaveKey(plan.AnnotationDisplayName))
		Expect(device.Object["spec"]).NotTo(HaveKey("displayName"))
		Expect(rack(h).GetAnnotations()).To(HaveKeyWithValue(plan.AnnotationDisplayName, "Example Rack 01"))
		claim := &unstructured.Unstructured{}
		claim.SetGroupVersionKind(fleet.GVK(fleet.KindDeviceClaim))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: h.namespace, Name: h.named(fleet.KindDeviceClaim, plan.SourceKey{Source: testSystem, Type: plan.TypeDevice, ID: "1000"})}, claim)).To(Succeed())
		Expect(claim.GetAnnotations()).To(HaveKeyWithValue(plan.AnnotationDisplayName, "example-server-a"), "the claim keeps the NetBox name")

		Expect(later(h, 2*time.Hour).Status.Plan.Unchanged).To(Equal(int32(19)))
	})
})
