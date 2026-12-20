// SPDX-License-Identifier: AGPL-3.0-only

package plan_test

import (
	"maps"
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	netboxv1alpha1 "go.miloapis.com/netbox-provider/api/v1alpha1"
	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/netbox"
	"go.miloapis.com/netbox-provider/internal/plan"
)

// breakoutInput adds a switch whose QSFP port Ethernet1/1 is broken out into
// lanes Ethernet1/2 to Ethernet1/4, by a manufacturer with the given NetBox
// slug. Its device type lists Ethernet1/1, 2/1, 3/1, 6/1, 6/2, Management1
// and a LAG. The device also has an uncabled lane Ethernet3/2, two extra
// physical ports the type does not list (Ethernet5/2, whose Ethernet5/1 is not
// listed either, and Ethernet7), and the LAG.
func breakoutInput(t *testing.T, slug string) plan.Input {
	t.Helper()
	in := input(t)
	s := in.Snapshot
	s.Manufacturers = append(s.Manufacturers, netbox.Manufacturer{ID: 52, Name: "Example Switch Vendor", Slug: slug})
	s.DeviceTypes = append(s.DeviceTypes, netbox.DeviceType{ID: 505, Model: "Example 1U Breakout Switch", Slug: "example-1u-breakout", Manufacturer: &netbox.NamedRef{ID: 52, Name: "Example Switch Vendor"}, UHeight: ptr(netbox.Decimal(1))})
	for id, name := range map[int64]string{760: "Ethernet1/1", 761: "Ethernet2/1", 762: "Ethernet3/1", 763: "Ethernet6/1", 764: "Ethernet6/2", 765: "Management1"} {
		addTemplate(in, netbox.CollectionInterfaceTemplates, netbox.ComponentTemplate{ID: id, DeviceType: &netbox.Ref{ID: 505}, Name: name, Type: &netbox.Choice{Value: "100gbase-x-qsfp28"}})
	}
	addTemplate(in, netbox.CollectionInterfaceTemplates, netbox.ComponentTemplate{ID: 766, DeviceType: &netbox.Ref{ID: 505}, Name: "Port-Channel1", Type: &netbox.Choice{Value: "lag"}})
	slices.SortFunc(s.Templates[netbox.CollectionInterfaceTemplates], func(a, b netbox.ComponentTemplate) int { return int(a.ID - b.ID) })
	s.Devices = append(s.Devices, netbox.Device{ID: 1009, Name: "example-switch-b", DeviceType: &netbox.Ref{ID: 505}, Role: &netbox.SlugRef{ID: 8, Slug: "switch"},
		Site: &netbox.Ref{ID: 1}, Location: &netbox.Ref{ID: 10}, Rack: &netbox.Ref{ID: 100}, Serial: "SYNTH-CHASSIS-0009"})
	in.Mapping.Devices = append(in.Mapping.Devices, netboxv1alpha1.DeviceMapping{ID: 1009, Classification: netboxv1alpha1.DeviceClassificationPhysical,
		SerialMeaning: netboxv1alpha1.SerialMeaningChassis, Placement: netboxv1alpha1.PlacementScopeRackMembership})
	for _, c := range []netbox.Component{
		{ID: 2100, Name: "Ethernet1/1", Type: &netbox.Choice{Value: "100gbase-x-qsfp28"}},
		{ID: 2101, Name: "Ethernet1/2", Type: &netbox.Choice{Value: "25gbase-x-sfp28"}, MACAddress: "02:00:00:aa:20:01"},
		{ID: 2102, Name: "Ethernet1/3", Type: &netbox.Choice{Value: "25gbase-x-sfp28"}},
		{ID: 2103, Name: "Ethernet1/4", Type: &netbox.Choice{Value: "25gbase-x-sfp28"}},
		{ID: 2104, Name: "Ethernet2/1", Type: &netbox.Choice{Value: "100gbase-x-qsfp28"}},
		{ID: 2105, Name: "Ethernet3/1", Type: &netbox.Choice{Value: "25gbase-x-sfp28"}},
		{ID: 2106, Name: "Ethernet3/2", Type: &netbox.Choice{Value: "25gbase-x-sfp28"}},
		{ID: 2107, Name: "Ethernet6/1", Type: &netbox.Choice{Value: "100gbase-x-qsfp28"}},
		{ID: 2108, Name: "Ethernet6/2", Type: &netbox.Choice{Value: "100gbase-x-qsfp28"}},
		{ID: 2109, Name: "Ethernet5/2", Type: &netbox.Choice{Value: "10gbase-x-sfpp"}, MACAddress: "02:00:00:aa:20:09"},
		{ID: 2110, Name: "Ethernet7", Type: &netbox.Choice{Value: "10gbase-x-sfpp"}},
		{ID: 2111, Name: "Management1", Type: &netbox.Choice{Value: "1000base-t"}},
		{ID: 2112, Name: "Port-Channel1", Type: &netbox.Choice{Value: "lag"}},
	} {
		c.Device = &netbox.Ref{ID: 1009}
		addComponent(in, netbox.CollectionInterfaces, c)
	}
	addComponent(in, netbox.CollectionInterfaces, netbox.Component{ID: 2040, Device: &netbox.Ref{ID: 1000}, Name: "eth2", Type: &netbox.Choice{Value: "25gbase-x-sfp28"}})
	addComponent(in, netbox.CollectionInterfaces, netbox.Component{ID: 2041, Device: &netbox.Ref{ID: 1000}, Name: "eth3", Type: &netbox.Choice{Value: "25gbase-x-sfp28"}})
	addComponent(in, netbox.CollectionInterfaces, netbox.Component{ID: 2042, Device: &netbox.Ref{ID: 1002}, Name: "eth1", Type: &netbox.Choice{Value: "100gbase-x-qsfp28"}})
	addComponent(in, netbox.CollectionInterfaces, netbox.Component{ID: 2015, Device: &netbox.Ref{ID: 1007}, Name: "swp5", Type: &netbox.Choice{Value: "10gbase-x-sfpp"}})
	cable := func(id int64, typ string, a, b int64) netbox.Cable {
		return netbox.Cable{ID: id, Type: typ, Status: &netbox.Choice{Value: "connected"}, ATerminations: term("dcim.interface", a), BTerminations: term("dcim.interface", b)}
	}
	s.Cables = append(s.Cables,
		// The breakout cable: lane 1 on the port's own interface, lane 2 on a
		// lane interface, and lanes 3 and 4 looped back to each other.
		cable(5100, "dac-passive", 2100, 2040),
		cable(5101, "dac-passive", 2101, 2041),
		cable(5102, "dac-passive", 2102, 2103),
		// A port without lane cables, one whose lane interface has no cable,
		// a port the type lists as Ethernet6/2, and an extra port.
		cable(5103, "dac-passive", 2104, 2042),
		cable(5104, "dac-passive", 2105, 2108),
		cable(5105, "cat6", 2109, 2015),
	)
	return in
}

