// SPDX-License-Identifier: AGPL-3.0-only

package plan

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/netbox"
)

// hostCandidate is one NetBox address record a server could list as a host
// address, before addresses repeated on it or on another server are left out.
type hostCandidate struct {
	address fleet.DeviceAddress
	addr    netip.Addr
}

// hostAddressCandidates reads, for every device in a server role, the NetBox
// address records that may be its host addresses, and the records left out as
// invalid. A host address is an active NetBox address assigned to any
// interface of the device, physical or not, so an address on a bond or a VLAN
// is one. Management addresses are never host addresses, since Fleet shows
// every host address to the customer of the server's Machine:
//   - the device's out-of-band IP;
//   - an address on an interface NetBox marks mgmt_only;
//   - an address on an interface the mapping names as a BMC interface, of
//     any type, even a virtual, bridge or LAG interface that BMC endpoint
//     discovery does not read;
//   - an address in a VRF the mapping names as a BMC VRF (bmc.vrfIDs).
//
// Another record of the IP of an address on the out-of-band IP, a mgmt_only
// interface, a named interface or in a BMC VRF is left out too, whatever its
// interface or VRF, and so is every record of a management IP of any other
// device in the snapshot, server or not, on any server: a server's management
// IP recorded on another server's data interface is still a management
// address. The match is on the bare IP, whatever the prefix length or VRF, so
// a management VRF's IP reused in another VRF or the global table is never a
// host address. Any other address in the global table or in a VRF not listed
// may be a host address. The primary flag follows the device's primary_ip4
// and primary_ip6.
//
// The servers each IP is on are counted from every record of it on a server
// interface, before any record is left out, so a record left out as
// management, inactive or invalid still keeps its IP off every other server.
func (b *builder) hostAddressCandidates() {
	b.hostCandidates, b.hostInvalid, b.hostManagement = map[int64][]hostCandidate{}, map[int64][]string{}, map[int64][]string{}
	servers := map[int64]netbox.Device{}
	for _, device := range b.in.Snapshot.Devices {
		if device.Role != nil && b.bmcRoles[device.Role.Slug] {
			servers[device.ID] = device
		}
	}
	if len(servers) == 0 {
		return
	}
	var names []string
	if b.in.Mapping.BMC != nil {
		names = b.in.Mapping.BMC.InterfaceNames
	}
	// management reports whether an address record on the interface is a
	// management address: the interface is one NetBox marks mgmt_only or one
	// the mapping names as a BMC interface, or the record is in a BMC VRF.
	management := func(iface netbox.Component, ip netbox.IPAddress) bool {
		return iface.MgmtOnly || slices.Contains(names, iface.Name) || ip.VRF != nil && b.bmcVRFs[ip.VRF.ID]
	}
	// serverOf is the server an address record is assigned to an interface
	// of, and that interface.
	serverOf := func(ip netbox.IPAddress) (netbox.Device, netbox.Component, bool) {
		if ip.AssignedObjectType != netbox.ObjectTypeInterface {
			return netbox.Device{}, netbox.Component{}, false
		}
		iface, ok := b.interfaces[ip.AssignedObjectID]
		if !ok || iface.Device == nil {
			return netbox.Device{}, netbox.Component{}, false
		}
		device, ok := servers[iface.Device.ID]
		return device, iface, ok
	}
	// A management address is excluded on every server, not only on the
	// device it manages: the same IP recorded on another server's data
	// interface is still a management address, and would show the customer of
	// that server another device's management network. The owners of each
	// excluded record and IP are the devices whose management address it is,
	// so a server is told when it loses an address to another device's.
	excludedID := map[int64]map[int64]bool{}
	excludedIP := map[netip.Addr]map[int64]bool{}
	own := func(set map[int64]bool, device int64) map[int64]bool {
		if set == nil {
			set = map[int64]bool{}
		}
		set[device] = true
		return set
	}
	exclude := func(device int64, ip netbox.IPAddress) {
		excludedID[ip.ID] = own(excludedID[ip.ID], device)
		if addr, ok := parseAddress(strings.TrimSpace(ip.Address)); ok {
			excludedIP[addr] = own(excludedIP[addr], device)
		}
	}
	// Every device in the snapshot, server or not, has its out-of-band IP and
	// the addresses on its named BMC interfaces read. Only a server keeps its
	// interfaces' mgmt_only flag and its other interface addresses, so an
	// address on another device's mgmt_only interface or in a BMC VRF that is
	// not its out-of-band IP and not on a named interface is not in the
	// snapshot to exclude.
	for _, device := range b.in.Snapshot.Devices {
		if device.OOBIP != nil && device.OOBIP.ID > 0 {
			if ip, ok := b.ips[device.OOBIP.ID]; ok {
				exclude(device.ID, ip)
			} else {
				excludedID[device.OOBIP.ID] = own(excludedID[device.OOBIP.ID], device.ID)
			}
		}
	}
	for _, ip := range b.in.Snapshot.IPAddresses {
		if ip.AssignedObjectType != netbox.ObjectTypeInterface {
			continue
		}
		if iface, ok := b.interfaces[ip.AssignedObjectID]; ok && iface.Device != nil && management(iface, ip) {
			exclude(iface.Device.ID, ip)
		}
	}
	// another reports whether a set of owners names a device other than the
	// server.
	another := func(owners map[int64]bool, server int64) bool {
		for owner := range owners {
			if owner != server {
				return true
			}
		}
		return false
	}
	// An IP recorded on more than one server is no one server's address: it
	// may be shared, such as a virtual IP, or a record may be wrong. Every
	// record on a server interface the snapshot keeps is counted, by its bare
	// IP, before anything below leaves a record out, so one server's
	// management, inactive or invalid record of an IP still keeps it off
	// another server. The snapshot keeps an inactive record only on a named
	// BMC interface; it drops a server's other inactive addresses at read.
	b.hostServers = map[netip.Addr]int{}
	onServers := map[netip.Addr]map[int64]bool{}
	for _, ip := range b.in.Snapshot.IPAddresses {
		device, _, ok := serverOf(ip)
		if !ok {
			continue
		}
		if addr, ok := parseAddress(strings.TrimSpace(ip.Address)); ok && !onServers[addr][device.ID] {
			onServers[addr] = own(onServers[addr], device.ID)
			b.hostServers[addr]++
		}
	}
	for _, ip := range b.in.Snapshot.IPAddresses {
		device, iface, ok := serverOf(ip)
		if !ok || !netbox.ActiveAddress(ip.Status) {
			continue
		}
		prefix, family, valid := hostPrefix(ip.Address)
		owners := excludedID[ip.ID]
		if valid {
			owners = maps.Clone(owners)
			for owner := range excludedIP[prefix.Addr()] {
				owners = own(owners, owner)
			}
		}
		if len(owners) > 0 {
			// A server's own management address on another of its
			// interfaces is the BMC's, and is left out without a note.
			if another(owners, device.ID) {
				dropped := ipRecord(ip.ID)
				if valid {
					dropped = prefix.String()
				}
				if !slices.Contains(b.hostManagement[device.ID], dropped) {
					b.hostManagement[device.ID] = append(b.hostManagement[device.ID], dropped)
				}
			}
			continue
		}
		if !valid {
			b.hostInvalid[device.ID] = append(b.hostInvalid[device.ID], ipRecord(ip.ID))
			continue
		}
		primary := family == fleet.AddressFamilyIPv4 && device.PrimaryIP4 != nil && device.PrimaryIP4.ID == ip.ID ||
			family == fleet.AddressFamilyIPv6 && device.PrimaryIP6 != nil && device.PrimaryIP6.ID == ip.ID
		address := fleet.DeviceAddress{Address: prefix.String(), Family: family, Primary: primary}
		if iface.Name != "" && len(iface.Name) <= maxInterfaceName {
			address.Interface = iface.Name
		}
		b.hostCandidates[device.ID] = append(b.hostCandidates[device.ID], hostCandidate{address, prefix.Addr()})
	}
}

