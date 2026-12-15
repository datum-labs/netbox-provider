// SPDX-License-Identifier: AGPL-3.0-only

package plan_test

import (
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/netbox"
	"go.miloapis.com/netbox-provider/internal/plan"
)

func TestModelKey(t *testing.T) {
	for _, tc := range []struct{ slug, model, want string }{
		{"example-1u", "Example 1U Server", "example-1u"},
		{"", "Example 1U Server", "example-1u-server"},
		{"example_1u", "", "example-1u"},
		{"", "  DCS-7050CX3-32S-R  ", "dcs-7050cx3-32s-r"},
		{"", "Model/Rev.2 (EU)", "model-rev-2-eu"},
		{"", "Ünïcode Box", "n-code-box"},
		{"", "---", ""},
	} {
		if got := plan.ModelKey(tc.slug, tc.model); got != tc.want {
			t.Errorf("ModelKey(%q, %q) = %q, want %q", tc.slug, tc.model, got, tc.want)
		}
	}
}

func TestCatalogRecordsAndDeviceTypeRefs(t *testing.T) {
	p := plan.Build(input(t))
	manufacturer := candidate(t, p, fleet.KindManufacturer, "dcim/manufacturers/50")
	if !equalJSON(spec(manufacturer), map[string]any{"displayName": "Example Vendor", "canonicalName": "Example Vendor"}) {
		t.Errorf("manufacturer %v", spec(manufacturer))
	}
	server := candidate(t, p, fleet.KindDeviceType, "dcim/device-types/500")
	want := map[string]any{
		"displayName":     "Example 1U Server",
		"manufacturerRef": map[string]any{"name": manufacturer.Name},
		"model":           "example-1u",
		"modelShape":      map[string]any{"heightUnits": float64(1), "fullDepth": true},
		"componentTemplates": []any{
			map[string]any{"id": "interface-templates-700", "name": "eth0", "type": "NetworkPort", "connector": "1000base-t"},
			map[string]any{"id": "interface-templates-701", "name": "eth1", "type": "NetworkPort", "connector": "25gbase-x-sfp28"},
			map[string]any{"id": "power-port-templates-710", "name": "PSU1", "type": "PowerInlet", "connector": "iec-60320-c14"},
		},
	}
	if !equalJSON(spec(server), want) {
		t.Errorf("device type %v", spec(server))
	}
	if !equalJSON(field(t, candidate(t, p, fleet.KindDeviceType, "dcim/device-types/503"), "componentTemplates"),
		[]any{map[string]any{"id": "rear-port-templates-720", "name": "rear1", "type": "RearPort", "connector": "mpo", "positions": float64(2)}}) {
		t.Error("rear port template positions")
	}
	if hasCandidate(p, fleet.KindManufacturer, "dcim/manufacturers/51") || hasCandidate(p, fleet.KindDeviceType, "dcim/device-types/502") {
		t.Error("the type of an excluded device was imported")
	}
	for _, source := range []string{"dcim/devices/1000", "dcim/devices/1002"} {
		d := candidate(t, p, fleet.KindDevice, source)
		if field(t, d, "deviceTypeRef", "name") != server.Name {
			t.Errorf("%s deviceTypeRef %v", source, field(t, d, "deviceTypeRef"))
		}
		found := false
		for _, dep := range d.DependsOn {
			found = found || dep == server.Key()
		}
		if !found {
			t.Errorf("%s does not wait for its DeviceType: %v", source, d.DependsOn)
		}
	}
	if field(t, candidate(t, p, fleet.KindDevice, "dcim/devices/1002"), "identity", "unidentified") != true {
		t.Fatal("an unidentified Device carries a deviceTypeRef too")
	}
	// Every claim names its Device's type and waits for it: Fleet refuses a
	// claim whose DeviceType does not exist. A claim-only device, whose
	// Device is deferred, names it too.
	for _, source := range []string{"dcim/devices/1000", "dcim/devices/1001", "dcim/devices/1002"} {
		c := candidate(t, p, fleet.KindDeviceClaim, source)
		if c.Action != plan.ActionCreate || field(t, c, "deviceTypeRef", "name") != server.Name || !slices.Contains(c.DependsOn, server.Key()) {
			t.Errorf("%s claim %+v ref %v", source, c, field(t, c, "deviceTypeRef"))
		}
		if c.Object.GetAnnotations()[plan.AnnotationAppliedDigest] != plan.AppliedDigest(c.Object) {
			t.Errorf("%s claim digest does not cover its deviceTypeRef", source)
		}
	}
}

