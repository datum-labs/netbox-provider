// SPDX-License-Identifier: AGPL-3.0-only

package plan_test

import (
	"fmt"
	"strings"
	"testing"

	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/netbox"
	"go.miloapis.com/netbox-provider/internal/plan"
)

// The fixture server, dcim/devices/1000, has eth0 (2000), eth1 (2001) and the
// LAG bond0 (2002), and its out-of-band IP is ip-addresses/9000.
const (
	server = int64(1000)
	eth0   = int64(2000)
	eth1   = int64(2001)
	bond0  = int64(2002)
	swp1   = int64(2010)
)

func hostIP(id int64, address, status string, iface int64) netbox.IPAddress {
	ip := netbox.IPAddress{ID: id, Address: address, AssignedObjectType: netbox.ObjectTypeInterface, AssignedObjectID: iface}
	if status != "" {
		ip.Status = &netbox.Choice{Value: status}
	}
	return ip
}

// setVRF puts the address record id in the VRF vrf.
func setVRF(in plan.Input, id, vrf int64) {
	for i := range in.Snapshot.IPAddresses {
		if in.Snapshot.IPAddresses[i].ID == id {
			in.Snapshot.IPAddresses[i].VRF = &netbox.Ref{ID: vrf}
		}
	}
}

// addressInput is the fixture input against a Fleet that serves addresses,
// with ips added to the snapshot.
func addressInput(t *testing.T, ips ...netbox.IPAddress) plan.Input {
	in := input(t)
	in.DeviceAddresses = true
	in.Snapshot.IPAddresses = append(in.Snapshot.IPAddresses, ips...)
	return in
}