// hostAddresses returns a server's Device.spec.addresses, and a note naming
// the addresses NetBox records that are left out; see hostAddressCandidates
// for what may be a host address. An address that is not one host address
// with its prefix length is left out, and so is another device's management
// address, an address NetBox records more than once on the device, since
// Fleet allows each address once, and an IP NetBox records on another server
// too. A device with more addresses than
// Fleet allows gets none: a truncated list would hide addresses without
// saying which.
func (b *builder) hostAddresses(device netbox.Device) ([]fleet.DeviceAddress, string) {
	found := b.hostCandidates[device.ID]
	count := map[string]int{}
	for _, c := range found {
		count[c.address.Address]++
	}
	var out []fleet.DeviceAddress
	var repeated, shared []string
	for _, c := range found {
		switch {
		case b.hostServers[c.addr] > 1:
			if !slices.Contains(shared, c.address.Address) {
				shared = append(shared, c.address.Address)
			}
		case count[c.address.Address] > 1:
			if !slices.Contains(repeated, c.address.Address) {
				repeated = append(repeated, c.address.Address)
			}
		default:
			out = append(out, c.address)
		}
	}
	// IPv4 before IPv6, then by address and prefix length.
	slices.SortFunc(out, func(x, y fleet.DeviceAddress) int {
		px, py := netip.MustParsePrefix(x.Address), netip.MustParsePrefix(y.Address)
		return cmp.Or(px.Addr().Compare(py.Addr()), cmp.Compare(px.Bits(), py.Bits()))
	})
	if len(out) > fleet.MaxDeviceAddresses {
		return nil, fmt.Sprintf("no host addresses: NetBox records %d, more than Fleet's limit of %d", len(out), fleet.MaxDeviceAddresses)
	}
	var notes []string
	if invalid := b.hostInvalid[device.ID]; len(invalid) > 0 {
		notes = append(notes, "not one host address with its prefix length: "+listed(invalid, 3))
	}
	if management := b.hostManagement[device.ID]; len(management) > 0 {
		notes = append(notes, "management address of another device: "+listed(slices.Sorted(slices.Values(management)), 3))
	}
	if len(repeated) > 0 {
		slices.Sort(repeated)
		notes = append(notes, "recorded more than once on the device: "+listed(repeated, 3))
	}
	if len(shared) > 0 {
		slices.Sort(shared)
		notes = append(notes, "recorded on another server too: "+listed(shared, 3))
	}
	if len(notes) > 0 {
		return out, "host address left out, " + strings.Join(notes, "; ")
	}
	return out, ""
}

