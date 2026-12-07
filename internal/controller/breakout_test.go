// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netboxv1alpha1 "go.miloapis.com/netbox-provider/api/v1alpha1"
	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/netbox"
	"go.miloapis.com/netbox-provider/internal/plan"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("breakout lanes", func() {
	deviceName := plan.Name(plan.SourceKey{Source: testSystem, Type: plan.TypeDevice, ID: "1009"}, fleet.KindDevice)
	portCable := plan.Name(plan.SourceKey{Source: testSystem, Type: plan.TypeCable, ID: "5100"}, fleet.KindCable)
	laneCable := plan.Name(plan.SourceKey{Source: testSystem, Type: plan.TypeCable, ID: "5101"}, fleet.KindCable)

	get := func(namespace, kind, name string) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(fleet.GVK(kind))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, obj)).To(Succeed())
		return obj
	}
	componentIDs := func(namespace string) []string {
		comps, _, _ := unstructured.NestedSlice(get(namespace, fleet.KindDevice, deviceName).Object, "spec", "components")
		var out []string
		for _, c := range comps {
			out = append(out, c.(map[string]any)["id"].(string))
		}
		return out
	}
	lane := func(namespace, cable string) map[string]any {
		lanes, _, _ := unstructured.NestedSlice(get(namespace, fleet.KindCable, cable).Object, "spec", "lanes")
		Expect(lanes).To(HaveLen(1))
		return lanes[0].(map[string]any)
	}
	// dangling returns each Cable end on the switch that names a component it
	// does not have.
	dangling := func(namespace string) []string {
		have := map[string]bool{}
		for _, id := range componentIDs(namespace) {
			have[id] = true
		}
		var out []string
		for _, cable := range []string{portCable, laneCable} {
			for _, side := range []string{"a", "b"} {
				if id := lane(namespace, cable)[side].(map[string]any)["componentID"].(string); !have[id] {
					out = append(out, cable+" -> "+id)
				}
			}
		}
		return out
	}

	// addSwitch adds a switch by a manufacturer with the given slug. Its type
	// lists Ethernet1/1 and Ethernet2/1; the device also has lanes Ethernet1/2
	// and Ethernet1/3 of Ethernet1/1. One cable joins the two lanes, and one
	// joins Ethernet1/1 to Ethernet2/1.
	addSwitch := func(h *harness, slug string) {
		ref := func(id int) map[string]any { return map[string]any{"id": float64(id)} }
		h.server.Add(netbox.CollectionManufacturers, map[string]any{"id": float64(52), "name": "Example Switch Vendor", "slug": slug})
		h.server.Add(netbox.CollectionDeviceTypes, map[string]any{"id": float64(505), "model": "Example 1U Breakout Switch", "slug": "example-1u-breakout",
			"manufacturer": map[string]any{"id": float64(52), "name": "Example Switch Vendor"}, "u_height": float64(1)})
		for id, name := range map[int]string{760: "Ethernet1/1", 761: "Ethernet2/1"} {
			h.server.Add(netbox.CollectionInterfaceTemplates, map[string]any{"id": float64(id), "device_type": ref(505), "name": name, "type": map[string]any{"value": "100gbase-x-qsfp28"}})
		}
		h.server.Add(netbox.CollectionDevices, map[string]any{"id": float64(1009), "name": "example-switch-b", "device_type": ref(505), "role": map[string]any{"id": float64(8), "slug": "switch"},
			"site": ref(1), "location": ref(10), "rack": ref(100), "serial": "SYNTH-CHASSIS-0009"})
		for id, name := range map[int]string{2100: "Ethernet1/1", 2101: "Ethernet1/2", 2102: "Ethernet1/3", 2104: "Ethernet2/1"} {
			h.server.Add(netbox.CollectionInterfaces, map[string]any{"id": float64(id), "device": ref(1009), "name": name, "type": map[string]any{"value": "25gbase-x-sfp28"}})
		}
		for id, ends := range map[int][2]int{5100: {2100, 2104}, 5101: {2101, 2102}} {
			h.server.Add(netbox.CollectionCables, map[string]any{"id": float64(id), "type": "dac-passive", "status": map[string]any{"value": "connected"},
				"a_terminations": []any{map[string]any{"object_type": "dcim.interface", "object_id": float64(ends[0])}},
				"b_terminations": []any{map[string]any{"object_type": "dcim.interface", "object_id": float64(ends[1])}}})
		}
		mapping := &netboxv1alpha1.NetBoxMapping{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: h.namespace, Name: "example"}, mapping)).To(Succeed())
		mapping.Spec.Devices = append(mapping.Spec.Devices, netboxv1alpha1.DeviceMapping{ID: 1009, Classification: netboxv1alpha1.DeviceClassificationPhysical,
			SerialMeaning: netboxv1alpha1.SerialMeaningChassis, Placement: netboxv1alpha1.PlacementScopeRackMembership})
		Expect(k8sClient.Update(ctx, mapping)).To(Succeed())
	}

	It("records the switch's ports only, and its Cables on the port with their lanes, which Fleet admits", func() {
		h := newHarness()
		addSwitch(h, "arista")
		h.withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(componentIDs(h.namespace)).To(Equal([]string{"interface-templates-760", "interface-templates-761"}))
		a := lane(h.namespace, laneCable)
		Expect(a["a"]).To(HaveKeyWithValue("breakoutLane", BeNumerically("==", 2)))
		Expect(a["b"]).To(HaveKeyWithValue("breakoutLane", BeNumerically("==", 3)))
		Expect(a["a"]).To(HaveKeyWithValue("componentID", "interface-templates-760"))
		Expect(a["b"]).To(HaveKeyWithValue("componentID", "interface-templates-760"))
		p := lane(h.namespace, portCable)
		Expect(p["a"]).To(HaveKeyWithValue("breakoutLane", BeNumerically("==", 1)))
		Expect(p["b"]).NotTo(HaveKey("breakoutLane"))
		Expect(p["b"]).To(HaveKeyWithValue("componentID", "interface-templates-761"))
		Expect(recordFor(h.source(), "dcim/cables/5101", "Cable").State).To(Equal(netboxv1alpha1.RecordStateCreated))
	})

	It("drops lane components already recorded and moves their Cables to the port on the next reconcile", func() {
		h := newHarness()
		// Before lanes were recognized, every interface was a component: a
		// manufacturer without a lane rule reproduces those records.
		addSwitch(h, "example-switch-vendor")
		h.withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(componentIDs(h.namespace)).To(ConsistOf("interface-templates-760", "interface-templates-761", "interfaces-2101", "interfaces-2102"))
		Expect(lane(h.namespace, laneCable)["a"]).To(HaveKeyWithValue("componentID", "interfaces-2101"))
		Expect(lane(h.namespace, laneCable)["a"]).NotTo(HaveKey("breakoutLane"))

		h.server.Set(netbox.CollectionManufacturers, 52, "slug", "arista")
		var mu sync.Mutex
		var seen []string
		h.recorder.beforeApply = func(string, string) {
			mu.Lock()
			defer mu.Unlock()
			seen = append(seen, dangling(h.namespace)...)
		}
		DeferCleanup(func() { h.recorder.beforeApply = nil })
		before := len(h.recorder.Applies())
		h.r.Now = func() time.Time { return testNow.Add(time.Hour) }
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		mu.Lock()
		Expect(seen).To(BeEmpty(), "a Cable named a component its Device did not have")
		mu.Unlock()
		Expect(dangling(h.namespace)).To(BeEmpty())

		// The Device is applied as its interim and then as planned; each
		// Cable once. Nothing else is written.
		writes := map[string]int{}
		for _, key := range h.recorder.Applies()[before:] {
			writes[key]++
		}
		Expect(writes).To(Equal(map[string]int{fleet.KindDevice + "/" + deviceName: 2, fleet.KindCable + "/" + portCable: 1, fleet.KindCable + "/" + laneCable: 1}))
		// Server-side apply removed the lane components this controller
		// owned; nothing is left of them.
		Expect(componentIDs(h.namespace)).To(Equal([]string{"interface-templates-760", "interface-templates-761"}))
		l := lane(h.namespace, laneCable)
		Expect(l["a"]).To(SatisfyAll(HaveKeyWithValue("componentID", "interface-templates-760"), HaveKeyWithValue("breakoutLane", BeNumerically("==", 2))))
		Expect(l["b"]).To(SatisfyAll(HaveKeyWithValue("componentID", "interface-templates-760"), HaveKeyWithValue("breakoutLane", BeNumerically("==", 3))))
		Expect(lane(h.namespace, portCable)["a"]).To(HaveKeyWithValue("breakoutLane", BeNumerically("==", 1)))
		s := h.source()
		Expect(recordFor(s, "dcim/devices/1009", "Device").State).To(Equal(netboxv1alpha1.RecordStateUpdated))
		Expect(s.Status.InterimDevices).To(BeEmpty())

		// The next reconcile writes nothing.
		before = len(h.recorder.Applies())
		h.r.Now = func() time.Time { return testNow.Add(2 * time.Hour) }
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()[before:]).To(BeEmpty())
		Expect(h.source().Status.Plan.Update).To(BeZero())
	})
})