func TestHostAddresses(t *testing.T) {
	v4 := func(address, iface string, primary bool) fleet.DeviceAddress {
		return fleet.DeviceAddress{Address: address, Family: fleet.AddressFamilyIPv4, Interface: iface, Primary: primary}
	}
	v6 := func(address, iface string, primary bool) fleet.DeviceAddress {
		return fleet.DeviceAddress{Address: address, Family: fleet.AddressFamilyIPv6, Interface: iface, Primary: primary}
	}
	tests := []struct {
		name string
		ips  []netbox.IPAddress
		// edit changes the input after the addresses are added.
		edit func(in *plan.Input)
		want []fleet.DeviceAddress
		// note is part of the server's plan message; empty means it has no
		// host address note.
		note string
	}{
		{
			name: "an address on a bond, marked primary",
			ips:  []netbox.IPAddress{hostIP(9200, "203.0.113.10/24", "active", bond0)},
			edit: func(in *plan.Input) { device(*in, server).PrimaryIP4 = &netbox.Ref{ID: 9200} },
			want: []fleet.DeviceAddress{v4("203.0.113.10/24", "bond0", true)},
		},
		{
			name: "IPv6, primary per family, IPv4 first",
			ips: []netbox.IPAddress{
				hostIP(9200, "2001:db8:10:0:0:0:0:10/64", "active", bond0),
				hostIP(9201, "203.0.113.20/24", "active", eth1),
				hostIP(9202, "203.0.113.10/24", "active", bond0),
				hostIP(9203, "2001:db8:20::20/64", "active", eth1),
			},
			edit: func(in *plan.Input) {
				device(*in, server).PrimaryIP4 = &netbox.Ref{ID: 9202}
				device(*in, server).PrimaryIP6 = &netbox.Ref{ID: 9200}
			},
			want: []fleet.DeviceAddress{
				v4("203.0.113.10/24", "bond0", true), v4("203.0.113.20/24", "eth1", false),
				v6("2001:db8:10::10/64", "bond0", true), v6("2001:db8:20::20/64", "eth1", false),
			},
		},
		{
			name: "a primary reference of the other family marks nothing",
			ips:  []netbox.IPAddress{hostIP(9200, "203.0.113.10/24", "active", bond0)},
			edit: func(in *plan.Input) { device(*in, server).PrimaryIP6 = &netbox.Ref{ID: 9200} },
			want: []fleet.DeviceAddress{v4("203.0.113.10/24", "bond0", false)},
		},
		{
			name: "the out-of-band IP and another record of its address are the BMC's",
			ips:  []netbox.IPAddress{hostIP(9200, "192.0.2.10/32", "active", eth1), hostIP(9201, "203.0.113.10/24", "active", eth0)},
			edit: func(in *plan.Input) {
				for i := range in.Snapshot.IPAddresses {
					if in.Snapshot.IPAddresses[i].ID == 9000 {
						in.Snapshot.IPAddresses[i].AssignedObjectType, in.Snapshot.IPAddresses[i].AssignedObjectID = netbox.ObjectTypeInterface, eth0
						in.Snapshot.IPAddresses[i].Status = &netbox.Choice{Value: "active"}
					}
				}
			},
			want: []fleet.DeviceAddress{v4("203.0.113.10/24", "eth0", false)},
		},
		{
			name: "addresses on the BMC interface are the BMC's",
			ips: []netbox.IPAddress{
				hostIP(9200, "198.51.100.20/24", "active", 8000),
				hostIP(9201, "2001:db8:bc::20/64", "active", 8000),
				hostIP(9202, "203.0.113.10/24", "active", bond0),
			},
			edit: func(in *plan.Input) {
				addComponent(*in, netbox.CollectionInterfaces, iface(8000, server, "bmc0", "1000base-t", ""))
				in.Mapping.BMC.InterfaceNames = []string{"bmc0"}
			},
			want: []fleet.DeviceAddress{v4("203.0.113.10/24", "bond0", false)},
		},
		{
			name: "an unnamed mgmt_only interface is a management port",
			ips: []netbox.IPAddress{
				hostIP(9200, "198.51.100.20/24", "active", 8000),
				hostIP(9201, "198.51.100.20/24", "active", eth1),
				hostIP(9202, "203.0.113.10/24", "active", bond0),
			},
			edit: func(in *plan.Input) {
				idrac := iface(8000, server, "iDRAC", "1000base-t", "")
				idrac.MgmtOnly = true
				addComponent(*in, netbox.CollectionInterfaces, idrac)
			},
			want: []fleet.DeviceAddress{v4("203.0.113.10/24", "bond0", false)},
		},
		{
			name: "a mgmt_only interface not among the named BMC interfaces is a management port",
			ips: []netbox.IPAddress{
				hostIP(9200, "198.51.100.20/24", "active", 8000),
				hostIP(9201, "2001:db8:bc::20/64", "active", 8000),
				hostIP(9202, "203.0.113.10/24", "active", bond0),
			},
			edit: func(in *plan.Input) {
				idrac := iface(8000, server, "iDRAC", "1000base-t", "")
				idrac.MgmtOnly = true
				addComponent(*in, netbox.CollectionInterfaces, idrac)
				in.Mapping.BMC.InterfaceNames = []string{"IPMI1"}
			},
			want: []fleet.DeviceAddress{v4("203.0.113.10/24", "bond0", false)},
		},
		{
			name: "an address in a BMC VRF is a management address on any interface",
			ips: []netbox.IPAddress{
				hostIP(9200, "198.51.100.20/24", "active", bond0),
				hostIP(9201, "203.0.113.10/24", "active", bond0),
				hostIP(9202, "203.0.113.20/24", "active", eth1),
			},
			edit: func(in *plan.Input) {
				in.Mapping.BMC.VRFIDs = []int64{30}
				for i := range in.Snapshot.IPAddresses {
					switch in.Snapshot.IPAddresses[i].ID {
					case 9200:
						in.Snapshot.IPAddresses[i].VRF = &netbox.Ref{ID: 30}
					case 9202:
						in.Snapshot.IPAddresses[i].VRF = &netbox.Ref{ID: 31}
					}
				}
			},
			want: []fleet.DeviceAddress{v4("203.0.113.10/24", "bond0", false), v4("203.0.113.20/24", "eth1", false)},
		},
		{
			// A BMC VRF's IP is a management IP, so the same IP in the
			// global table, or in a VRF not listed, is one too.
			name: "an IP in a BMC VRF is a management address in any VRF and in the global table",
			ips: []netbox.IPAddress{
				hostIP(9200, "198.51.100.20/24", "active", bond0),
				hostIP(9201, "198.51.100.20/24", "active", eth1),
				hostIP(9202, "198.51.100.20/32", "active", eth0),
				hostIP(9203, "203.0.113.10/24", "active", bond0),
			},
			edit: func(in *plan.Input) {
				in.Mapping.BMC.VRFIDs = []int64{30}
				for i := range in.Snapshot.IPAddresses {
					switch in.Snapshot.IPAddresses[i].ID {
					case 9200:
						in.Snapshot.IPAddresses[i].VRF = &netbox.Ref{ID: 30}
					case 9202:
						in.Snapshot.IPAddresses[i].VRF = &netbox.Ref{ID: 31}
					}
				}
			},
			want: []fleet.DeviceAddress{v4("203.0.113.10/24", "bond0", false)},
		},
		{
			name: "only an active address is a host address",
			ips: []netbox.IPAddress{
				hostIP(9200, "203.0.113.10/24", "active", eth0),
				hostIP(9201, "203.0.113.11/24", "deprecated", eth0),
				hostIP(9202, "203.0.113.12/24", "reserved", eth0),
				hostIP(9203, "203.0.113.13/24", "dhcp", eth0),
				hostIP(9204, "203.0.113.14/24", "slaac", eth0),
				hostIP(9205, "203.0.113.15/24", "", eth0),
			},
			want: []fleet.DeviceAddress{v4("203.0.113.10/24", "eth0", false)},
		},
		{
			name: "only an address on an interface of the server",
			ips: []netbox.IPAddress{
				hostIP(9200, "203.0.113.10/24", "active", eth0),
				hostIP(9201, "203.0.113.11/24", "active", swp1),
				{ID: 9202, Address: "203.0.113.12/24", Status: &netbox.Choice{Value: "active"}, AssignedObjectType: "virtualization.vminterface", AssignedObjectID: eth0},
			},
			want: []fleet.DeviceAddress{v4("203.0.113.10/24", "eth0", false)},
		},
		{
			name: "not a host address in CIDR form",
			ips: []netbox.IPAddress{
				hostIP(9200, "203.0.113.10/24", "active", eth0),
				hostIP(9201, "203.0.113.0/24", "active", eth0),
				hostIP(9202, "203.0.113.255/24", "active", eth0),
				hostIP(9203, "203.0.113.30", "active", eth0),
				hostIP(9204, "fe80::1/64", "active", eth0),
				hostIP(9205, "2001:db8:30::/64", "active", eth0),
				hostIP(9206, "::ffff:203.0.113.40/120", "active", eth0),
				hostIP(9207, "not-an-address", "active", eth0),
			},
			want: []fleet.DeviceAddress{v4("203.0.113.10/24", "eth0", false)},
			note: "host address left out, not one host address with its prefix length: ip-addresses-9201, ip-addresses-9202, ip-addresses-9203 and 4 more",
		},
		{
			name: "a /31 and a /32 are hosts",
			ips:  []netbox.IPAddress{hostIP(9200, "198.51.100.0/31", "active", eth0), hostIP(9201, "198.51.100.9/32", "active", eth1), hostIP(9202, "2001:db8:40::/127", "active", eth1)},
			want: []fleet.DeviceAddress{v4("198.51.100.0/31", "eth0", false), v4("198.51.100.9/32", "eth1", false), v6("2001:db8:40::/127", "eth1", false)},
		},
		{
			name: "an address recorded twice is left out",
			ips:  []netbox.IPAddress{hostIP(9200, "203.0.113.10/24", "active", eth0), hostIP(9201, "203.0.113.10/24", "active", bond0), hostIP(9202, "203.0.113.11/24", "active", eth1)},
			want: []fleet.DeviceAddress{v4("203.0.113.11/24", "eth1", false)},
			note: "host address left out, recorded more than once on the device: 203.0.113.10/24",
		},
		{
			name: "no addresses writes none",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := addressInput(t, tt.ips...)
			if tt.edit != nil {
				tt.edit(&in)
			}
			p := plan.Build(in)
			c := candidate(t, p, fleet.KindDevice, "dcim/devices/1000")
			if c.Action != plan.ActionCreate {
				t.Fatalf("server %s/%s %s; an address never blocks a Device", c.Action, c.Reason, c.Message)
			}
			if got := field(t, c, "addresses"); (tt.want == nil) != (got == nil) || tt.want != nil && !equalJSON(got, tt.want) {
				t.Errorf("addresses %v, want %v", got, tt.want)
			}
			if tt.note == "" && strings.Contains(c.Message, "host address") || !strings.Contains(c.Message, tt.note) {
				t.Errorf("message %q, want %q", c.Message, tt.note)
			}
			// A switch is not a server: it gets no addresses, whatever
			// NetBox assigns to its interfaces.
			if sw := candidate(t, p, fleet.KindDevice, "dcim/devices/1007"); field(t, sw, "addresses") != nil {
				t.Errorf("switch addresses %v", field(t, sw, "addresses"))
			}
		})
	}
}