// unnamedType asserts that a device whose type has no usable DeviceType gets
// neither a claim nor a Device.
func unnamedType(t *testing.T, p *plan.Plan, source, cause string) {
	t.Helper()
	c := candidate(t, p, fleet.KindDeviceClaim, source)
	if c.Action != plan.ActionUnresolved || c.Reason != plan.ReasonDeviceTypeUnavailable || !strings.Contains(c.Message, cause) || field(t, c, "deviceTypeRef") != nil {
		t.Fatalf("claim %+v", c)
	}
	d := candidate(t, p, fleet.KindDevice, source)
	if d.Action != plan.ActionUnresolved || d.Reason != plan.ReasonDependencyBlocked || !strings.Contains(d.Message, plan.ReasonDeviceTypeUnavailable) {
		t.Fatalf("device %+v", d)
	}
}

func TestModelKeyCollisionsAreQuarantined(t *testing.T) {
	in := input(t)
	in.Snapshot.DeviceTypes = append(in.Snapshot.DeviceTypes, netbox.DeviceType{ID: 505, Model: "Example 1U Server rev B", Slug: "example_1u", Manufacturer: &netbox.NamedRef{ID: 50, Name: "Example Vendor"}})
	device(in, 1008).DeviceType = &netbox.Ref{ID: 505}
	p := plan.Build(in)
	for _, source := range []string{"dcim/device-types/500", "dcim/device-types/505"} {
		c := candidate(t, p, fleet.KindDeviceType, source)
		if c.Action != plan.ActionQuarantined || c.Reason != plan.ReasonModelKeyCollision ||
			!strings.Contains(c.Message, "dcim/device-types/500") || !strings.Contains(c.Message, "dcim/device-types/505") {
			t.Fatalf("%s %+v", source, c)
		}
	}
	// A claim must name a DeviceType, so a device of a quarantined type is
	// not written.
	unnamedType(t, p, "dcim/devices/1000", "DeviceType/"+candidate(t, p, fleet.KindDeviceType, "dcim/device-types/500").Name+" is not written: "+plan.ReasonModelKeyCollision)
}

func TestInvalidManufacturerNamesAreUnresolved(t *testing.T) {
	for _, name := range []string{" Leading space", "Trailing space ", "Ünïcode", strings.Repeat("x", 254), ""} {
		in := input(t)
		in.Snapshot.Manufacturers[0].Name = name
		got := outcomes(plan.Build(in))
		if got["record dcim/manufacturers/50"].reason != plan.ReasonCanonicalNameInvalid || got["record dcim/device-types/500"].reason != plan.ReasonDependencyBlocked {
			t.Errorf("%q: %+v %+v", name, got["record dcim/manufacturers/50"], got["record dcim/device-types/500"])
		}
		unnamedType(t, plan.Build(in), "dcim/devices/1000", "dcim/device-types/500 is not planned")
	}
}

