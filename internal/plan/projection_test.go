// SPDX-License-Identifier: AGPL-3.0-only

package plan_test

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/netbox"
	"go.miloapis.com/netbox-provider/internal/plan"
)

// fieldsOf returns the managed-fields form of value at path: every map key,
// every item of a map-list by its keys, and every other list whole.
func fieldsOf(kind, path string, value any) map[string]any {
	out := map[string]any{}
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			out["f:"+key] = fieldsOf(kind, path+"."+key, child)
		}
	case []any:
		keys := fleet.MapLists[kind][strings.TrimPrefix(path, ".")]
		if keys == nil {
			return out
		}
		for _, item := range typed {
			selector := map[string]any{}
			for _, key := range keys {
				selector[key] = item.(map[string]any)[key]
			}
			data, _ := json.Marshal(selector)
			out["k:"+string(data)] = fieldsOf(kind, "", item)
		}
	}
	return out
}

// appliedWhole records obj as wholly applied by this controller with its
// applied digest, as the API server would after its only write.
func appliedWhole(obj *unstructured.Unstructured) *unstructured.Unstructured {
	annotations := obj.GetAnnotations()
	annotations[plan.AnnotationAppliedDigest] = plan.AppliedDigest(obj)
	obj.SetAnnotations(annotations)
	metadata := map[string]any{"f:labels": map[string]any{}, "f:annotations": map[string]any{}}
	for key := range obj.GetLabels() {
		metadata["f:labels"].(map[string]any)["f:"+key] = map[string]any{}
	}
	for key := range annotations {
		metadata["f:annotations"].(map[string]any)["f:"+key] = map[string]any{}
	}
	data, _ := json.Marshal(map[string]any{"f:metadata": metadata, "f:spec": fieldsOf(obj.GetKind(), ".spec", obj.Object["spec"])})
	obj.SetUID(types.UID("uid-" + obj.GetName()))
	obj.SetResourceVersion("1")
	obj.SetManagedFields([]metav1.ManagedFieldsEntry{{
		Manager: plan.FieldManager, Operation: metav1.ManagedFieldsOperationApply, APIVersion: obj.GetAPIVersion(),
		FieldsType: "FieldsV1", FieldsV1: metav1.NewFieldsV1(string(data)),
	}})
	return obj
}

// A component the plan keeps may carry a physical field this controller
// applied only if current source facts back it. Fleet admits a label only on
// front and rear ports, so this state is built here rather than in Fleet.
func TestKeptComponentWithAnUnprovenPhysicalFieldHoldsTheDevice(t *testing.T) {
	device := plan.Name(key(plan.TypeDevice, "1000"), fleet.KindDevice)
	for _, labelled := range []bool{false, true} {
		in := input(t)
		var objs []unstructured.Unstructured
		for _, c := range plan.Build(in).Candidates {
			obj := c.Object.DeepCopy()
			if labelled && c.Kind == fleet.KindDevice && c.Name == device {
				rows, _, _ := unstructured.NestedSlice(obj.Object, "spec", "components")
				rows[0].(map[string]any)["label"] = "Example label"
				_ = unstructured.SetNestedSlice(obj.Object, rows, "spec", "components")
			}
			objs = append(objs, *appliedWhole(obj))
		}
		in = withExisting(input(t), objs...)
		physical := &netbox.PhysicalObservation{Cables: map[int64]map[string]any{}, Feeds: map[int64]map[string]any{}, Components: map[string]map[string]any{}}
		for _, collection := range []string{netbox.CollectionFrontPorts, netbox.CollectionRearPorts, netbox.CollectionPowerPorts, netbox.CollectionPowerOutlets} {
			for _, row := range in.Snapshot.Components[collection] {
				physical.Components[collection+"/"+strconv.FormatInt(row.ID, 10)] = map[string]any{}
			}
		}
		in.Snapshot.Physical = physical
		c := candidate(t, plan.Build(in), fleet.KindDevice, "dcim/devices/1000")
		switch {
		case !labelled && c.Action != plan.ActionUnchanged:
			t.Fatalf("without the label the Device is %s/%s: %s", c.Action, c.Reason, c.Message)
		case labelled && (c.Action != plan.ActionUnresolved || c.Reason != "PhysicalProjectionUnqualified"):
			t.Fatalf("with the label the Device is %s/%s: %s", c.Action, c.Reason, c.Message)
		}
	}
}