// BMC discovery never reads a LAG, bridge or virtual interface, but one the
// mapping names is still a management port, and so is its address.
func TestNamedBMCInterfaceOfAnyTypeHoldsNoHostAddress(t *testing.T) {
	for _, typ := range []string{"virtual", "bridge", "lag"} {
		t.Run(typ, func(t *testing.T) {
			in := addressInput(t,
				hostIP(9200, "198.51.100.20/24", "active", 8000),
				hostIP(9201, "198.51.100.20/24", "active", eth1),
				hostIP(9202, "203.0.113.10/24", "active", bond0),
			)
			addComponent(in, netbox.CollectionInterfaces, iface(8000, server, "bmc0", typ, ""))
			in.Mapping.BMC.InterfaceNames = []string{"bmc0"}
			c := candidate(t, plan.Build(in), fleet.KindDevice, "dcim/devices/1000")
			want := []fleet.DeviceAddress{{Address: "203.0.113.10/24", Family: fleet.AddressFamilyIPv4, Interface: "bond0"}}
			if got := field(t, c, "addresses"); !equalJSON(got, want) {
				t.Errorf("addresses %v, want %v", got, want)
			}
			// The other record of the BMC's IP is the BMC's too, not an
			// address repeated on the device.
			if strings.Contains(c.Message, "host address") {
				t.Errorf("message %q", c.Message)
			}
			// BMC discovery still does not read the interface, so the
			// endpoint stays the out-of-band IP.
			if got := field(t, c, "bmc"); !equalJSON(got, map[string]any{"endpoint": "https://192.0.2.10:443"}) {
				t.Errorf("bmc %v", got)
			}
		})
	}
}