func TestImmutableCatalogChangesAreQuarantined(t *testing.T) {
	// The device type moved to another manufacturer in NetBox. Devices of
	// that type then also change identity, so they are held as well.
	in := input(t)
	in.Snapshot.Manufacturers = append(in.Snapshot.Manufacturers, netbox.Manufacturer{ID: 52, Name: "Example Other Vendor"})
	for i := range in.Snapshot.DeviceTypes {
		if in.Snapshot.DeviceTypes[i].ID == 500 {
			in.Snapshot.DeviceTypes[i].Manufacturer = &netbox.NamedRef{ID: 52}
		}
	}
	c := candidate(t, plan.Build(withExisting(in, previous(t)...)), fleet.KindDeviceType, "dcim/device-types/500")
	if c.Action != plan.ActionQuarantined || c.Reason != plan.ReasonImmutableChanged || !strings.Contains(c.Message, "manufacturerRef immutable") {
		t.Fatalf("%+v", c)
	}

	// A device moved to another device type in NetBox keeps its reference.
	// The new type has the same manufacturer and model, so the Device's own
	// identity is unchanged and only the catalog reference would move.
	in = input(t)
	in.Snapshot.DeviceTypes = append(in.Snapshot.DeviceTypes, netbox.DeviceType{ID: 506, Model: "Example 1U Server", Slug: "example-1u-v2", Manufacturer: &netbox.NamedRef{ID: 50, Name: "Example Vendor"}})
	device(in, 1000).DeviceType = &netbox.Ref{ID: 506}
	p := plan.Build(withExisting(in, previous(t)...))
	d := candidate(t, p, fleet.KindDevice, "dcim/devices/1000")
	original := candidate(t, plan.Build(input(t)), fleet.KindDeviceType, "dcim/device-types/500").Name
	if d.Action != plan.ActionQuarantined || d.Reason != plan.ReasonImmutableChanged || !strings.Contains(d.Message, "never removes or rebinds") ||
		field(t, d, "deviceTypeRef", "name") != original {
		t.Fatalf("%+v ref %v", d, field(t, d, "deviceTypeRef"))
	}
	// Its claim keeps naming the type the Device names, so Fleet still
	// matches the Device to its slot.
	if c := candidate(t, p, fleet.KindDeviceClaim, "dcim/devices/1000"); c.Action != plan.ActionUnchanged || field(t, c, "deviceTypeRef", "name") != original {
		t.Fatalf("claim %+v ref %v", c, field(t, c, "deviceTypeRef"))
	}
}

func TestClaimWithoutADeviceFollowsItsNetBoxType(t *testing.T) {
	// A planned slot has a claim and no Device yet. NetBox moves it to
	// another type: Fleet lets a claim's deviceTypeRef change, so the claim
	// is updated to name the new type, after that type is written.
	planned := input(t)
	device(planned, 1000).Serial, device(planned, 1000).Status = "", &netbox.Choice{Value: "planned"}
	var objs []unstructured.Unstructured
	for _, c := range plan.Build(planned).Candidates {
		if c.Kind != fleet.KindDevice || c.Source != "dcim/devices/1000" {
			objs = append(objs, *applied(c.Object.DeepCopy()))
		}
	}
	planned.Snapshot.DeviceTypes = append(planned.Snapshot.DeviceTypes, netbox.DeviceType{ID: 506, Model: "Example 1U Server v2", Slug: "example-1u-v2", Manufacturer: &netbox.NamedRef{ID: 50, Name: "Example Vendor"}})
	device(planned, 1000).DeviceType = &netbox.Ref{ID: 506}
	p := plan.Build(withExisting(planned, objs...))
	moved := candidate(t, p, fleet.KindDeviceType, "dcim/device-types/506")
	c := candidate(t, p, fleet.KindDeviceClaim, "dcim/devices/1000")
	if moved.Action != plan.ActionCreate || c.Action != plan.ActionUpdate || field(t, c, "deviceTypeRef", "name") != moved.Name || !slices.Contains(c.DependsOn, moved.Key()) {
		t.Fatalf("claim %+v ref %v", c, field(t, c, "deviceTypeRef"))
	}
}

