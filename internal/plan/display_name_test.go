// SPDX-License-Identifier: AGPL-3.0-only

package plan_test

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/netbox"
	"go.miloapis.com/netbox-provider/internal/plan"
)

func displayName(c *plan.Candidate) (string, bool) {
	name, ok := c.Object.GetAnnotations()[plan.AnnotationDisplayName]
	return name, ok
}

func TestEveryWrittenKindCarriesItsNetBoxName(t *testing.T) {
	p := plan.Build(input(t))
	want := map[string]string{
		"Rack dcim/racks/100":                "Example Rack 01",
		"Manufacturer dcim/manufacturers/50": "Example Vendor",
		"DeviceType dcim/device-types/500":   "Example 1U Server",
		"PowerFeed dcim/power-feeds/6000":    "Example Feed A",
		"DeviceClaim dcim/devices/1000":      "example-server-a",
		"Device dcim/devices/1000":           "example-server-a",
		"DeviceClaim dcim/devices/1001":      "example-server-b",
		"Cable dcim/cables/5000":             "example-server-a:eth1 ↔ example-switch-a:swp1",
		"Cable dcim/cables/5001":             "Example power A",
		"Cable dcim/cables/5002":             "example-pdu-a:Inlet ↔ Example Feed A",
	}
	for key, name := range want {
		kind, source, _ := strings.Cut(key, " ")
		c := candidate(t, p, kind, source)
		if got, _ := displayName(c); got != name {
			t.Errorf("%s display name %q, want %q", key, got, name)
		}
	}
	for _, c := range p.Candidates {
		name, ok := displayName(c)
		if !ok || name == "" || strings.HasPrefix(name, plan.NamePrefix) {
			t.Errorf("%s display name %q", c.Key(), name)
		}
		if c.Object.GetAnnotations()[plan.AnnotationAppliedDigest] != plan.AppliedDigest(c.Object) {
			t.Errorf("%s digest does not cover its display name", c.Key())
		}
	}
	if got := field(t, candidate(t, p, fleet.KindCable, "dcim/cables/5000"), "displayName"); got != plan.Name(key(plan.TypeCable, "5000"), fleet.KindCable) {
		t.Errorf("spec.displayName changed: %v", got)
	}
}

func TestUnnamedDeviceIsNamedByItsType(t *testing.T) {
	in := input(t)
	for i := range in.Snapshot.Devices {
		if in.Snapshot.Devices[i].ID == 1000 {
			in.Snapshot.Devices[i].Name = ""
		}
	}
	p := plan.Build(in)
	for _, kind := range []string{fleet.KindDevice, fleet.KindDeviceClaim} {
		if got, _ := displayName(candidate(t, p, kind, "dcim/devices/1000")); got != "Example Vendor Example 1U Server (1000)" {
			t.Errorf("%s display name %q", kind, got)
		}
	}
	if got, _ := displayName(candidate(t, p, fleet.KindCable, "dcim/cables/5000")); got != "Example Vendor Example 1U Server (1000):eth1 ↔ example-switch-a:swp1" {
		t.Errorf("cable display name %q", got)
	}
}

func TestLongDisplayNameIsTruncated(t *testing.T) {
	in := input(t)
	in.Snapshot.Racks[0].Name = strings.Repeat("é", 300)
	rack := candidate(t, plan.Build(in), fleet.KindRack, "dcim/racks/100")
	name, _ := displayName(rack)
	if len(name) > 253 || !utf8.ValidString(name) || !strings.HasSuffix(name, "…") || !strings.HasPrefix(name, "éé") {
		t.Fatalf("display name %d bytes %q", len(name), name)
	}
	if field(t, rack, "displayName") != rack.Name {
		t.Fatalf("spec.displayName %v", field(t, rack, "displayName"))
	}

	in = input(t)
	in.Snapshot.Racks[0].Name = "Example\nRack\t01 "
	if got, _ := displayName(candidate(t, plan.Build(in), fleet.KindRack, "dcim/racks/100")); got != "Example Rack 01" {
		t.Fatalf("display name %q", got)
	}
}

func withoutDisplayName(objs []unstructured.Unstructured) []unstructured.Unstructured {
	var out []unstructured.Unstructured
	for _, obj := range objs {
		obj := obj.DeepCopy()
		annotations := obj.GetAnnotations()
		delete(annotations, plan.AnnotationDisplayName)
		obj.SetAnnotations(annotations)
		out = append(out, *appliedWhole(obj))
	}
	return out
}

func physicalFacts(in plan.Input) *netbox.PhysicalObservation {
	physical := &netbox.PhysicalObservation{Cables: map[int64]map[string]any{}, Feeds: map[int64]map[string]any{}, Components: map[string]map[string]any{}}
	for _, collection := range []string{netbox.CollectionFrontPorts, netbox.CollectionRearPorts, netbox.CollectionPowerPorts, netbox.CollectionPowerOutlets} {
		for _, row := range in.Snapshot.Components[collection] {
			physical.Components[collection+"/"+strconv.FormatInt(row.ID, 10)] = map[string]any{}
		}
	}
	for _, cable := range in.Snapshot.Cables {
		physical.Cables[cable.ID] = map[string]any{}
	}
	for _, feed := range in.Snapshot.PowerFeeds {
		physical.Feeds[feed.ID] = map[string]any{}
	}
	return physical
}