// An IP NetBox records on two servers is neither one's: it may be a shared
// virtual IP or a wrong record, and either customer would be misled.
func TestAddressOnTwoServersIsOnNeither(t *testing.T) {
	const otherServer, otherEth0 = int64(1002), int64(2020)
	in := addressInput(t,
		hostIP(9200, "203.0.113.10/24", "active", bond0),
		hostIP(9201, "203.0.113.10/32", "active", otherEth0),
		hostIP(9202, "203.0.113.20/24", "active", eth1),
		hostIP(9203, "203.0.113.30/24", "active", otherEth0),
	)
	p := plan.Build(in)
	for _, tt := range []struct {
		source string
		want   []fleet.DeviceAddress
	}{
		{"dcim/devices/1000", []fleet.DeviceAddress{{Address: "203.0.113.20/24", Family: fleet.AddressFamilyIPv4, Interface: "eth1"}}},
		{"dcim/devices/1002", []fleet.DeviceAddress{{Address: "203.0.113.30/24", Family: fleet.AddressFamilyIPv4, Interface: "eth0"}}},
	} {
		c := candidate(t, p, fleet.KindDevice, tt.source)
		if c.Action != plan.ActionCreate {
			t.Fatalf("%s %s/%s %s; an address never blocks a Device", tt.source, c.Action, c.Reason, c.Message)
		}
		if got := field(t, c, "addresses"); !equalJSON(got, tt.want) {
			t.Errorf("%s addresses %v, want %v", tt.source, got, tt.want)
		}
		if !strings.Contains(c.Message, "host address left out, recorded on another server too: 203.0.113.10/") {
			t.Errorf("%s message %q", tt.source, c.Message)
		}
	}
	// A server the plan writes no Device for still shares the address.
	in = addressInput(t, hostIP(9200, "203.0.113.10/24", "active", bond0), hostIP(9201, "203.0.113.10/24", "active", 8100))
	addComponent(in, netbox.CollectionInterfaces, iface(8100, 1004, "eth0", "1000base-t", ""))
	c := candidate(t, plan.Build(in), fleet.KindDevice, "dcim/devices/1000")
	if got := field(t, c, "addresses"); got != nil || !strings.Contains(c.Message, "recorded on another server too: 203.0.113.10/24") {
		t.Errorf("addresses %v, message %q", got, c.Message)
	}
}