func TestOperatorWrittenCatalogRecordsAreNeverAdopted(t *testing.T) {
	// An operator's Manufacturer with the same canonical name, ignoring case.
	operator := object(fleet.KindManufacturer, "operator-vendor", map[string]any{"displayName": "Example Vendor", "canonicalName": "EXAMPLE VENDOR"}, nil)
	p := plan.Build(withExisting(input(t), operator))
	m := candidate(t, p, fleet.KindManufacturer, "dcim/manufacturers/50")
	if m.Action != plan.ActionQuarantined || m.Reason != plan.ReasonCatalogDuplicate || !strings.Contains(m.Message, "operator-vendor") {
		t.Fatalf("manufacturer %+v", m)
	}
	if got := outcomes(p)["DeviceType dcim/device-types/500"]; got.reason != plan.ReasonDependencyBlocked {
		t.Fatalf("device type %+v", got)
	}
	unnamedType(t, p, "dcim/devices/1000", m.Key()+" is not written: "+plan.ReasonCatalogDuplicate)

	// An operator's DeviceType for the same manufacturer and model.
	objs := previous(t)
	var manufacturerName string
	for _, o := range objs {
		if o.GetKind() == fleet.KindManufacturer {
			manufacturerName = o.GetName()
		}
	}
	var kept []unstructured.Unstructured
	for _, o := range objs {
		if o.GetKind() != fleet.KindDeviceType {
			kept = append(kept, o)
		}
	}
	operatorType := object(fleet.KindDeviceType, "operator-1u", map[string]any{
		"displayName": "Example 1U", "manufacturerRef": map[string]any{"name": manufacturerName}, "model": "example-1u",
	}, nil)
	c := candidate(t, plan.Build(withExisting(input(t), append(kept, operatorType)...)), fleet.KindDeviceType, "dcim/device-types/500")
	if c.Action != plan.ActionQuarantined || c.Reason != plan.ReasonCatalogDuplicate || !strings.Contains(c.Message, "operator-1u") {
		t.Fatalf("device type %+v", c)
	}

	// The operator's model is normalized with the same rule as ours.
	unnormalized := operatorType.DeepCopy()
	_ = unstructured.SetNestedField(unnormalized.Object, "Example_1U", "spec", "model")
	c = candidate(t, plan.Build(withExisting(input(t), append(kept, *unnormalized)...)), fleet.KindDeviceType, "dcim/device-types/500")
	if c.Action != plan.ActionQuarantined || c.Reason != plan.ReasonCatalogDuplicate {
		t.Fatalf("unnormalized operator model %+v", c)
	}

	// An operator's Manufacturer that lists our canonical name as an alias.
	aliased := object(fleet.KindManufacturer, "operator-aliased", map[string]any{
		"displayName": "Vendor Holdings", "canonicalName": "Vendor Holdings", "aliases": []any{"Holdings", "example VENDOR"},
	}, nil)
	m = candidate(t, plan.Build(withExisting(input(t), aliased)), fleet.KindManufacturer, "dcim/manufacturers/50")
	if m.Action != plan.ActionQuarantined || m.Reason != plan.ReasonCatalogDuplicate || !strings.Contains(m.Message, "operator-aliased") {
		t.Fatalf("aliased manufacturer %+v", m)
	}
}

func TestManufacturersDifferingOnlyInCaseAreQuarantined(t *testing.T) {
	in := input(t)
	in.Snapshot.Manufacturers = append(in.Snapshot.Manufacturers, netbox.Manufacturer{ID: 52, Name: "EXAMPLE VENDOR"})
	for i := range in.Snapshot.DeviceTypes {
		if in.Snapshot.DeviceTypes[i].ID == 504 {
			in.Snapshot.DeviceTypes[i].Manufacturer = &netbox.NamedRef{ID: 52, Name: "EXAMPLE VENDOR"}
		}
	}
	p := plan.Build(in)
	for _, source := range []string{"dcim/manufacturers/50", "dcim/manufacturers/52"} {
		c := candidate(t, p, fleet.KindManufacturer, source)
		if c.Action != plan.ActionQuarantined || c.Reason != plan.ReasonCanonicalNameCollision ||
			!strings.Contains(c.Message, "dcim/manufacturers/50") || !strings.Contains(c.Message, "dcim/manufacturers/52") {
			t.Fatalf("%s %+v", source, c)
		}
	}
	for _, source := range []string{"dcim/device-types/500", "dcim/device-types/504"} {
		if got := outcomes(p)["DeviceType "+source]; got.reason != plan.ReasonDependencyBlocked {
			t.Errorf("%s %+v", source, got)
		}
	}
}