func ipRecord(id int64) string {
	return strings.TrimPrefix(netbox.CollectionIPAddresses, "ipam/") + "-" + strconv.FormatInt(id, 10)
}

// hostPrefix reads a NetBox address as one host address with its prefix
// length, in Fleet's canonical CIDR form, and its family. It is false for an
// address without a prefix length, with a zone, IPv4-mapped IPv6, and for one
// that cannot be a host's own unicast address: unspecified, loopback,
// multicast, link-local, in a reserved IPv4 range, or the network or broadcast
// address of an IPv4 subnet larger than /31 or the subnet-router anycast
// address of an IPv6 subnet larger than /127.
func hostPrefix(raw string) (netip.Prefix, string, bool) {
	prefix, err := netip.ParsePrefix(strings.TrimSpace(raw))
	if err != nil {
		return netip.Prefix{}, "", false
	}
	addr := prefix.Addr()
	if addr.Is4In6() || addr.IsUnspecified() || addr.IsLoopback() || addr.IsMulticast() || addr.IsLinkLocalUnicast() {
		return netip.Prefix{}, "", false
	}
	network := prefix.Masked().Addr()
	if addr.Is4() {
		for _, reserved := range reservedIPv4 {
			if reserved.Contains(addr) {
				return netip.Prefix{}, "", false
			}
		}
		if prefix.Bits() <= 30 {
			bytes := network.As4()
			broadcast := binary.BigEndian.Uint32(bytes[:]) | (1<<(32-prefix.Bits()) - 1)
			binary.BigEndian.PutUint32(bytes[:], broadcast)
			if addr == network || addr == netip.AddrFrom4(bytes) {
				return netip.Prefix{}, "", false
			}
		}
		return prefix, fleet.AddressFamilyIPv4, true
	}
	if prefix.Bits() <= 126 && addr == network {
		return netip.Prefix{}, "", false
	}
	return prefix, fleet.AddressFamilyIPv6, true
}