const switchB = "dcim/devices/1009"

// end returns one side of a Cable candidate's only lane.
func end(t *testing.T, p *plan.Plan, source, side string) map[string]any {
	t.Helper()
	c := candidate(t, p, fleet.KindCable, source)
	if c.Action != plan.ActionCreate && c.Action != plan.ActionUpdate && c.Action != plan.ActionUnchanged {
		t.Fatalf("%s is %s/%s: %s", source, c.Action, c.Reason, c.Message)
	}
	lanes := field(t, c, "lanes").([]any)
	if len(lanes) != 1 {
		t.Fatalf("%s has %d lanes", source, len(lanes))
	}
	return lanes[0].(map[string]any)[side].(map[string]any)
}

// portEnd is the end the switch's component id has, with lane 0 for none.
func portEnd(t *testing.T, p *plan.Plan, source, side, id string, lane int) {
	t.Helper()
	e := end(t, p, source, side)
	want := map[string]any{"deviceRef": map[string]any{"name": candidate(t, p, fleet.KindDevice, switchB).Name}, "componentID": id, "position": 1}
	if lane != 0 {
		want["breakoutLane"] = lane
	}
	if !equalJSON(e, want) {
		t.Errorf("%s side %s is %v, want %v", source, side, e, want)
	}
}

