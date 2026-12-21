// SPDX-License-Identifier: AGPL-3.0-only

package plan_test

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/plan"
)

func TestExistingRecordKeepsItsNameWhateverItIs(t *testing.T) {
	// A record named before names were random keeps its name: it is found by
	// its labels, not by any rule that derives a name.
	objs := previous(t)
	for i := range objs {
		if k, _ := plan.KeyOf(&objs[i]); objs[i].GetKind() == fleet.KindRack && k.String() == "dcim/racks/100" {
			objs[i].SetName("legacy-rack-name")
		}
	}
	p := plan.Build(withExisting(input(t), objs...))
	rack := candidate(t, p, fleet.KindRack, "dcim/racks/100")
	if rack.Name != "legacy-rack-name" || rack.Action != plan.ActionUnchanged {
		t.Fatalf("rack %s %s/%s", rack.Name, rack.Action, rack.Reason)
	}
	// Records placed in it name it by that name.
	claim := candidate(t, p, fleet.KindDeviceClaim, "dcim/devices/1000")
	if field(t, claim, "placement", "rackRef", "name") != "legacy-rack-name" {
		t.Fatalf("claim placement %v", field(t, claim, "placement"))
	}
}

func TestReservedNameIsReusedAndNotMintedAgain(t *testing.T) {
	// A create whose response was lost: the name was reserved, and the record
	// is not observed.
	in := input(t)
	in.Reserved = []plan.Reservation{
		{Kind: fleet.KindRack, Source: "dcim/racks/100", Name: "k7m2x9q4ab"},
		{Kind: fleet.KindDeviceClaim, Source: "dcim/devices/1000", Name: "q2w3e4r5t6"},
	}
	p := plan.Build(in)
	rack := candidate(t, p, fleet.KindRack, "dcim/racks/100")
	claim := candidate(t, p, fleet.KindDeviceClaim, "dcim/devices/1000")
	if rack.Name != "k7m2x9q4ab" || rack.Action != plan.ActionCreate || claim.Name != "q2w3e4r5t6" {
		t.Fatalf("rack %s %s claim %s", rack.Name, rack.Action, claim.Name)
	}
	if field(t, candidate(t, p, fleet.KindDevice, "dcim/devices/1000"), "claimRef", "name") != "q2w3e4r5t6" {
		t.Fatal("the Device does not name its claim's reserved name")
	}
	for _, r := range append(p.Minted, p.Provisional...) {
		if r.Name == "k7m2x9q4ab" || r.Name == "q2w3e4r5t6" || (r.Kind == fleet.KindRack && r.Source == "dcim/racks/100") {
			t.Fatalf("minted %+v again", r)
		}
	}

	// The labelled record wins over a reservation of another name.
	objs := previous(t)
	in = withExisting(input(t), objs...)
	in.Reserved = []plan.Reservation{{Kind: fleet.KindRack, Source: "dcim/racks/100", Name: "k7m2x9q4ab"}}
	if rack := candidate(t, plan.Build(in), fleet.KindRack, "dcim/racks/100"); rack.Name != labelled(t, objs, fleet.KindRack, key(plan.TypeRack, "100")) || rack.Action != plan.ActionUnchanged {
		t.Fatalf("rack %s %s", rack.Name, rack.Action)
	}
}

func TestMintedNameAvoidsNamesInUse(t *testing.T) {
	in := input(t)
	other := object(fleet.KindRack, "a000000001", map[string]any{"displayName": "Another writer's rack", "facilityRef": map[string]any{"name": "example-premises-a"}}, nil)
	in = withExisting(in, other)
	in.Reserved = []plan.Reservation{{Kind: fleet.KindRack, Source: "dcim/racks/999", Name: "a000000002"}}
	// The generator returns a name another writer's Rack has, then a reserved
	// name, then one name twice.
	names := []string{"a000000001", "a000000002", "a000000003", "a000000003", "a000000004"}
	rest := sequence()
	in.NewName = func() string {
		if len(names) == 0 {
			return "z" + rest()[1:]
		}
		name := names[0]
		names = names[1:]
		return name
	}
	in.Snapshot.Racks = in.Snapshot.Racks[:1]
	in.Snapshot.Racks = append(in.Snapshot.Racks, in.Snapshot.Racks[0])
	in.Snapshot.Racks[1].ID, in.Snapshot.Racks[1].Name = 101, "Example Rack 02"
	p := plan.Build(in)
	if got := candidate(t, p, fleet.KindRack, "dcim/racks/100").Name; got != "a000000003" {
		t.Fatalf("first rack %s", got)
	}
	if got := candidate(t, p, fleet.KindRack, "dcim/racks/101").Name; got != "a000000004" {
		t.Fatalf("second rack %s", got)
	}
	if candidate(t, p, fleet.KindRack, "dcim/racks/100").Action != plan.ActionCreate {
		t.Fatalf("a minted name is not a conflict: %v", outcomes(p))
	}

	// A generator that only repeats names in use leaves the record unnamed,
	// never written.
	in = withExisting(input(t), other)
	in.NewName = func() string { return "a000000001" }
	if rack := candidate(t, plan.Build(in), fleet.KindRack, "dcim/racks/100"); rack.Action != plan.ActionUnresolved || rack.Reason != plan.ReasonNameUnavailable {
		t.Fatalf("rack %+v", rack)
	}
}

