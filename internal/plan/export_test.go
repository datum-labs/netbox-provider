// SPDX-License-Identifier: AGPL-3.0-only

package plan

import "go.miloapis.com/netbox-provider/internal/netbox"

// BMCEndpoint exposes bmcEndpoint to the external tests.
func BMCEndpoint(device netbox.Device, onInterfaces []netbox.IPAddress, ips map[int64]netbox.IPAddress, vrfs map[int64]bool) (string, string) {
	endpoint, problem, _ := bmcEndpoint(device, onInterfaces, ips, vrfs)
	return endpoint, problem
}

// EndpointKey exposes endpointKey to the external tests.
var EndpointKey = endpointKey
