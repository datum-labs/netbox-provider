// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"fmt"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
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

	// addSwitch adds an active switch by a manufacturer with the given slug,
	// in rack 100 and the given location. Its type lists Ethernet1/1 and
	// Ethernet2/1; the device also has lanes Ethernet1/2 and Ethernet1/3 of
	// Ethernet1/1. One cable joins the two lanes, and one joins Ethernet1/1 to
	// Ethernet2/1.
	addSwitch := func(h *harness, slug string, location any) {
		ref := func(id int) map[string]any { return map[string]any{"id": float64(id)} }
		h.server.Add(netbox.CollectionManufacturers, map[string]any{"id": float64(52), "name": "Example Switch Vendor", "slug": slug})
		h.server.Add(netbox.CollectionDeviceTypes, map[string]any{"id": float64(505), "model": "Example 1U Breakout Switch", "slug": "example-1u-breakout",
			"manufacturer": map[string]any{"id": float64(52), "name": "Example Switch Vendor"}, "u_height": float64(1)})
		for id, name := range map[int]string{760: "Ethernet1/1", 761: "Ethernet2/1"} {
			h.server.Add(netbox.CollectionInterfaceTemplates, map[string]any{"id": float64(id), "device_type": ref(505), "name": name, "type": map[string]any{"value": "100gbase-x-qsfp28"}})
		}
		h.server.Add(netbox.CollectionDevices, map[string]any{"id": float64(1009), "name": "example-switch-b", "device_type": ref(505), "role": map[string]any{"id": float64(8), "slug": "switch"},
			"site": ref(1), "location": location, "rack": ref(100), "serial": "SYNTH-CHASSIS-0009", "status": map[string]any{"value": "active"}})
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
		addSwitch(h, "arista", map[string]any{"id": float64(10)})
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
		addSwitch(h, "example-switch-vendor", map[string]any{"id": float64(10)})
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

	// sharedSwitch writes the switch as recorded before lanes were recognized
	// through the shared physical writer, with a length on each Cable and the
	// draw of a power inlet, and returns the harness in shared mode. The vendored
	// Fleet CRD admits breakoutLane and carries every physical leaf, so the
	// Fleet schema pin is taken from it.
	// Each extra setup runs before the first pass.
	sharedSwitch := func(extra ...func(*harness)) *harness {
		h, pins, _ := ordinaryPinnedSitesFixture(1, 2)
		// Each site's read lists only its own components and cables.
		h.server.ScopeThroughDevices()
		addSwitch(h, "example-switch-vendor", nil)
		h.server.Add(netbox.CollectionPowerPorts, map[string]any{"id": float64(2200), "device": map[string]any{"id": float64(1009)}, "name": "PSU1",
			"type": map[string]any{"value": "iec-60320-c14"}, "maximum_draw": float64(90), "allocated_draw": float64(40)})
		for id, length := range map[int]string{5100: "1.500", 5101: "2.000"} {
			h.server.Set(netbox.CollectionCables, id, "length", length)
			h.server.Set(netbox.CollectionCables, id, "length_unit", map[string]any{"value": "m"})
			h.server.Set(netbox.CollectionCables, id, "color", nil)
		}
		for _, setup := range extra {
			setup(h)
		}
		var mapping netboxv1alpha1.NetBoxMapping
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: h.namespace, Name: "example"}, &mapping)).To(Succeed())
		h.r.SharedWrite = &SharedWrite{ObservePins: pins, Generation: h.source().Generation, MappingRV: mapping.ResourceVersion}
		// The first pass creates the records, the second adds the physical
		// leaves to them, and the third finds nothing to write.
		for range 3 {
			_, err := h.reconcile()
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(condition(h.source(), ConditionApplied).Reason).To(Equal(ReasonApplied), "%+v %+v", h.source().Status.Conditions, h.source().Status.Records)
		Expect(componentIDs(h.namespace)).To(ContainElements("interface-templates-760", "interface-templates-761", "interfaces-2101", "interfaces-2102", "power-ports-2200"))
		for cable, length := range map[string]string{portCable: "1.5", laneCable: "2"} {
			Expect(get(h.namespace, fleet.KindCable, cable).Object["spec"]).To(HaveKeyWithValue("length", map[string]any{"value": length, "unit": "m"}))
		}
		return h
	}
	inlet := func(namespace string) map[string]any {
		comps, _, _ := unstructured.NestedSlice(get(namespace, fleet.KindDevice, deviceName).Object, "spec", "components")
		for _, c := range comps {
			if c.(map[string]any)["id"] == "power-ports-2200" {
				return c.(map[string]any)
			}
		}
		return nil
	}
	// watchDangling records, before every apply, each Cable end on the switch
	// that names a component the switch does not have.
	watchDangling := func(h *harness) func() []string {
		var mu sync.Mutex
		var seen []string
		h.recorder.beforeApply = func(string, string) {
			mu.Lock()
			defer mu.Unlock()
			seen = append(seen, dangling(h.namespace)...)
		}
		DeferCleanup(func() { h.recorder.beforeApply = nil })
		return func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string{}, seen...)
		}
	}

	It("moves lane Cables to the port through the shared physical writer, keeping their lengths", func() {
		h := sharedSwitch()
		// The fixture holds records unrelated to the switch.
		held := h.source().Status.Plan.Unresolved + h.source().Status.Plan.Quarantined
		h.server.Set(netbox.CollectionManufacturers, 52, "slug", "arista")
		seen := watchDangling(h)
		before := len(h.recorder.Applies())
		// An interrupted move: the lane Cable's write has an unknown outcome
		// after the interim Device landed. The Device keeps the lanes, and the
		// next pass re-proves it from the interim it applied.
		failed := false
		h.recorder.applyError = func(kind, name string) error {
			if kind == fleet.KindCable && name == laneCable && !failed {
				failed = true
				return apierrors.NewServiceUnavailable("synthetic interrupted write")
			}
			return nil
		}
		DeferCleanup(func() { h.recorder.applyError = nil })
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(failed).To(BeTrue())
		Expect(condition(h.source(), ConditionApplied).Message).To(ContainSubstring("uncertain"))
		Expect(componentIDs(h.namespace)).To(ContainElements("interfaces-2101", "interfaces-2102"))
		Expect(dangling(h.namespace)).To(BeEmpty())

		for range 2 {
			_, err = h.reconcile()
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(seen()).To(BeEmpty(), "a Cable named a component its Device did not have")
		Expect(dangling(h.namespace)).To(BeEmpty())
		Expect(h.recorder.Applies()[before:]).To(ContainElement(fleet.KindDevice + "/" + deviceName))

		Expect(componentIDs(h.namespace)).To(ConsistOf("interface-templates-760", "interface-templates-761", "power-ports-2200"))
		Expect(inlet(h.namespace)).To(SatisfyAll(HaveKeyWithValue("maximumDrawW", int64(90)), HaveKeyWithValue("allocatedDrawW", int64(40))))
		l := lane(h.namespace, laneCable)
		Expect(l["a"]).To(SatisfyAll(HaveKeyWithValue("componentID", "interface-templates-760"), HaveKeyWithValue("breakoutLane", BeNumerically("==", 2))))
		Expect(l["b"]).To(SatisfyAll(HaveKeyWithValue("componentID", "interface-templates-760"), HaveKeyWithValue("breakoutLane", BeNumerically("==", 3))))
		Expect(lane(h.namespace, portCable)["a"]).To(HaveKeyWithValue("breakoutLane", BeNumerically("==", 1)))
		for cable, length := range map[string]string{portCable: "1.5", laneCable: "2"} {
			obj := get(h.namespace, fleet.KindCable, cable)
			Expect(obj.Object["spec"]).To(HaveKeyWithValue("length", map[string]any{"value": length, "unit": "m"}))
			Expect(ownsPhysicalField(obj, plan.FieldManager, "f:spec", "f:length")).To(BeTrue())
		}
		s := h.source()
		for source, kind := range map[string]string{"dcim/devices/1009": fleet.KindDevice, "dcim/cables/5100": fleet.KindCable, "dcim/cables/5101": fleet.KindCable} {
			Expect(recordFor(s, source, kind).State).NotTo(BeElementOf(netboxv1alpha1.RecordStateUnresolved, netboxv1alpha1.RecordStateQuarantined), source)
		}
		Expect(s.Status.Plan.Unresolved+s.Status.Plan.Quarantined).To(Equal(held), "%+v", s.Status.Records)
		Expect(s.Status.InterimDevices).To(BeEmpty())
		Expect(condition(s, ConditionApplied).Reason).To(Equal(ReasonApplied))

		// The next pass writes nothing and holds nothing new.
		before = len(h.recorder.Applies())
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()[before:]).To(BeEmpty())
		s = h.source()
		Expect(s.Status.Plan.Update + s.Status.Plan.Create).To(BeZero())
		Expect(s.Status.Plan.Unresolved+s.Status.Plan.Quarantined).To(Equal(held), "%+v", s.Status.Records)
	})

	It("still holds a Cable whose length another manager owns when its ends also move", func() {
		h := sharedSwitch()
		// Another manager takes the port Cable's length. Its end moves to a
		// lane of the same port, so the switch does not wait for it.
		taken := map[string]any{"value": "7", "unit": "m"}
		Expect(k8sClient.Apply(ctx, client.ApplyConfigurationFromUnstructured(fleetObject(fleet.KindCable, h.namespace, portCable, map[string]any{"length": taken})),
			client.FieldOwner("example-length-writer"), client.ForceOwnership)).To(Succeed())
		held := get(h.namespace, fleet.KindCable, portCable)
		h.server.Set(netbox.CollectionManufacturers, 52, "slug", "arista")
		seen := watchDangling(h)
		before := len(h.recorder.Applies())
		for range 2 {
			_, err := h.reconcile()
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(seen()).To(BeEmpty())
		Expect(h.recorder.Applies()[before:]).NotTo(ContainElement(fleet.KindCable + "/" + portCable))
		after := get(h.namespace, fleet.KindCable, portCable)
		Expect(after.GetResourceVersion()).To(Equal(held.GetResourceVersion()))
		Expect(after.Object["spec"]).To(HaveKeyWithValue("length", taken))
		Expect(lane(h.namespace, portCable)["a"]).NotTo(HaveKey("breakoutLane"))
		s := h.source()
		Expect(recordFor(s, "dcim/cables/5100", fleet.KindCable)).To(SatisfyAll(
			HaveField("State", netboxv1alpha1.RecordStateUnresolved), HaveField("Reason", "PhysicalProjectionUnqualified")))
		Expect(recordFor(s, "dcim/cables/5101", fleet.KindCable).State).NotTo(Equal(netboxv1alpha1.RecordStateUnresolved))
		Expect(componentIDs(h.namespace)).To(ConsistOf("interface-templates-760", "interface-templates-761", "power-ports-2200"))
		Expect(condition(s, ConditionReady).Reason).To(Equal(ReasonReviewRequired))
	})

	It("holds the switch and its Cables while a held lane Cable still names its lanes", func() {
		h := sharedSwitch()
		// Another manager takes the lane Cable's length, so that Cable is held
		// and cannot move. Dropping the lanes would leave it naming components
		// the switch no longer has.
		Expect(k8sClient.Apply(ctx, client.ApplyConfigurationFromUnstructured(fleetObject(fleet.KindCable, h.namespace, laneCable, map[string]any{"length": map[string]any{"value": "7", "unit": "m"}})),
			client.FieldOwner("example-length-writer"), client.ForceOwnership)).To(Succeed())
		h.server.Set(netbox.CollectionManufacturers, 52, "slug", "arista")
		before := len(h.recorder.Applies())
		for range 2 {
			_, err := h.reconcile()
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(h.recorder.Applies()[before:]).To(BeEmpty())
		Expect(componentIDs(h.namespace)).To(ConsistOf("interface-templates-760", "interface-templates-761", "interfaces-2101", "interfaces-2102", "power-ports-2200"))
		Expect(dangling(h.namespace)).To(BeEmpty())
		s := h.source()
		Expect(recordFor(s, "dcim/devices/1009", fleet.KindDevice)).To(SatisfyAll(
			HaveField("State", netboxv1alpha1.RecordStateUnresolved), HaveField("Reason", "PhysicalProjectionUnqualified"),
			HaveField("Message", ContainSubstring(fleet.KindCable+"/"+laneCable))))
		for _, cable := range []string{"dcim/cables/5100", "dcim/cables/5101"} {
			Expect(recordFor(s, cable, fleet.KindCable).State).To(Equal(netboxv1alpha1.RecordStateUnresolved), cable)
		}
	})
	It("holds a switch whose lane Cable cannot move because its other Device is held", func() {
		crossCable := plan.Name(plan.SourceKey{Source: testSystem, Type: plan.TypeCable, ID: "5102"}, fleet.KindCable)
		heldCable := plan.Name(plan.SourceKey{Source: testSystem, Type: plan.TypeCable, ID: "5103"}, fleet.KindCable)
		ref := func(id int) map[string]any { return map[string]any{"id": float64(id)} }
		h := sharedSwitch(func(h *harness) {
			// A second switch of the same type, V. Lane Ethernet1/4 of the
			// switch joins lane Ethernet1/2 of V; lane Ethernet1/3 of V joins
			// its Ethernet2/1.
			h.server.Add(netbox.CollectionInterfaces, map[string]any{"id": float64(2103), "device": ref(1009), "name": "Ethernet1/4", "type": map[string]any{"value": "25gbase-x-sfp28"}})
			h.server.Add(netbox.CollectionDevices, map[string]any{"id": float64(1010), "name": "example-switch-c", "device_type": ref(505), "role": map[string]any{"id": float64(8), "slug": "switch"},
				"site": ref(1), "location": nil, "rack": ref(100), "serial": "SYNTH-CHASSIS-0010", "status": map[string]any{"value": "active"}})
			for id, name := range map[int]string{2300: "Ethernet1/1", 2301: "Ethernet1/2", 2302: "Ethernet1/3", 2304: "Ethernet2/1"} {
				h.server.Add(netbox.CollectionInterfaces, map[string]any{"id": float64(id), "device": ref(1010), "name": name, "type": map[string]any{"value": "25gbase-x-sfp28"}})
			}
			for id, ends := range map[int][2]int{5102: {2103, 2301}, 5103: {2302, 2304}} {
				h.server.Add(netbox.CollectionCables, map[string]any{"id": float64(id), "type": "dac-passive", "status": map[string]any{"value": "connected"},
					"length": "1.000", "length_unit": map[string]any{"value": "m"}, "color": nil,
					"a_terminations": []any{map[string]any{"object_type": "dcim.interface", "object_id": float64(ends[0])}},
					"b_terminations": []any{map[string]any{"object_type": "dcim.interface", "object_id": float64(ends[1])}}})
			}
			mapping := &netboxv1alpha1.NetBoxMapping{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: h.namespace, Name: "example"}, mapping)).To(Succeed())
			mapping.Spec.Devices = append(mapping.Spec.Devices, netboxv1alpha1.DeviceMapping{ID: 1010, Classification: netboxv1alpha1.DeviceClassificationPhysical,
				SerialMeaning: netboxv1alpha1.SerialMeaningChassis, Placement: netboxv1alpha1.PlacementScopeRackMembership})
			Expect(k8sClient.Update(ctx, mapping)).To(Succeed())
		})
		Expect(componentIDs(h.namespace)).To(ContainElement("interfaces-2103"))
		// Another manager takes the length of V's own lane Cable, so it is
		// held; V is held because that Cable names a lane V would drop; and
		// the Cable between the two switches, which the switch waits for,
		// is blocked by V.
		Expect(k8sClient.Apply(ctx, client.ApplyConfigurationFromUnstructured(fleetObject(fleet.KindCable, h.namespace, heldCable, map[string]any{"length": map[string]any{"value": "7", "unit": "m"}})),
			client.FieldOwner("example-length-writer"), client.ForceOwnership)).To(Succeed())
		h.server.Set(netbox.CollectionManufacturers, 52, "slug", "arista")
		before := len(h.recorder.Applies())
		for range 2 {
			_, err := h.reconcile()
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(h.recorder.Applies()[before:]).To(BeEmpty(), "nothing is written for the switch, V or their Cables")
		Expect(componentIDs(h.namespace)).To(ContainElements("interfaces-2101", "interfaces-2102", "interfaces-2103"))
		s := h.source()
		Expect(recordFor(s, "dcim/devices/1009", fleet.KindDevice)).To(SatisfyAll(
			HaveField("State", netboxv1alpha1.RecordStateUnresolved), HaveField("Reason", "PhysicalProjectionUnqualified"),
			HaveField("Message", ContainSubstring(fleet.KindCable+"/"+crossCable))))
		Expect(recordFor(s, "dcim/devices/1010", fleet.KindDevice).State).To(Equal(netboxv1alpha1.RecordStateUnresolved))
		for _, cable := range []string{"dcim/cables/5100", "dcim/cables/5101", "dcim/cables/5102", "dcim/cables/5103"} {
			Expect(recordFor(s, cable, fleet.KindCable).State).To(Equal(netboxv1alpha1.RecordStateUnresolved), cable)
		}
		Expect(s.Status.InterimDevices).To(BeEmpty())
	})

	It("holds the switch when a component it adds already carries another manager's physical field", func() {
		h := sharedSwitch()
		// Another manager already records a power inlet the plan is about to
		// add, with its own draw.
		row := map[string]any{"id": "power-ports-2201", "name": "PSU2", "type": "PowerInlet", "maximumDrawW": int64(50)}
		Expect(k8sClient.Apply(ctx, client.ApplyConfigurationFromUnstructured(fleetObject(fleet.KindDevice, h.namespace, deviceName, map[string]any{"components": []any{row}})),
			client.FieldOwner("example-layout"))).To(Succeed())
		stored := get(h.namespace, fleet.KindDevice, deviceName)
		h.server.Add(netbox.CollectionPowerPorts, map[string]any{"id": float64(2201), "device": map[string]any{"id": float64(1009)}, "name": "PSU2",
			"type": map[string]any{"value": "iec-60320-c14"}, "maximum_draw": float64(100), "allocated_draw": float64(60)})
		before := len(h.recorder.Applies())
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()[before:]).NotTo(ContainElement(fleet.KindDevice + "/" + deviceName))
		after := get(h.namespace, fleet.KindDevice, deviceName)
		Expect(after.GetResourceVersion()).To(Equal(stored.GetResourceVersion()))
		Expect(after.GetManagedFields()).To(Equal(stored.GetManagedFields()))
		comps, _, _ := unstructured.NestedSlice(after.Object, "spec", "components")
		Expect(comps).To(ContainElement(Equal(row)))
		Expect(recordFor(h.source(), "dcim/devices/1009", fleet.KindDevice)).To(SatisfyAll(
			HaveField("State", netboxv1alpha1.RecordStateUnresolved), HaveField("Reason", "PhysicalProjectionUnqualified")))
	})
	// deviceUnwritten reconciles twice and checks that nothing was written
	// to the switch and that it is held for physical reasons.
	deviceUnwritten := func(h *harness, device, source string) {
		before := len(h.recorder.Applies())
		for range 2 {
			_, err := h.reconcile()
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(h.recorder.Applies()[before:]).NotTo(ContainElement(fleet.KindDevice+"/"+device), "%+v", h.source().Status.Records)
		Expect(recordFor(h.source(), source, fleet.KindDevice)).To(SatisfyAll(
			HaveField("State", netboxv1alpha1.RecordStateUnresolved), HaveField("Reason", "PhysicalProjectionUnqualified")))
	}

	It("holds the switch instead of dropping a component another manager has a field on", func() {
		h := sharedSwitch()
		// Another manager takes the inlet's allocated draw, and the inlet is
		// then deleted in NetBox. Dropping the row would leave it with only
		// that field, and Fleet requires a component's name and type.
		Expect(k8sClient.Apply(ctx, client.ApplyConfigurationFromUnstructured(fleetObject(fleet.KindDevice, h.namespace, deviceName, map[string]any{"components": []any{
			map[string]any{"id": "power-ports-2200", "allocatedDrawW": int64(40)},
		}})), client.FieldOwner("example-power-writer"), client.ForceOwnership)).To(Succeed())
		h.server.Remove(netbox.CollectionPowerPorts, 2200)
		stored := get(h.namespace, fleet.KindDevice, deviceName)
		deviceUnwritten(h, deviceName, "dcim/devices/1009")
		after := get(h.namespace, fleet.KindDevice, deviceName)
		Expect(after.GetResourceVersion()).To(Equal(stored.GetResourceVersion()))
		Expect(after.GetManagedFields()).To(Equal(stored.GetManagedFields()))
		Expect(inlet(h.namespace)).To(HaveKeyWithValue("allocatedDrawW", int64(40)))
		Expect(ownsPhysicalField(after, "example-power-writer", "f:spec", "f:components", `k:{"id":"power-ports-2200"}`, "f:allocatedDrawW")).To(BeTrue())
	})

	It("holds the lane move when another manager has a field on a lane component", func() {
		h := sharedSwitch()
		Expect(k8sClient.Apply(ctx, client.ApplyConfigurationFromUnstructured(fleetObject(fleet.KindDevice, h.namespace, deviceName, map[string]any{"components": []any{
			map[string]any{"id": "interfaces-2101", "assetTag": "EXAMPLE-TAG"},
		}})), client.FieldOwner("example-layout"))).To(Succeed())
		h.server.Set(netbox.CollectionManufacturers, 52, "slug", "arista")
		before := len(h.recorder.Applies())
		deviceUnwritten(h, deviceName, "dcim/devices/1009")
		Expect(h.recorder.Applies()[before:]).To(BeEmpty())
		Expect(componentIDs(h.namespace)).To(ContainElements("interfaces-2101", "interfaces-2102"))
		Expect(dangling(h.namespace)).To(BeEmpty())
	})

	It("holds a Device whose interim would exceed Fleet's component limit", func() {
		const ports = 130
		big := plan.Name(plan.SourceKey{Source: testSystem, Type: plan.TypeDevice, ID: "1011"}, fleet.KindDevice)
		ref := func(id int) map[string]any { return map[string]any{"id": float64(id)} }
		h := sharedSwitch(func(h *harness) {
			// A device whose type lists every one of its ports. The templates
			// are renamed first, so the ports are recorded with instance IDs,
			// as an earlier version did. Pairs of ports are cabled together.
			h.server.Add(netbox.CollectionDeviceTypes, map[string]any{"id": float64(506), "model": "Example Dense Switch", "slug": "example-dense",
				"manufacturer": map[string]any{"id": float64(52), "name": "Example Switch Vendor"}, "u_height": float64(1)})
			h.server.Add(netbox.CollectionDevices, map[string]any{"id": float64(1011), "name": "example-switch-d", "device_type": ref(506), "role": map[string]any{"id": float64(8), "slug": "switch"},
				"site": ref(1), "location": nil, "rack": ref(100), "serial": "SYNTH-CHASSIS-0011", "status": map[string]any{"value": "active"}})
			for i := range ports {
				h.server.Add(netbox.CollectionInterfaceTemplates, map[string]any{"id": float64(8000 + i), "device_type": ref(506), "name": fmt.Sprintf("port%d (renamed)", i), "type": map[string]any{"value": "25gbase-x-sfp28"}})
				h.server.Add(netbox.CollectionInterfaces, map[string]any{"id": float64(9000 + i), "device": ref(1011), "name": fmt.Sprintf("port%d", i), "type": map[string]any{"value": "25gbase-x-sfp28"}})
			}
			for i := 0; i < ports; i += 2 {
				h.server.Add(netbox.CollectionCables, map[string]any{"id": float64(7000 + i), "type": "dac-passive", "status": map[string]any{"value": "connected"},
					"length": nil, "length_unit": nil, "color": nil,
					"a_terminations": []any{map[string]any{"object_type": "dcim.interface", "object_id": float64(9000 + i)}},
					"b_terminations": []any{map[string]any{"object_type": "dcim.interface", "object_id": float64(9001 + i)}}})
			}
			mapping := &netboxv1alpha1.NetBoxMapping{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: h.namespace, Name: "example"}, mapping)).To(Succeed())
			mapping.Spec.Devices = append(mapping.Spec.Devices, netboxv1alpha1.DeviceMapping{ID: 1011, Classification: netboxv1alpha1.DeviceClassificationPhysical,
				SerialMeaning: netboxv1alpha1.SerialMeaningChassis, Placement: netboxv1alpha1.PlacementScopeRackMembership})
			Expect(k8sClient.Update(ctx, mapping)).To(Succeed())
		})
		comps, _, _ := unstructured.NestedSlice(get(h.namespace, fleet.KindDevice, big).Object, "spec", "components")
		Expect(comps).To(HaveLen(ports))
		Expect(comps[0]).To(HaveKeyWithValue("id", "interfaces-9000"))
		// Restoring the template names moves every port to its template ID.
		// Keeping the cabled instance IDs until their Cables move would need
		// twice as many components as Fleet allows.
		for i := range ports {
			h.server.Set(netbox.CollectionInterfaceTemplates, 8000+i, "name", fmt.Sprintf("port%d", i))
		}
		before := len(h.recorder.Applies())
		deviceUnwritten(h, big, "dcim/devices/1011")
		for _, key := range h.recorder.Applies()[before:] {
			Expect(key).NotTo(HavePrefix(fleet.KindCable+"/"), "a Cable of the held Device was written")
		}
		Expect(recordFor(h.source(), "dcim/devices/1011", fleet.KindDevice).Message).To(ContainSubstring("component limit"))
		after, _, _ := unstructured.NestedSlice(get(h.namespace, fleet.KindDevice, big).Object, "spec", "components")
		Expect(after).To(Equal(comps))
	})
})