func TestReservationLimitDefersCreatesAndTheirDependents(t *testing.T) {
	all := plan.Build(input(t))
	in := input(t)
	in.ReservationLimit = 3
	in.Reserved = []plan.Reservation{{Kind: fleet.KindRack, Source: "dcim/racks/999", Name: "k7m2x9q4ab"}}
	p := plan.Build(in)
	if len(p.Minted) > 2 {
		t.Fatalf("minted %d names with room for 2", len(p.Minted))
	}
	if p.Count(plan.ActionCreate) != len(p.Minted) || p.Count(plan.ActionCreate) == 0 {
		t.Fatalf("%d creates, %d minted", p.Count(plan.ActionCreate), len(p.Minted))
	}
	deferred := 0
	for _, c := range p.Candidates {
		if c.Reason == plan.ReasonNameReservationLimit {
			deferred++
			if c.Action != plan.ActionUnresolved || !strings.Contains(c.Message, "at most 3") {
				t.Fatalf("%+v", c)
			}
		}
	}
	if deferred == 0 || deferred+p.Count(plan.ActionCreate) > all.Count(plan.ActionCreate) {
		t.Fatalf("deferred %d, created %d of %d", deferred, p.Count(plan.ActionCreate), all.Count(plan.ActionCreate))
	}
	// A deferred record's dependents are blocked, never written against a
	// name that is not reserved.
	for _, c := range p.Candidates {
		if c.Action != plan.ActionCreate {
			continue
		}
		for _, dep := range c.DependsOn {
			for _, d := range p.Candidates {
				if d.Key() == dep && d.Action != plan.ActionCreate && d.Action != plan.ActionUnchanged && d.Action != plan.ActionUpdate {
					t.Fatalf("%s is created but its dependency %s is %s", c.Key(), dep, d.Action)
				}
			}
		}
	}
}

func TestReservationsAreDroppedOnlyOnceObserved(t *testing.T) {
	labels := key(plan.TypeRack, "100").Labels()
	reserved := []plan.Reservation{
		{Kind: fleet.KindRack, Source: "dcim/racks/100", Name: "k7m2x9q4ab"},
		{Kind: fleet.KindDeviceClaim, Source: "dcim/devices/1000", Name: "q2w3e4r5t6"},
	}
	cases := map[string]struct {
		existing plan.Existing
		kept     int
	}{
		"absent":                                {plan.Existing{}, 2},
		"the name without this source's labels": {plan.Existing{fleet.KindRack: {object(fleet.KindRack, "k7m2x9q4ab", map[string]any{}, nil)}}, 2},
		"the labels under another name":         {plan.Existing{fleet.KindRack: {object(fleet.KindRack, "legacy-rack-name", map[string]any{}, labels)}}, 2},
		"another kind with the name and labels": {plan.Existing{fleet.KindDevice: {object(fleet.KindDevice, "k7m2x9q4ab", map[string]any{}, labels)}}, 2},
		"another source's labels": {plan.Existing{fleet.KindRack: {object(fleet.KindRack, "k7m2x9q4ab", map[string]any{},
			plan.SourceKey{Source: "another-netbox", Type: plan.TypeRack, ID: "100"}.Labels())}}, 2},
		"observed": {plan.Existing{fleet.KindRack: {object(fleet.KindRack, "k7m2x9q4ab", map[string]any{}, labels)}}, 1},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := plan.Unobserved(reserved, system, tc.existing)
			if len(got) != tc.kept {
				t.Fatalf("kept %v", got)
			}
			if tc.kept == 1 && got[0].Name != "q2w3e4r5t6" {
				t.Fatalf("kept %v", got)
			}
		})
	}
}

func TestReservationsMergeSortedOncePerRecord(t *testing.T) {
	got := plan.MergeReservations(
		[]plan.Reservation{{Kind: fleet.KindRack, Source: "dcim/racks/101", Name: "b000000000"}, {Kind: fleet.KindDevice, Source: "dcim/devices/1", Name: "c000000000"}},
		[]plan.Reservation{{Kind: fleet.KindRack, Source: "dcim/racks/101", Name: "d000000000"}, {Kind: fleet.KindCable, Source: "dcim/cables/1", Name: "e000000000"}},
	)
	want := []plan.Reservation{
		{Kind: fleet.KindCable, Source: "dcim/cables/1", Name: "e000000000"},
		{Kind: fleet.KindDevice, Source: "dcim/devices/1", Name: "c000000000"},
		{Kind: fleet.KindRack, Source: "dcim/racks/101", Name: "b000000000"},
	}
	if !equalJSON(got, want) {
		t.Fatalf("%v", got)
	}
}

// A plan built again from what the first wrote, with its names reserved,
// mints nothing: the shared write path checks its writes this way.
func TestRebuildAfterWritesMintsNothing(t *testing.T) {
	in := input(t)
	first := plan.Build(in)
	var written []unstructured.Unstructured
	for _, c := range first.Candidates {
		if c.Action == plan.ActionCreate && c.Kind != fleet.KindCable {
			written = append(written, *applied(c.Object.DeepCopy()))
		}
	}
	again := withExisting(reserved(input(t), first), written...)
	again.NewName = func() string {
		t.Fatal("the rebuild minted a name")
		return ""
	}
	p := plan.Build(again)
	if len(p.Minted)+len(p.Provisional) != 0 {
		t.Fatalf("minted %v %v", p.Minted, p.Provisional)
	}
	for _, c := range p.Candidates {
		if want := candidate(t, first, c.Kind, c.Source).Name; c.Name != want {
			t.Fatalf("%s renamed from %s", c.Key(), want)
		}
	}
	// What remains to create is only what the first plan did not write, under
	// the name it reserved.
	if p.Count(plan.ActionCreate) == 0 {
		t.Fatal("cables were not left to create")
	}
	for _, c := range p.Candidates {
		if c.Action == plan.ActionCreate && c.Kind != fleet.KindCable {
			t.Fatalf("%s is created again", c.Key())
		}
	}
}