func TestDuplicatesAppearingAfterOursQuarantineOurs(t *testing.T) {
	ours := plan.Build(input(t))
	manufacturer := candidate(t, ours, fleet.KindManufacturer, "dcim/manufacturers/50").Name
	server := candidate(t, ours, fleet.KindDeviceType, "dcim/device-types/500").Name

	// An operator adds a Manufacturer after ours was written.
	operator := object(fleet.KindManufacturer, "operator-vendor", map[string]any{"displayName": "Example Vendor", "canonicalName": "example vendor"}, nil)
	p := plan.Build(withExisting(input(t), append(previous(t), operator)...))
	m := candidate(t, p, fleet.KindManufacturer, "dcim/manufacturers/50")
	if m.Action != plan.ActionQuarantined || m.Reason != plan.ReasonCatalogDuplicate ||
		!strings.Contains(m.Message, "operator-vendor") || !strings.Contains(m.Message, manufacturer) {
		t.Fatalf("manufacturer %+v", m)
	}
	// Our DeviceType needs no write, so nothing is applied to it either.
	if got := candidate(t, p, fleet.KindDeviceType, "dcim/device-types/500"); got.Action != plan.ActionUnchanged {
		t.Fatalf("device type %+v", got)
	}
	// Devices keep the reference they already have and are not rewritten.
	d := candidate(t, p, fleet.KindDevice, "dcim/devices/1000")
	if d.Action != plan.ActionUnchanged || field(t, d, "deviceTypeRef", "name") != server {
		t.Fatalf("device %+v ref %v", d, field(t, d, "deviceTypeRef"))
	}

	// An operator adds a DeviceType for the same model after ours was written.
	operatorType := object(fleet.KindDeviceType, "operator-1u", map[string]any{
		"displayName": "Example 1U", "manufacturerRef": map[string]any{"name": manufacturer}, "model": "example-1u",
	}, nil)
	p = plan.Build(withExisting(input(t), append(previous(t), operatorType)...))
	c := candidate(t, p, fleet.KindDeviceType, "dcim/device-types/500")
	if c.Action != plan.ActionQuarantined || c.Reason != plan.ReasonCatalogDuplicate ||
		!strings.Contains(c.Message, "operator-1u") || !strings.Contains(c.Message, server) {
		t.Fatalf("device type %+v", c)
	}
	if got := candidate(t, p, fleet.KindManufacturer, "dcim/manufacturers/50"); got.Action != plan.ActionUnchanged {
		t.Fatalf("manufacturer %+v", got)
	}
	d = candidate(t, p, fleet.KindDevice, "dcim/devices/1000")
	if d.Action != plan.ActionUnchanged || field(t, d, "deviceTypeRef", "name") != server {
		t.Fatalf("device %+v ref %v", d, field(t, d, "deviceTypeRef"))
	}
}

func TestDeviceTypeRefsAreAddedLaterAndNeverRemoved(t *testing.T) {
	// Devices and claims applied without a reference: Devices written while
	// their type was not yet in the catalog, and claims written before Fleet
	// required one. A stored claim also loses the expectedIdentity Fleet no
	// longer declares, but this controller still owns it.
	before := input(t)
	before.Snapshot.Manufacturers = nil
	var objs []unstructured.Unstructured
	for _, c := range plan.Build(before).Candidates {
		objs = append(objs, *applied(c.Object.DeepCopy()))
	}
	p := plan.Build(withExisting(input(t), objs...))
	d := candidate(t, p, fleet.KindDevice, "dcim/devices/1000")
	if d.Action != plan.ActionUpdate || field(t, d, "deviceTypeRef") == nil {
		t.Fatalf("adding a reference: %+v", d)
	}
	server := candidate(t, p, fleet.KindDeviceType, "dcim/device-types/500")
	for _, source := range []string{"dcim/devices/1000", "dcim/devices/1001"} {
		c := candidate(t, p, fleet.KindDeviceClaim, source)
		if c.Action != plan.ActionUpdate || c.ExistingUID == "" || field(t, c, "deviceTypeRef", "name") != server.Name || !slices.Contains(c.DependsOn, server.Key()) {
			t.Fatalf("repairing %s claim: %+v ref %v", source, c, field(t, c, "deviceTypeRef"))
		}
	}

	// A Device with a reference keeps it when its type stops being written.
	after := input(t)
	after.Snapshot.Manufacturers = nil
	d = candidate(t, plan.Build(withExisting(after, previous(t)...)), fleet.KindDevice, "dcim/devices/1000")
	if d.Action != plan.ActionUnchanged || field(t, d, "deviceTypeRef") == nil {
		t.Fatalf("keeping a reference: %+v ref %v", d, field(t, d, "deviceTypeRef"))
	}
	// Its claim keeps naming the Device's type too.
	if c := candidate(t, plan.Build(withExisting(after, previous(t)...)), fleet.KindDeviceClaim, "dcim/devices/1000"); c.Action != plan.ActionUnchanged || field(t, c, "deviceTypeRef", "name") != field(t, d, "deviceTypeRef", "name") {
		t.Fatalf("claim of a kept reference: %+v ref %v", c, field(t, c, "deviceTypeRef"))
	}
}

