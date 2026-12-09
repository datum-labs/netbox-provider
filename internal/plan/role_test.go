package plan_test

import (
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	netboxv1alpha1 "go.miloapis.com/netbox-provider/api/v1alpha1"
	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/netbox"
	"go.miloapis.com/netbox-provider/internal/plan"
)

// Fixture device types: 500 is the server model of mapped devices 1000,
// 1001, 1002 and 1006 (and of 1004, which the mapping does not list), 503
// the switch of 1007, and 504 the PDU of 1008.
const (
	serverType = "dcim/device-types/500"
	switchType = "dcim/device-types/503"
	pduType    = "dcim/device-types/504"
)

func roleMapping() []netboxv1alpha1.RoleMapping {
	return []netboxv1alpha1.RoleMapping{
		{RoleSlugs: []string{"server"}, Role: netboxv1alpha1.FleetDeviceRoleServer},
		{RoleSlugs: []string{"switch", "router"}, Role: netboxv1alpha1.FleetDeviceRoleNetwork},
	}
}

func setRole(in plan.Input, id int64, slug string) {
	for i := range in.Snapshot.Devices {
		if in.Snapshot.Devices[i].ID == id {
			if slug == "" {
				in.Snapshot.Devices[i].Role = nil
			} else {
				in.Snapshot.Devices[i].Role = &netbox.SlugRef{Slug: slug}
			}
		}
	}
}

func class(t *testing.T, p *plan.Plan, source string) any {
	t.Helper()
	return spec(candidate(t, p, fleet.KindDeviceType, source))["class"]
}

func function(t *testing.T, p *plan.Plan, id string) any {
	t.Helper()
	return spec(candidate(t, p, fleet.KindDevice, "dcim/devices/"+id))["function"]
}

// TestNoRoleMappingWritesNothing pins that functions and classes are
// opt-in: without reviewed role rules nothing is written or counted.
func TestNoRoleMappingWritesNothing(t *testing.T) {
	p := plan.Build(input(t))
	for _, c := range p.Candidates {
		if spec(c)["function"] != nil || spec(c)["class"] != nil {
			t.Errorf("%s has a function or class without a role mapping", c.Key())
		}
	}
	if p.UnmappedRoles != nil || p.ClassConflicts != nil {
		t.Errorf("UnmappedRoles = %v, ClassConflicts = %v without a role mapping", p.UnmappedRoles, p.ClassConflicts)
	}
}

func TestRolesMapToDeviceFunctionsAndAgreeingClasses(t *testing.T) {
	in := input(t)
	in.Mapping.Roles = roleMapping()
	// 1004 is not a mapped device, so its role does not count.
	setRole(in, 1004, "pdu")
	p := plan.Build(in)
	for id, want := range map[string]any{"1000": "server", "1002": "server", "1007": "network", "1008": nil} {
		if got := function(t, p, id); got != want {
			t.Errorf("device %s function = %v, want %v", id, got, want)
		}
	}
	if got := class(t, p, serverType); got != "server" {
		t.Errorf("server model class = %v, want server: its four mapped devices agree", got)
	}
	if got := class(t, p, switchType); got != "network" {
		t.Errorf("switch model class = %v, want network", got)
	}
	// The mapping lists no rule for "pdu", so neither is guessed.
	if got := class(t, p, pduType); got != nil {
		t.Errorf("PDU model class = %v, want none", got)
	}
	if !reflect.DeepEqual(p.UnmappedRoles, map[string]int{"pdu": 1}) || len(p.ClassConflicts) != 0 {
		t.Errorf("UnmappedRoles = %v, ClassConflicts = %v; want one PDU Device unmapped", p.UnmappedRoles, p.ClassConflicts)
	}
	if m := candidate(t, p, fleet.KindDevice, "dcim/devices/1008").Message; !strings.Contains(m, `NetBox role "pdu" no Fleet function`) {
		t.Errorf("PDU Device message %q does not say why it has no function", m)
	}
	if m := candidate(t, p, fleet.KindDeviceType, pduType).Message; !strings.Contains(m, "no class") {
		t.Errorf("PDU model message %q does not say why it has no class", m)
	}
}

// TestDevicesOfOneModelDeployedDifferently pins the reason for the split:
// each Device keeps its own function, and the model gets no class, listed as
// a conflict.
func TestDevicesOfOneModelDeployedDifferently(t *testing.T) {
	in := input(t)
	in.Mapping.Roles = roleMapping()
	setRole(in, 1002, "router")
	p := plan.Build(in)
	if got := function(t, p, "1002"); got != "network" {
		t.Errorf("router device function = %v, want network", got)
	}
	if got := function(t, p, "1000"); got != "server" {
		t.Errorf("server device function = %v, want server", got)
	}
	if got := class(t, p, serverType); got != nil {
		t.Errorf("model class = %v, want none: its devices disagree", got)
	}
	name := candidate(t, p, fleet.KindDeviceType, serverType).Name
	if want := map[string][]string{name: {"network", "server"}}; !reflect.DeepEqual(p.ClassConflicts, want) {
		t.Errorf("ClassConflicts = %v, want %v", p.ClassConflicts, want)
	}
	if m := candidate(t, p, fleet.KindDeviceType, serverType).Message; !strings.Contains(m, "different functions: network, server") {
		t.Errorf("model message %q does not name the conflict", m)
	}
}

// TestOneUnmappedDeviceLeavesItsTypeUnclassified pins that a model gets a
// class only when every mapped device agrees: one device with no NetBox role
// leaves it unset, while the others keep their functions.
func TestOneUnmappedDeviceLeavesItsTypeUnclassified(t *testing.T) {
	in := input(t)
	in.Mapping.Roles = roleMapping()
	setRole(in, 1002, "")
	p := plan.Build(in)
	if got := class(t, p, serverType); got != nil {
		t.Errorf("server model class = %v, want none", got)
	}
	if got := function(t, p, "1000"); got != "server" {
		t.Errorf("device 1000 function = %v, want server", got)
	}
	if got := function(t, p, "1002"); got != nil {
		t.Errorf("roleless device function = %v, want none", got)
	}
	if p.UnmappedRoles[""] != 1 || len(p.ClassConflicts) != 0 {
		t.Errorf("UnmappedRoles = %v, ClassConflicts = %v; want the roleless Device counted", p.UnmappedRoles, p.ClassConflicts)
	}
}

// TestQuarantinedDeviceIsNotCounted pins that only Devices the plan writes or
// keeps are counted: one blocked by another writer's record of the same name
// is reported by its own outcome.
func TestQuarantinedDeviceIsNotCounted(t *testing.T) {
	in := input(t)
	in.Mapping.Roles = roleMapping()
	other := &unstructured.Unstructured{}
	other.SetGroupVersionKind(fleet.GVK(fleet.KindDevice))
	other.SetNamespace("inventory")
	other.SetName(plan.Name(key(plan.TypeDevice, "1008"), fleet.KindDevice))
	in.Existing[fleet.KindDevice] = append(in.Existing[fleet.KindDevice], *other)
	p := plan.Build(in)
	if a := candidate(t, p, fleet.KindDevice, "dcim/devices/1008").Action; a != plan.ActionQuarantined {
		t.Fatalf("PDU Device action = %s, want Quarantined", a)
	}
	if n, ok := p.UnmappedRoles["pdu"]; ok {
		t.Errorf("UnmappedRoles counts %d quarantined PDU Device(s)", n)
	}
}
