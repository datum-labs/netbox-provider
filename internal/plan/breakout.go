// SPDX-License-Identifier: AGPL-3.0-only

package plan

import (
	"regexp"
	"strconv"

	"go.miloapis.com/netbox-provider/internal/netbox"
)

// Fleet records physical ports only: the cages a device type lists, plus the
// management port. A breakout lane is a logical interface the device's
// configuration exposes on one of those ports, so it is never a component. A
// cable on a lane is recorded on the port, with the lane as the end's
// breakoutLane.
//
// NetBox has no breakout concept, so nothing in its data says that an
// interface is a lane of another interface or which lane it is. An interface's
// parent is meant for subinterfaces, is optional, and carries no lane number;
// its type is a speed and media choice that a cage's native ports share with
// lanes; and a lane is neither a module nor in a bay. The one NetBox signal is
// the device type: it lists the port and not the lane. The lane number comes
// only from the vendor's naming.
// So a lane is identified by a naming rule per manufacturer, confirmed against
// the device type's interface templates, and no rule applies to any other
// manufacturer.

// laneRule returns the name of the port that an interface name is a lane of,
// and the lane number, or false when the name is not a lane name.
type laneRule func(name string) (port string, lane int32, ok bool)

// breakoutRules are the lane naming rules, keyed by NetBox manufacturer slug.
// This is the only place a lane is recognized by name.
var breakoutRules = map[string]laneRule{
	// Ethernet<N>/<L> is lane L of the port Ethernet<N>/1.
	"arista": slashLane,
}

// slashLaneName matches Ethernet<N>/<L> for lanes 2 to 8. Lane 1 is the port's
// own name, and Fleet allows at most eight lanes.
var slashLaneName = regexp.MustCompile(`^(Ethernet[1-9][0-9]*)/([2-8])$`)

func slashLane(name string) (string, int32, bool) {
	m := slashLaneName.FindStringSubmatch(name)
	if m == nil {
		return "", 0, false
	}
	lane, _ := strconv.ParseInt(m[2], 10, 32)
	return m[1] + "/1", int32(lane), true
}

// breakout is one lane interface: the source key of its port's interface and
// the lane number.
type breakout struct {
	port string
	lane int32
}

// breakoutLanes finds the lane interfaces, by source key. An interface is a
// lane when all of these hold:
//
//   - its device type's manufacturer has a rule in breakoutRules, and the rule
//     names it lane L of a port;
//   - the device type has an interface template with the port's name and none
//     with the interface's own name;
//   - the device has exactly one interface with the port's name and one with
//     the lane's name, so each lane number of a port is one interface;
//   - neither is a virtual, LAG or bridge interface, nor installed by a module,
//     since a device type's templates never describe a module's components.
//
// Any other interface is a component as before. A device type that lists
// Ethernet<N>/1 and not Ethernet<N>/2 says the cage has one port, so an
// interface named Ethernet<N>/2 on such a device is always read as a lane.
//
// So two ends of one cable on one port always name different lanes, as Fleet
// requires: each lane number is one interface, lane 1 is the port's own
// interface, and a NetBox interface takes at most one cable end.
func (b *builder) breakoutLanes() map[string]breakout {
	slugs := map[int64]string{}
	for _, m := range b.in.Snapshot.Manufacturers {
		slugs[m.ID] = m.Slug
	}
	rules := map[int64]laneRule{}
	for _, dt := range b.in.Snapshot.DeviceTypes {
		if dt.Manufacturer == nil {
			continue
		}
		if rule, ok := breakoutRules[slugs[dt.Manufacturer.ID]]; ok {
			rules[dt.ID] = rule
		}
	}
	lanes := map[string]breakout{}
	if len(rules) == 0 {
		return lanes
	}
	listed := map[int64]map[string]bool{}
	for _, t := range b.in.Snapshot.Templates[netbox.CollectionInterfaceTemplates] {
		if t.DeviceType == nil || logicalInterfaceTypes[netbox.ChoiceValue(t.Type)] {
			continue
		}
		if listed[t.DeviceType.ID] == nil {
			listed[t.DeviceType.ID] = map[string]bool{}
		}
		listed[t.DeviceType.ID][t.Name] = true
	}
	typeOf := map[int64]int64{}
	for _, d := range b.in.Snapshot.Devices {
		if d.DeviceType != nil {
			typeOf[d.ID] = d.DeviceType.ID
		}
	}
	physical := func(r netbox.Component) bool {
		return r.Device != nil && r.Module == nil && !logicalInterfaceTypes[netbox.ChoiceValue(r.Type)]
	}
	interfaces := b.in.Snapshot.Components[netbox.CollectionInterfaces]
	named := map[string][]string{}
	for _, r := range interfaces {
		if physical(r) {
			at := strconv.FormatInt(r.Device.ID, 10) + "/" + r.Name
			named[at] = append(named[at], netbox.CollectionInterfaces+"/"+strconv.FormatInt(r.ID, 10))
		}
	}
	for _, r := range interfaces {
		if !physical(r) {
			continue
		}
		typ, ok := typeOf[r.Device.ID]
		rule := rules[typ]
		if !ok || rule == nil {
			continue
		}
		port, lane, ok := rule(r.Name)
		if !ok || !listed[typ][port] || listed[typ][r.Name] {
			continue
		}
		device := strconv.FormatInt(r.Device.ID, 10) + "/"
		if ports := named[device+port]; len(ports) == 1 && len(named[device+r.Name]) == 1 {
			lanes[netbox.CollectionInterfaces+"/"+strconv.FormatInt(r.ID, 10)] = breakout{port: ports[0], lane: lane}
		}
	}
	return lanes
}

// brokenOutPorts returns the source keys of the ports that carry a cable on
// one of their lanes. A cable on such a port's own interface is the breakout
// cable's lane 1. A planned cable is not installed, so it does not count.
func (b *builder) brokenOutPorts() map[string]bool {
	out := map[string]bool{}
	for _, cable := range b.in.Snapshot.Cables {
		if netbox.ChoiceValue(cable.Status) == "planned" {
			continue
		}
		for _, t := range append(append([]netbox.Termination{}, cable.ATerminations...), cable.BTerminations...) {
			collection, ok := terminationCollections[t.ObjectType]
			if !ok {
				continue
			}
			if l, ok := b.lanes[collection+"/"+strconv.FormatInt(t.ObjectID, 10)]; ok {
				out[l.port] = true
			}
		}
	}
	return out
}