// collide makes the type of device 1000, dcim/device-types/500, unwritable:
// another NetBox type of its manufacturer gets the same model key.
func collide(in plan.Input) plan.Input {
	in.Snapshot.DeviceTypes = append(in.Snapshot.DeviceTypes, netbox.DeviceType{ID: 505, Model: "Example 1U Server rev B", Slug: "example_1u", Manufacturer: &netbox.NamedRef{ID: 50, Name: "Example Vendor"}})
	device(in, 1008).DeviceType = &netbox.Ref{ID: 505}
	return in
}

func TestStoredClaimKeepsItsTypeWhenTheTypeStopsBeingWritten(t *testing.T) {
	// A planned slot: a claim that names its type, and no Device.
	planned := func() plan.Input {
		in := input(t)
		device(in, 1000).Serial, device(in, 1000).Status = "", &netbox.Choice{Value: "planned"}
		return in
	}
	var objs []unstructured.Unstructured
	for _, c := range plan.Build(planned()).Candidates {
		objs = append(objs, *applied(c.Object.DeepCopy()))
	}
	original := candidate(t, plan.Build(planned()), fleet.KindDeviceType, "dcim/device-types/500").Name
	c := candidate(t, plan.Build(withExisting(collide(planned()), objs...)), fleet.KindDeviceClaim, "dcim/devices/1000")
	if c.Action != plan.ActionUnchanged || field(t, c, "deviceTypeRef", "name") != original {
		t.Fatalf("claim %+v ref %v", c, field(t, c, "deviceTypeRef"))
	}
}

func TestExistingDeviceIsWrittenWhileItsClaimCannotNameAType(t *testing.T) {
	// Records written before Fleet required a claim's type, while the type
	// was not in the catalog: the claim and the Device name none.
	before := input(t)
	before.Snapshot.Manufacturers = nil
	var objs []unstructured.Unstructured
	for _, c := range plan.Build(before).Candidates {
		if c.Kind == fleet.KindDevice && c.Source == "dcim/devices/1002" {
			continue // never created
		}
		objs = append(objs, *applied(c.Object.DeepCopy()))
	}
	// The type is still not written, and NetBox changes the Device.
	after := input(t)
	after.Snapshot.Manufacturers = nil
	device(after, 1000).AssetTag = "SYNTH-ASSET-0099"
	p := plan.Build(withExisting(after, objs...))
	claim := candidate(t, p, fleet.KindDeviceClaim, "dcim/devices/1000")
	if claim.Action != plan.ActionUnresolved || claim.Reason != plan.ReasonDeviceTypeUnavailable {
		t.Fatalf("claim %+v", claim)
	}
	d := candidate(t, p, fleet.KindDevice, "dcim/devices/1000")
	if d.Action != plan.ActionUpdate || field(t, d, "assetTag") != "SYNTH-ASSET-0099" || field(t, d, "deviceTypeRef") != nil {
		t.Fatalf("existing device %+v", d)
	}
	// A Device that does not exist yet still waits for a claim that can.
	if d := candidate(t, p, fleet.KindDevice, "dcim/devices/1002"); d.Action != plan.ActionUnresolved || d.Reason != plan.ReasonDependencyBlocked {
		t.Fatalf("new device %+v", d)
	}
}