func TestBreakoutLanesAreNotComponents(t *testing.T) {
	p := plan.Build(breakoutInput(t, "arista"))
	sw := candidate(t, p, fleet.KindDevice, switchB)
	if sw.Action != plan.ActionCreate {
		t.Fatalf("switch %s/%s: %s", sw.Action, sw.Reason, sw.Message)
	}
	want := map[string][]string{
		"Ethernet1/1": {"interface-templates-760"},
		"Ethernet2/1": {"interface-templates-761"},
		"Ethernet3/1": {"interface-templates-762"},
		"Ethernet6/1": {"interface-templates-763"},
		// Listed by the device type, so a port and not a lane.
		"Ethernet6/2": {"interface-templates-764"},
		"Management1": {"interface-templates-765"},
		// Extra physical ports the type does not list keep their instance IDs.
		"Ethernet5/2": {"interfaces-2109"},
		"Ethernet7":   {"interfaces-2110"},
	}
	if got := componentIDs(t, p, switchB); !equalJSON(got, want) {
		t.Fatalf("components %v, want %v", got, want)
	}
	// A lane's MAC is not expected on the Device either.
	if got := field(t, sw, "interfaces"); !equalJSON(got, []any{map[string]any{"name": "Ethernet5/2", "macAddress": "02:00:00:aa:20:09"}}) {
		t.Errorf("interfaces %v", got)
	}
	// The DeviceType lists its templates as before.
	templates := field(t, candidate(t, p, fleet.KindDeviceType, "dcim/device-types/505"), "componentTemplates").([]any)
	if len(templates) != 6 {
		t.Errorf("templates %v", templates)
	}
}

func TestCablesOnABrokenOutPortNameThePortAndLane(t *testing.T) {
	p := plan.Build(breakoutInput(t, "arista"))
	// The port's own interface is lane 1 because its lanes carry cables.
	portEnd(t, p, "dcim/cables/5100", "a", "interface-templates-760", 1)
	portEnd(t, p, "dcim/cables/5101", "a", "interface-templates-760", 2)
	// Two lanes of one port in one Cable name different lanes, which Fleet
	// accepts.
	portEnd(t, p, "dcim/cables/5102", "a", "interface-templates-760", 3)
	portEnd(t, p, "dcim/cables/5102", "b", "interface-templates-760", 4)
	// A port without lane cables is a whole-port end, even when NetBox lists
	// a lane interface on it with no cable.
	portEnd(t, p, "dcim/cables/5103", "a", "interface-templates-761", 0)
	portEnd(t, p, "dcim/cables/5104", "a", "interface-templates-762", 0)
	portEnd(t, p, "dcim/cables/5104", "b", "interface-templates-764", 0)
	portEnd(t, p, "dcim/cables/5105", "a", "interfaces-2109", 0)
	// The far ends are unchanged.
	if e := end(t, p, "dcim/cables/5101", "b"); e["componentID"] != "interfaces-2041" || e["breakoutLane"] != nil {
		t.Errorf("server end %v", e)
	}
}

func TestPlannedLaneCablesDoNotBreakOutAPort(t *testing.T) {
	in := breakoutInput(t, "arista")
	for i := range in.Snapshot.Cables {
		if c := &in.Snapshot.Cables[i]; c.ID == 5101 || c.ID == 5102 {
			c.Status = &netbox.Choice{Value: "planned"}
		}
	}
	p := plan.Build(in)
	portEnd(t, p, "dcim/cables/5100", "a", "interface-templates-760", 0)
	if got := outcomes(p)["record dcim/cables/5101"]; got.reason != plan.ReasonNotInstalled {
		t.Errorf("planned lane cable %+v", got)
	}
}

func TestOtherManufacturersKeepEveryInterface(t *testing.T) {
	p := plan.Build(breakoutInput(t, "example-switch-vendor"))
	ids := componentIDs(t, p, switchB)
	for name, id := range map[string]string{
		"Ethernet1/1": "interface-templates-760",
		"Ethernet1/2": "interfaces-2101",
		"Ethernet1/3": "interfaces-2102",
		"Ethernet1/4": "interfaces-2103",
		"Ethernet3/2": "interfaces-2106",
		"Ethernet5/2": "interfaces-2109",
	} {
		if !equalJSON(ids[name], []string{id}) {
			t.Errorf("%s has IDs %v, want %s", name, ids[name], id)
		}
	}
	portEnd(t, p, "dcim/cables/5100", "a", "interface-templates-760", 0)
	portEnd(t, p, "dcim/cables/5101", "a", "interfaces-2101", 0)
	portEnd(t, p, "dcim/cables/5102", "b", "interfaces-2103", 0)
}