// The servers an IP is on are counted from every record of it on a server
// interface, before any record is left out, so a record that is not itself
// a host address still keeps the IP off every other server.
func TestAddressOnTwoServersIsCountedBeforeAnyExclusion(t *testing.T) {
	const otherEth0 = int64(2020)
	tests := []struct {
		name string
		// record is the fixture server's record of 203.0.113.50, which it
		// does not list as a host address.
		record     netbox.IPAddress
		edit       func(in *plan.Input)
		serverNote string
	}{
		{name: "without a prefix length", record: hostIP(9200, "203.0.113.50", "active", eth1), serverNote: "not one host address with its prefix length: ip-addresses-9200"},
		{name: "not active", record: hostIP(9200, "203.0.113.50/24", "deprecated", eth1)},
		{name: "in a BMC VRF", record: hostIP(9200, "203.0.113.50/24", "active", eth1), edit: func(in *plan.Input) {
			in.Mapping.BMC.VRFIDs = []int64{30}
			setVRF(*in, 9200, 30)
		}},
		{name: "on a mgmt_only interface", record: hostIP(9200, "203.0.113.50/24", "active", 8000), edit: func(in *plan.Input) {
			idrac := iface(8000, server, "iDRAC", "1000base-t", "")
			idrac.MgmtOnly = true
			addComponent(*in, netbox.CollectionInterfaces, idrac)
		}},
		{name: "on a named BMC interface", record: hostIP(9200, "203.0.113.50/24", "active", 8000), edit: func(in *plan.Input) {
			addComponent(*in, netbox.CollectionInterfaces, iface(8000, server, "bmc0", "virtual", ""))
			in.Mapping.BMC.InterfaceNames = []string{"bmc0"}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := addressInput(t, tt.record, hostIP(9201, "203.0.113.50/24", "active", otherEth0), hostIP(9202, "203.0.113.30/24", "active", otherEth0))
			if tt.edit != nil {
				tt.edit(&in)
			}
			p := plan.Build(in)
			c := candidate(t, p, fleet.KindDevice, "dcim/devices/1002")
			want := []fleet.DeviceAddress{{Address: "203.0.113.30/24", Family: fleet.AddressFamilyIPv4, Interface: "eth0"}}
			if got := field(t, c, "addresses"); !equalJSON(got, want) {
				t.Errorf("dcim/devices/1002 addresses %v, want %v", got, want)
			}
			if !strings.Contains(c.Message, "203.0.113.50/24") {
				t.Errorf("dcim/devices/1002 message %q names no left-out 203.0.113.50/24", c.Message)
			}
			s := candidate(t, p, fleet.KindDevice, "dcim/devices/1000")
			if got := field(t, s, "addresses"); got != nil {
				t.Errorf("dcim/devices/1000 addresses %v, want none", got)
			}
			if tt.serverNote == "" && strings.Contains(s.Message, "host address") || !strings.Contains(s.Message, tt.serverNote) {
				t.Errorf("dcim/devices/1000 message %q, want %q", s.Message, tt.serverNote)
			}
		})
	}
}