func TestClaimMustFitTheTypeFleetChecks(t *testing.T) {
	// Device 1007 is placed in rack units, 1U high. Its existing Device names
	// a type this plan does not write, so the claim names that type.
	in := input(t)
	planned := plan.Build(in)
	stored := *applied(candidate(t, planned, fleet.KindDevice, "dcim/devices/1007").Object.DeepCopy())
	_ = unstructured.SetNestedField(stored.Object, map[string]any{"name": "example-operator-type"}, "spec", "deviceTypeRef")
	model := func(height float64, deleting bool) unstructured.Unstructured {
		obj := object(fleet.KindDeviceType, "example-operator-type", map[string]any{"model": "example-2u-switch", "modelShape": map[string]any{"heightUnits": height}}, nil)
		if deleting {
			now := metav1.Now()
			obj.SetDeletionTimestamp(&now)
		}
		return obj
	}
	claim := func(objs ...unstructured.Unstructured) *plan.Candidate {
		return candidate(t, plan.Build(withExisting(input(t), objs...)), fleet.KindDeviceClaim, "dcim/devices/1007")
	}
	for name, tc := range map[string]struct {
		objs           []unstructured.Unstructured
		reason, phrase string
	}{
		"a different height": {[]unstructured.Unstructured{stored, model(2, false)}, plan.ReasonDeviceTypeHeightMismatch, "spans 1U but DeviceType example-operator-type records 2U"},
		"a missing type":     {[]unstructured.Unstructured{stored}, plan.ReasonDeviceTypeUnavailable, "does not exist"},
		"a deleting type":    {[]unstructured.Unstructured{stored, model(1, true)}, plan.ReasonDeviceTypeUnavailable, "is being deleted"},
	} {
		if c := claim(tc.objs...); c.Action != plan.ActionUnresolved || c.Reason != tc.reason || !strings.Contains(c.Message, tc.phrase) {
			t.Errorf("%s: %+v", name, c)
		}
	}
	// A fitting type is named. The claim is then held only with its Device,
	// which NetBox moved to another type.
	if c := claim(stored, model(1, false)); c.Reason != plan.ReasonDependencyBlocked || field(t, c, "deviceTypeRef", "name") != "example-operator-type" {
		t.Fatalf("a fitting type: %+v", c)
	}
	// A stored claim that already names the type is not checked again:
	// Fleet's admission checks only a create or a changed reference.
	written := *applied(candidate(t, plan.Build(withExisting(input(t), stored, model(1, false))), fleet.KindDeviceClaim, "dcim/devices/1007").Object.DeepCopy())
	if c := claim(stored, model(2, false), written); c.Reason == plan.ReasonDeviceTypeHeightMismatch || field(t, c, "deviceTypeRef", "name") != "example-operator-type" {
		t.Fatalf("an unchanged reference: %+v", c)
	}
}

func TestStoredClaimWithoutATypeIsNeverRewrittenWithoutOne(t *testing.T) {
	// A claim and Device an earlier release wrote, before Fleet required a
	// claim to name its type: neither names one, and the type was never
	// written.
	var objs []unstructured.Unstructured
	for _, c := range plan.Build(input(t)).Candidates {
		obj := applied(c.Object.DeepCopy())
		if c.Source == "dcim/devices/1000" && (c.Kind == fleet.KindDeviceClaim || c.Kind == fleet.KindDevice) {
			unstructured.RemoveNestedField(obj.Object, "spec", "deviceTypeRef")
			unstructured.RemoveNestedField(obj.Object, "spec", "expectedSerial")
			obj = applied(obj)
		}
		if c.Source != "dcim/device-types/500" {
			objs = append(objs, *obj)
		}
	}
	for name, tc := range map[string]struct {
		change func(*plan.Input)
		// unresolved is the claim's reason; empty means the device has no
		// candidates, so its stored records are kept as they are.
		unresolved, record string
	}{
		"the type has no model": {func(in *plan.Input) {
			for i := range in.Snapshot.DeviceTypes {
				if in.Snapshot.DeviceTypes[i].ID == 500 {
					in.Snapshot.DeviceTypes[i].Model = ""
				}
			}
		}, "", plan.ReasonModelAbsent},
		"the type's manufacturer is not written": {func(in *plan.Input) { in.Snapshot.Manufacturers = nil }, plan.ReasonDeviceTypeUnavailable, ""},
	} {
		in := input(t)
		tc.change(&in)
		p := plan.Build(withExisting(in, objs...))
		for _, c := range p.Candidates {
			if c.Source == "dcim/device-types/500" && (c.Action == plan.ActionCreate || c.Action == plan.ActionUpdate) {
				t.Fatalf("%s: type %+v", name, c)
			}
			if c.Kind == fleet.KindDeviceClaim && (c.Action == plan.ActionCreate || c.Action == plan.ActionUpdate) && field(t, c, "deviceTypeRef", "name") == nil {
				t.Fatalf("%s: a claim is written without a type: %+v", name, c)
			}
		}
		if tc.unresolved != "" {
			claim := candidate(t, p, fleet.KindDeviceClaim, "dcim/devices/1000")
			if claim.Action != plan.ActionUnresolved || claim.Reason != tc.unresolved || field(t, claim, "deviceTypeRef") != nil {
				t.Fatalf("%s: claim %+v", name, claim)
			}
			continue
		}
		for _, c := range p.Candidates {
			if c.Source == "dcim/devices/1000" {
				t.Fatalf("%s: %+v", name, c)
			}
		}
		if got := outcomes(p)["record dcim/devices/1000"]; got.reason != tc.record {
			t.Fatalf("%s: record %+v", name, got)
		}
	}
}
