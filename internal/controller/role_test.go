// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netboxv1alpha1 "go.miloapis.com/netbox-provider/api/v1alpha1"
	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/plan"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Device functions and DeviceType classes", func() {
	// fieldOf is the stored record's spec.<field>, "<unset>" when absent.
	fieldOf := func(h *harness, kind, typ, id, field string) string {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(fleet.GVK(kind))
		name := plan.Name(plan.SourceKey{Source: testSystem, Type: typ, ID: id}, kind)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: h.namespace, Name: name}, obj)).To(Succeed())
		value, found, _ := unstructured.NestedString(obj.Object, "spec", field)
		if !found {
			return "<unset>"
		}
		return value
	}
	withRoles := func(h *harness, roles []netboxv1alpha1.RoleMapping) {
		mapping := &netboxv1alpha1.NetBoxMapping{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(fixtureMapping(h.namespace)), mapping)).To(Succeed())
		mapping.Spec.Roles = roles
		Expect(k8sClient.Update(ctx, mapping)).To(Succeed())
	}

	It("writes Device functions and agreed DeviceType classes, and counts the rest", func() {
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		withRoles(h, []netboxv1alpha1.RoleMapping{
			{RoleSlugs: []string{"server"}, Role: netboxv1alpha1.FleetDeviceRoleServer},
			{RoleSlugs: []string{"switch"}, Role: netboxv1alpha1.FleetDeviceRoleNetwork},
		})
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())

		Expect(fieldOf(h, fleet.KindDevice, plan.TypeDevice, "1000", "function")).To(Equal("server"), "Fleet admits and keeps the function")
		Expect(fieldOf(h, fleet.KindDevice, plan.TypeDevice, "1007", "function")).To(Equal("network"))
		Expect(fieldOf(h, fleet.KindDevice, plan.TypeDevice, "1008", "function")).To(Equal("<unset>"), "a NetBox role the mapping does not list is never guessed")
		Expect(fieldOf(h, fleet.KindDeviceType, plan.TypeDeviceType, "500", "class")).To(Equal("server"), "Fleet admits and keeps the class")
		Expect(fieldOf(h, fleet.KindDeviceType, plan.TypeDeviceType, "503", "class")).To(Equal("network"))
		Expect(fieldOf(h, fleet.KindDeviceType, plan.TypeDeviceType, "504", "class")).To(Equal("<unset>"))
		status := h.source().Status
		Expect(status.UnmappedRoles).To(Equal([]netboxv1alpha1.UnmappedRole{{RoleSlug: "pdu", Devices: 1}}))
		Expect(status.ClassConflicts).To(BeEmpty())
		Expect(status.ClassConflictCount).To(BeZero())
	})

	It("writes no function or class and counts nothing without role rules", func() {
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(fieldOf(h, fleet.KindDeviceType, plan.TypeDeviceType, "500", "class")).To(Equal("<unset>"))
		Expect(fieldOf(h, fleet.KindDevice, plan.TypeDevice, "1000", "function")).To(Equal("<unset>"))
		Expect(h.source().Status.UnmappedRoles).To(BeEmpty())
		Expect(h.source().Status.ClassConflicts).To(BeEmpty())
	})
})

var _ = Describe("class conflict status", func() {
	It("lists conflicts by DeviceType name, bounded, with the full count", func() {
		conflicts := map[string][]string{}
		for i := 0; i < maxUnmappedRoles+2; i++ {
			conflicts[string(rune('a'+i%26))+string(rune('a'+i/26))] = []string{"network", "server"}
		}
		out, n := classConflicts(conflicts)
		Expect(out).To(HaveLen(maxUnmappedRoles))
		Expect(n).To(BeEquivalentTo(maxUnmappedRoles + 2))
		for i := 1; i < len(out); i++ {
			Expect(out[i-1].DeviceType < out[i].DeviceType).To(BeTrue())
		}
	})
})