func TestRecordsWrittenBeforeGainTheirDisplayNameAndNothingElse(t *testing.T) {
	var built []unstructured.Unstructured
	for _, c := range plan.Build(input(t)).Candidates {
		built = append(built, *c.Object)
	}
	for _, physical := range []bool{false, true} {
		objs := withoutDisplayName(built)
		in := withExisting(input(t), objs...)
		if physical {
			in.Snapshot.Physical = physicalFacts(in)
		}
		p := plan.Build(in)
		if p.Count(plan.ActionUpdate) != len(objs) || p.Count(plan.ActionCreate) != 0 {
			t.Fatalf("physical %v: outcomes %v", physical, outcomes(p))
		}
		live := map[string]unstructured.Unstructured{}
		for _, obj := range objs {
			live[obj.GetKind()+"/"+obj.GetName()] = obj
		}
		for _, c := range p.Candidates {
			before := live[c.Key()]
			if !reflect.DeepEqual(c.Object.Object["spec"], before.Object["spec"]) || !reflect.DeepEqual(c.Object.GetLabels(), before.GetLabels()) {
				t.Errorf("physical %v: %s changes more than its display name", physical, c.Key())
			}
			if _, ok := displayName(c); !ok {
				t.Errorf("physical %v: %s has no display name", physical, c.Key())
			}
		}

		var after []unstructured.Unstructured
		for _, c := range p.Candidates {
			after = append(after, *appliedWhole(c.Object.DeepCopy()))
		}
		in = withExisting(input(t), after...)
		if physical {
			in.Snapshot.Physical = physicalFacts(in)
		}
		if p := plan.Build(in); p.Count(plan.ActionUnchanged) != len(after) {
			t.Fatalf("physical %v: second pass %v", physical, outcomes(p))
		}
	}
}

func TestNetBoxRenameUpdatesTheDisplayName(t *testing.T) {
	var objs []unstructured.Unstructured
	for _, c := range plan.Build(input(t)).Candidates {
		objs = append(objs, *appliedWhole(c.Object.DeepCopy()))
	}
	in := withExisting(input(t), objs...)
	for i := range in.Snapshot.Devices {
		if in.Snapshot.Devices[i].ID == 1007 {
			in.Snapshot.Devices[i].Name = "example-switch-renamed"
		}
	}
	p := plan.Build(in)
	cable := candidate(t, p, fleet.KindCable, "dcim/cables/5000")
	if got, _ := displayName(cable); cable.Action != plan.ActionUpdate || got != "example-server-a:eth1 ↔ example-switch-renamed:swp1" {
		t.Fatalf("cable %s %q", cable.Action, got)
	}
	if got := outcomes(p)["Cable dcim/cables/5001"]; got.action != plan.ActionUnchanged {
		t.Fatalf("a labelled cable keeps its label: %+v", got)
	}
}

func foreignDisplayName(obj *unstructured.Unstructured, name string) {
	annotations := obj.GetAnnotations()
	annotations[plan.AnnotationDisplayName] = name
	obj.SetAnnotations(annotations)
	entries := obj.GetManagedFields()
	for i := range entries {
		var tree map[string]any
		_ = json.Unmarshal(entries[i].FieldsV1.GetRawBytes(), &tree)
		unstructured.RemoveNestedField(tree, "f:metadata", "f:annotations", "f:"+plan.AnnotationDisplayName)
		data, _ := json.Marshal(tree)
		entries[i].FieldsV1 = metav1.NewFieldsV1(string(data))
	}
	obj.SetManagedFields(append(entries, metav1.ManagedFieldsEntry{
		Manager: "kubectl-annotate", Operation: metav1.ManagedFieldsOperationUpdate, APIVersion: obj.GetAPIVersion(),
		FieldsType: "FieldsV1", FieldsV1: metav1.NewFieldsV1(`{"f:metadata":{"f:annotations":{"f:` + plan.AnnotationDisplayName + `":{}}}}`),
	}))
}

func TestAnotherManagersDisplayNameIsLeftAlone(t *testing.T) {
	var objs []unstructured.Unstructured
	for _, c := range plan.Build(input(t)).Candidates {
		obj := appliedWhole(c.Object.DeepCopy())
		if c.Kind == fleet.KindRack {
			foreignDisplayName(obj, "Hand-chosen name")
		}
		objs = append(objs, *obj)
	}
	p := plan.Build(withExisting(input(t), objs...))
	rack := candidate(t, p, fleet.KindRack, "dcim/racks/100")
	if _, ok := displayName(rack); ok || rack.Action != plan.ActionUpdate || rack.Object.GetAnnotations()[plan.AnnotationAppliedDigest] != plan.AppliedDigest(rack.Object) {
		t.Fatalf("rack %s/%s %v", rack.Action, rack.Reason, rack.Object.GetAnnotations())
	}
	if p.Count(plan.ActionUnchanged) != len(objs)-1 {
		t.Fatalf("outcomes %v", outcomes(p))
	}

	released := appliedWhole(rack.Object.DeepCopy())
	foreignDisplayName(released, "Hand-chosen name")
	for i := range objs {
		if objs[i].GetKind() == fleet.KindRack {
			objs[i] = *released
		}
	}
	if got := outcomes(plan.Build(withExisting(input(t), objs...)))["Rack dcim/racks/100"]; got.action != plan.ActionUnchanged {
		t.Fatalf("after yielding, the rack is %+v", got)
	}
}