func TestLaneComponentsMoveToTheirPortOnTheNextReconcile(t *testing.T) {
	// What the importer wrote before lanes were recognized.
	state := fleetState{}
	old := breakoutInput(t, "example-switch-vendor")
	old.Snapshot.ObservedAt = observedAt.Add(-time.Hour)
	state.applyPlan(t, plan.Build(state.existing(old)))
	name := func(typ, id, kind string) string { return kind + "/" + state.name(t, kind, key(typ, id)) }
	deviceKey := name(plan.TypeDevice, "1009", fleet.KindDevice)
	cables := map[string]string{}
	for _, id := range []string{"5100", "5101", "5102", "5103", "5104", "5105"} {
		cables[id] = name(plan.TypeCable, id, fleet.KindCable)
	}

	p := plan.Build(state.existing(breakoutInput(t, "arista")))
	var updated []string
	for _, c := range p.Candidates {
		if c.Action == plan.ActionUpdate {
			updated = append(updated, c.Key())
		}
	}
	// Only the switch and the Cables on its broken-out port change. Cables
	// on whole ports keep their digest and are not written.
	wantWrites := map[string]int{deviceKey: 2, cables["5100"]: 1, cables["5101"]: 1, cables["5102"]: 1}
	slices.Sort(updated)
	if want := slices.Sorted(maps.Keys(wantWrites)); !equalJSON(updated, want) {
		t.Fatalf("updates %v, want %v", updated, want)
	}
	sw := candidate(t, p, fleet.KindDevice, switchB)
	ids := func(obj *unstructured.Unstructured) []string {
		comps, _, _ := unstructured.NestedSlice(obj.Object, "spec", "components")
		var out []string
		for _, c := range comps {
			out = append(out, c.(map[string]any)["id"].(string))
		}
		slices.Sort(out)
		return out
	}
	planned := []string{"interface-templates-760", "interface-templates-761", "interface-templates-762", "interface-templates-763",
		"interface-templates-764", "interface-templates-765", "interfaces-2109", "interfaces-2110"}
	if got := ids(sw.Object); !equalJSON(got, planned) {
		t.Errorf("planned components %v", got)
	}
	// The interim keeps the lanes existing Cables name until they move; the
	// uncabled lane Ethernet3/2 is dropped at once.
	interim := slices.Sorted(slices.Values(append(slices.Clone(planned), "interfaces-2101", "interfaces-2102", "interfaces-2103")))
	if sw.Interim == nil || !equalJSON(ids(sw.Interim), interim) {
		t.Fatalf("interim %v", sw.Interim)
	}
	if want := slices.Sorted(slices.Values([]string{cables["5101"], cables["5102"]})); !equalJSON(sw.Holders, want) {
		t.Errorf("holders %v, want %v", sw.Holders, want)
	}

	// Every write is checked for Cables naming missing components.
	if writes := state.applyPlan(t, p); !equalJSON(writes, wantWrites) {
		t.Fatalf("writes %v, want %v", writes, wantWrites)
	}
	device := state[deviceKey]
	if got := ids(&device); !equalJSON(got, planned) {
		t.Errorf("Fleet keeps components %v", got)
	}
	lane := func(id string) map[string]any {
		lanes, _, _ := unstructured.NestedSlice(state[cables[id]].Object, "spec", "lanes")
		return lanes[0].(map[string]any)["a"].(map[string]any)
	}
	if a := lane("5101"); a["componentID"] != "interface-templates-760" || !equalJSON(a["breakoutLane"], 2) {
		t.Errorf("moved lane end %v", a)
	}

	// The next plan from the same NetBox writes nothing.
	next := plan.Build(state.existing(breakoutInput(t, "arista")))
	if next.Count(plan.ActionCreate)+next.Count(plan.ActionUpdate) != 0 {
		t.Fatalf("the next plan writes %d creates and %d updates", next.Count(plan.ActionCreate), next.Count(plan.ActionUpdate))
	}
}
