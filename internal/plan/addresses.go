// SPDX-License-Identifier: AGPL-3.0-only

package plan

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/netbox"
)

// hostAddresses returns a server's Device.spec.addresses, and a note naming
// the addresses NetBox records that are left out. A host address is an active
// NetBox address assigned to any interface of the device, physical or not, so
// an address on a bond or a VLAN is one. The device's out-of-band IP and the
// addresses on its BMC interfaces are the BMC's, not the host's, and are never
// host addresses, nor is another record of the same IP. The primary flag
// follows the device's primary_ip4 and primary_ip6. An address that is not
// one host address with its prefix length is left out, and so is an address
// NetBox records more than once on the device, since Fleet allows each
// address once. A device with more addresses than Fleet allows gets none: a
// truncated list would hide addresses without saying which.
func (b *builder) hostAddresses(device netbox.Device) ([]fleet.DeviceAddress, string) {
	type candidate struct {
		address fleet.DeviceAddress
		prefix  netip.Prefix
	}
	excludedIP := map[netip.Addr]bool{}
	excludedID := map[int64]bool{}
	if device.OOBIP != nil && device.OOBIP.ID > 0 {
		excludedID[device.OOBIP.ID] = true
	}
	for _, ip := range b.bmcInterfaceIPs[device.ID] {
		excludedID[ip.ID] = true
	}
	for id := range excludedID {
		if addr, ok := parseAddress(b.ips[id].Address); ok {
			excludedIP[addr] = true
		}
	}
	var found []candidate
	var invalid []string
	count := map[string]int{}
	for _, ip := range b.in.Snapshot.IPAddresses {
		if ip.AssignedObjectType != netbox.ObjectTypeInterface || excludedID[ip.ID] || !netbox.ActiveAddress(ip.Status) {
			continue
		}
		iface, ok := b.interfaces[ip.AssignedObjectID]
		if !ok || iface.Device == nil || iface.Device.ID != device.ID {
			continue
		}
		if _, bmc := b.bmcInterfaces[iface.ID]; bmc {
			continue
		}
		prefix, family, ok := hostPrefix(ip.Address)
		if !ok {
			invalid = append(invalid, ipRecord(ip.ID))
			continue
		}
		if excludedIP[prefix.Addr()] {
			continue
		}
		primary := family == fleet.AddressFamilyIPv4 && device.PrimaryIP4 != nil && device.PrimaryIP4.ID == ip.ID ||
			family == fleet.AddressFamilyIPv6 && device.PrimaryIP6 != nil && device.PrimaryIP6.ID == ip.ID
		address := fleet.DeviceAddress{Address: prefix.String(), Family: family, Primary: primary}
		if iface.Name != "" && len(iface.Name) <= maxInterfaceName {
			address.Interface = iface.Name
		}
		count[address.Address]++
		found = append(found, candidate{address, prefix})
	}
	var out []fleet.DeviceAddress
	var repeated []string
	for _, c := range found {
		if count[c.address.Address] > 1 {
			if !slices.Contains(repeated, c.address.Address) {
				repeated = append(repeated, c.address.Address)
			}
			continue
		}
		out = append(out, c.address)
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
	if len(invalid) > 0 {
		notes = append(notes, "not one host address with its prefix length: "+listed(invalid, 3))
	}
	if len(repeated) > 0 {
		slices.Sort(repeated)
		notes = append(notes, "recorded more than once on the device: "+listed(repeated, 3))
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