func TestMoreHostAddressesThanFleetAllowsWritesNone(t *testing.T) {
	var ips []netbox.IPAddress
	for i := range 33 {
		ips = append(ips, hostIP(int64(9200+i), fmt.Sprintf("203.0.113.%d/24", 10+i), "active", bond0))
	}
	c := candidate(t, plan.Build(addressInput(t, ips...)), fleet.KindDevice, "dcim/devices/1000")
	if c.Action != plan.ActionCreate || field(t, c, "addresses") != nil || !strings.Contains(c.Message, "no host addresses: NetBox records 33, more than Fleet's limit of 32") {
		t.Errorf("server %s %v %q", c.Action, field(t, c, "addresses"), c.Message)
	}
	c = candidate(t, plan.Build(addressInput(t, ips[:32]...)), fleet.KindDevice, "dcim/devices/1000")
	if got, _ := field(t, c, "addresses").([]any); len(got) != 32 || strings.Contains(c.Message, "host address") {
		t.Errorf("32 addresses: %d written, message %q", len(got), c.Message)
	}
}

// A Fleet that does not serve Device.spec.addresses would prune them, so the
// Device would differ from its plan on every pass.
func TestNoHostAddressesUntilFleetServesThem(t *testing.T) {
	in := addressInput(t, hostIP(9200, "203.0.113.10/24", "active", bond0))
	in.DeviceAddresses = false
	if got := field(t, candidate(t, plan.Build(in), fleet.KindDevice, "dcim/devices/1000"), "addresses"); got != nil {
		t.Errorf("addresses %v planned for a Fleet that does not serve them", got)
	}
}

// Fleet keeps addresses mutable: a NetBox change is an ordinary update, never
// an immutable-field quarantine, and one NetBox removes is removed.
func TestHostAddressesFollowNetBox(t *testing.T) {
	before := addressInput(t, hostIP(9200, "203.0.113.10/24", "active", bond0), hostIP(9201, "2001:db8:10::10/64", "active", bond0))
	device(before, server).PrimaryIP4 = &netbox.Ref{ID: 9200}
	var existing []plan.Candidate
	for _, c := range plan.Build(before).Candidates {
		existing = append(existing, *c)
	}
	for _, tt := range []struct {
		name string
		edit func(in *plan.Input)
		want plan.Action
		// addresses is the number of addresses planned.
		addresses int
	}{
		{"unchanged", func(*plan.Input) {}, plan.ActionUnchanged, 2},
		{"renumbered", func(in *plan.Input) {
			in.Snapshot.IPAddresses[len(in.Snapshot.IPAddresses)-2].Address = "203.0.113.99/24"
		}, plan.ActionUpdate, 2},
		{"primary moved", func(in *plan.Input) { device(*in, server).PrimaryIP4 = nil }, plan.ActionUpdate, 2},
		{"deprecated", func(in *plan.Input) {
			in.Snapshot.IPAddresses[len(in.Snapshot.IPAddresses)-1].Status = &netbox.Choice{Value: "deprecated"}
		}, plan.ActionUpdate, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := addressInput(t, hostIP(9200, "203.0.113.10/24", "active", bond0), hostIP(9201, "2001:db8:10::10/64", "active", bond0))
			device(in, server).PrimaryIP4 = &netbox.Ref{ID: 9200}
			for _, c := range existing {
				in.Existing[c.Kind] = append(in.Existing[c.Kind], *applied(c.Object.DeepCopy()))
			}
			tt.edit(&in)
			p := plan.Build(in)
			c := candidate(t, p, fleet.KindDevice, "dcim/devices/1000")
			if c.Action != tt.want || p.Count(plan.ActionUpdate) != map[bool]int{true: 1}[tt.want == plan.ActionUpdate] {
				t.Fatalf("server %s/%s %s; outcomes %v", c.Action, c.Reason, c.Message, outcomes(p))
			}
			if got, _ := field(t, c, "addresses").([]any); len(got) != tt.addresses {
				t.Errorf("addresses %v, want %d", got, tt.addresses)
			}
		})
	}
}

