// SPDX-License-Identifier: AGPL-3.0-only

package plan_test

import (
	"testing"

	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/plan"
)

func TestBMCEndpointChangeIsPlanned(t *testing.T) {
	setAddress := func(in plan.Input, address string) {
		for i := range in.Snapshot.IPAddresses {
			if in.Snapshot.IPAddresses[i].ID == device(in, 1000).OOBIP.ID {
				in.Snapshot.IPAddresses[i].Address = address
			}
		}
	}
	in := input(t)
	first := plan.Build(in)
	written := candidate(t, first, fleet.KindDevice, "dcim/devices/1000")
	if written.BMCChange != nil {
		t.Fatalf("a first write is a change: %+v", written.BMCChange)
	}
	existing := *appliedWhole(written.Object.DeepCopy())

	in = withExisting(reserved(input(t), first), existing)
	if c := candidate(t, plan.Build(in), fleet.KindDevice, "dcim/devices/1000"); c.BMCChange != nil {
		t.Errorf("an unchanged endpoint is a change: %s %+v", c.Action, c.BMCChange)
	}

	in = withExisting(reserved(input(t), first), existing)
	setAddress(in, "192.0.2.20/24")
	c := candidate(t, plan.Build(in), fleet.KindDevice, "dcim/devices/1000")
	if c.Action != plan.ActionUpdate || c.BMCChange == nil || *c.BMCChange != (plan.EndpointChange{From: "https://192.0.2.10:443", To: "https://192.0.2.20:443"}) {
		t.Errorf("action %s change %+v", c.Action, c.BMCChange)
	}

	in = withExisting(reserved(input(t), first), existing)
	device(in, 1000).OOBIP = nil
	c = candidate(t, plan.Build(in), fleet.KindDevice, "dcim/devices/1000")
	if c.Action != plan.ActionUpdate || c.BMCChange == nil || *c.BMCChange != (plan.EndpointChange{From: "https://192.0.2.10:443"}) {
		t.Errorf("removed endpoint: action %s change %+v", c.Action, c.BMCChange)
	}
}
