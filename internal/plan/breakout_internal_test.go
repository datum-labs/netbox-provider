// SPDX-License-Identifier: AGPL-3.0-only

package plan

import "testing"

func TestSlashLaneNames(t *testing.T) {
	for name, want := range map[string]breakout{
		"Ethernet1/2":   {port: "Ethernet1/1", lane: 2},
		"Ethernet32/8":  {port: "Ethernet32/1", lane: 8},
		"Ethernet1/1":   {},
		"Ethernet1/9":   {},
		"Ethernet1":     {},
		"Ethernet3/1/2": {},
		"Ethernet0/2":   {},
		"Management1/2": {},
		"Port-Channel2": {},
	} {
		port, lane, ok := slashLane(name)
		if ok != (want.port != "") || port != want.port || lane != want.lane {
			t.Errorf("slashLane(%q) = %q, %d, %v; want %q, %d", name, port, lane, ok, want.port, want.lane)
		}
	}
}