// A management IP is excluded on every server, not only on the device it
// manages: recorded on another server's data interface, it would still show
// that server's customer a management address. The match is on the bare IP,
// and the server that loses the address is told why.
func TestManagementAddressOfAnotherDeviceIsOnNoServer(t *testing.T) {
	const otherServer, otherEth0, mgmt0 = "dcim/devices/1002", int64(2020), int64(2013)
	v4 := func(address, iface string) fleet.DeviceAddress {
		return fleet.DeviceAddress{Address: address, Family: fleet.AddressFamilyIPv4, Interface: iface}
	}
	tests := []struct {
		name string
		ips  []netbox.IPAddress
		edit func(in *plan.Input)
		// server and other are the addresses of the fixture server and of
		// dcim/devices/1002; notes are the host address notes they carry,
		// empty for none.
		server, other         []fleet.DeviceAddress
		serverNote, otherNote string
	}{
		{
			name: "a server's mgmt_only interface address on another server's data interface",
			ips: []netbox.IPAddress{
				hostIP(9200, "198.51.100.20/24", "active", 8000),
				hostIP(9201, "198.51.100.20/24", "active", otherEth0),
				hostIP(9202, "203.0.113.10/24", "active", bond0),
				hostIP(9203, "203.0.113.30/24", "active", otherEth0),
			},
			edit: func(in *plan.Input) {
				idrac := iface(8000, server, "iDRAC", "1000base-t", "")
				idrac.MgmtOnly = true
				addComponent(*in, netbox.CollectionInterfaces, idrac)
			},
			server:    []fleet.DeviceAddress{v4("203.0.113.10/24", "bond0")},
			other:     []fleet.DeviceAddress{v4("203.0.113.30/24", "eth0")},
			otherNote: "host address left out, management address of another device: 198.51.100.20/24",
		},
		{
			name: "a server's mgmt_only iDRAC address on another server's data interface",
			ips: []netbox.IPAddress{
				hostIP(9200, "203.0.113.50/24", "active", 8000),
				hostIP(9201, "203.0.113.50/24", "active", otherEth0),
				hostIP(9202, "203.0.113.10/24", "active", bond0),
				hostIP(9203, "203.0.113.30/24", "active", otherEth0),
			},
			edit: func(in *plan.Input) {
				idrac := iface(8000, server, "iDRAC", "1000base-t", "")
				idrac.MgmtOnly = true
				addComponent(*in, netbox.CollectionInterfaces, idrac)
			},
			server:    []fleet.DeviceAddress{v4("203.0.113.10/24", "bond0")},
			other:     []fleet.DeviceAddress{v4("203.0.113.30/24", "eth0")},
			otherNote: "host address left out, management address of another device: 203.0.113.50/24",
		},
		{
			name: "a server's BMC VRF address on another server's data interface in the global table",
			ips: []netbox.IPAddress{
				hostIP(9200, "203.0.113.50/24", "active", eth1),
				hostIP(9201, "203.0.113.50/24", "active", otherEth0),
				hostIP(9202, "203.0.113.10/24", "active", bond0),
				hostIP(9203, "203.0.113.30/24", "active", otherEth0),
			},
			edit: func(in *plan.Input) {
				in.Mapping.BMC.VRFIDs = []int64{30}
				setVRF(*in, 9200, 30)
			},
			server:    []fleet.DeviceAddress{v4("203.0.113.10/24", "bond0")},
			other:     []fleet.DeviceAddress{v4("203.0.113.30/24", "eth0")},
			otherNote: "host address left out, management address of another device: 203.0.113.50/24",
		},
		{
			name: "a server's BMC VRF address on another server's data interface in a VRF not listed",
			ips: []netbox.IPAddress{
				hostIP(9200, "203.0.113.50/24", "active", eth1),
				hostIP(9201, "203.0.113.50/32", "active", otherEth0),
				hostIP(9202, "203.0.113.10/24", "active", bond0),
				hostIP(9203, "203.0.113.30/24", "active", otherEth0),
			},
			edit: func(in *plan.Input) {
				in.Mapping.BMC.VRFIDs = []int64{30}
				setVRF(*in, 9200, 30)
				setVRF(*in, 9201, 31)
			},
			server:    []fleet.DeviceAddress{v4("203.0.113.10/24", "bond0")},
			other:     []fleet.DeviceAddress{v4("203.0.113.30/24", "eth0")},
			otherNote: "host address left out, management address of another device: 203.0.113.50/32",
		},
		{
			name: "a server's out-of-band IP on another server's data interface, at another prefix length",
			ips: []netbox.IPAddress{
				hostIP(9201, "192.0.2.10/32", "active", otherEth0),
				hostIP(9202, "203.0.113.10/24", "active", bond0),
				hostIP(9203, "203.0.113.30/24", "active", otherEth0),
			},
			server:    []fleet.DeviceAddress{v4("203.0.113.10/24", "bond0")},
			other:     []fleet.DeviceAddress{v4("203.0.113.30/24", "eth0")},
			otherNote: "host address left out, management address of another device: 192.0.2.10/32",
		},
		{
			name: "a switch's out-of-band IP and named BMC interface address on a server",
			ips: []netbox.IPAddress{
				hostIP(9200, "198.51.100.7/24", "active", mgmt0),
				hostIP(9201, "198.51.100.7/24", "active", eth0),
				hostIP(9202, "2001:db8::7/64", "active", eth1),
				hostIP(9203, "203.0.113.10/24", "active", bond0),
			},
			edit:       func(in *plan.Input) { in.Mapping.BMC.InterfaceNames = []string{"mgmt0"} },
			server:     []fleet.DeviceAddress{v4("203.0.113.10/24", "bond0")},
			serverNote: "host address left out, management address of another device: 198.51.100.7/24, 2001:db8::7/64",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := addressInput(t, tt.ips...)
			if tt.edit != nil {
				tt.edit(&in)
			}
			p := plan.Build(in)
			for _, d := range []struct {
				source string
				want   []fleet.DeviceAddress
				note   string
			}{
				{"dcim/devices/1000", tt.server, tt.serverNote},
				{otherServer, tt.other, tt.otherNote},
			} {
				c := candidate(t, p, fleet.KindDevice, d.source)
				if c.Action != plan.ActionCreate {
					t.Fatalf("%s %s/%s %s; an address never blocks a Device", d.source, c.Action, c.Reason, c.Message)
				}
				if got := field(t, c, "addresses"); (d.want == nil) != (got == nil) || d.want != nil && !equalJSON(got, d.want) {
					t.Errorf("%s addresses %v, want %v", d.source, got, d.want)
				}
				if d.note == "" && strings.Contains(c.Message, "host address") || !strings.Contains(c.Message, d.note) {
					t.Errorf("%s message %q, want %q", d.source, c.Message, d.note)
				}
			}
		})
	}
}
