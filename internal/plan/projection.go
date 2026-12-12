package plan

import (
	"encoding/json"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"go.miloapis.com/netbox-provider/internal/fleet"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

const physicalReason = "PhysicalProjectionUnqualified"

var componentLeaves = []string{"label", "maximumDrawW", "allocatedDrawW", "feedLeg"}

func physicalLeaves(kind string) []string {
	switch kind {
	case fleet.KindCable:
		return []string{"length", "color"}
	case fleet.KindPowerFeed:
		return []string{"panelRef", "designation", "maxUtilizationPercent"}
	}
	return nil
}

func hasPhysical(kind string, spec map[string]any) bool {
	for _, key := range physicalLeaves(kind) {
		if _, ok := spec[key]; ok {
			return true
		}
	}
	if kind == fleet.KindDevice {
		items, _ := spec["components"].([]any)
		for _, row := range items {
			for _, key := range componentLeaves {
				if _, ok := asMap(row)[key]; ok {
					return true
				}
			}
		}
	}
	return false
}

// ownedValue reconstructs the applied subset from FieldsV1, retaining stored
// list order and selector keys. Unknown ownership encodings never grant authority.
func ownedValue(value any, tree map[string]any) (any, bool) {
	if len(tree) == 0 {
		return runtime.DeepCopyJSONValue(value), true
	}
	switch typed := value.(type) {
	case map[string]any:
		result := map[string]any{}
		for field, sub := range tree {
			if field == "." {
				continue
			}
			key, ok := strings.CutPrefix(field, "f:")
			child, found := typed[key]
			branches, valid := sub.(map[string]any)
			if !ok || !found || !valid {
				return nil, false
			}
			part, ok := ownedValue(child, branches)
			if !ok {
				return nil, false
			}
			result[key] = part
		}
		return result, true
	case []any:
		result := []any{}
		matched := map[string]bool{}
		for _, item := range typed {
			for field, sub := range tree {
				if field == "." {
					continue
				}
				key, ok := strings.CutPrefix(field, "k:")
				var selector map[string]any
				if !ok || json.Unmarshal([]byte(key), &selector) != nil || len(selector) == 0 {
					return nil, false
				}
				match := true
				for name, want := range selector {
					if !reflect.DeepEqual(asMap(item)[name], want) {
						match = false
					}
				}
				if !match {
					continue
				}
				branches, ok := sub.(map[string]any)
				if !ok || matched[field] {
					return nil, false
				}
				part, ok := ownedValue(item, branches)
				if !ok {
					return nil, false
				}
				obj, ok := part.(map[string]any)
				if !ok {
					return nil, false
				}
				for name, want := range selector {
					obj[name] = want
				}
				result = append(result, obj)
				matched[field] = true
			}
		}
		expected := len(tree)
		if _, ok := tree["."]; ok {
			expected--
		}
		return result, len(matched) == expected
	}
	return nil, false
}

func projectionOwnership(current *unstructured.Unstructured) (map[string]any, []map[string]any, bool) {
	var previous map[string]any
	var foreign []map[string]any
	for _, entry := range current.GetManagedFields() {
		if entry.Subresource != "" {
			continue
		}
		var tree map[string]any
		if entry.FieldsType != "FieldsV1" || entry.FieldsV1 == nil || json.Unmarshal(entry.FieldsV1.GetRawBytes(), &tree) != nil || tree == nil {
			return nil, nil, false
		}
		own := entry.Manager == FieldManager
		if !own {
			labels := asMap(asMap(tree["f:metadata"])["f:labels"])
			annotations := asMap(asMap(tree["f:metadata"])["f:annotations"])
			if labels["f:"+LabelSource] != nil || labels["f:"+LabelID] != nil || labels["f:"+LabelType] != nil || annotations["f:"+AnnotationAppliedDigest] != nil {
				return nil, nil, false
			}
		}
		if own && (entry.Operation != metav1.ManagedFieldsOperationApply || previous != nil) {
			return nil, nil, false
		}
		if own {
			metadata := asMap(tree["f:metadata"])
			for field := range tree {
				if field != "f:spec" && field != "f:metadata" {
					return nil, nil, false
				}
			}
			for field := range metadata {
				if field != "f:labels" && field != "f:annotations" && field != "." {
					return nil, nil, false
				}
			}
			for field := range asMap(metadata["f:labels"]) {
				if !slices.Contains([]string{".", "f:" + LabelSource, "f:" + LabelID, "f:" + LabelType}, field) {
					return nil, nil, false
				}
			}
			for field := range asMap(metadata["f:annotations"]) {
				if !slices.Contains([]string{".", "f:" + AnnotationSnapshotDigest, "f:" + AnnotationMappingRevision, "f:" + AnnotationObservedAt, "f:" + AnnotationAppliedDigest, "f:" + AnnotationDisplayName}, field) {
					return nil, nil, false
				}
			}
		}
		branch, has := tree["f:spec"]
		if !has {
			if own {
				return nil, nil, false
			}
			continue
		}
		branches, ok := branch.(map[string]any)
		if !ok || len(branches) == 0 || entry.APIVersion != current.GetAPIVersion() {
			return nil, nil, false
		}
		spec, ok := ownedValue(current.Object["spec"], branches)
		if !ok {
			return nil, nil, false
		}
		if !own {
			foreign = append(foreign, asMap(spec))
			continue
		}
		for _, label := range []string{LabelSource, LabelType, LabelID} {
			if asMap(asMap(tree["f:metadata"])["f:labels"])["f:"+label] == nil {
				return nil, nil, false
			}
		}
		if asMap(asMap(tree["f:metadata"])["f:annotations"])["f:"+AnnotationAppliedDigest] == nil {
			return nil, nil, false
		}
		previous = asMap(spec)
	}
	return previous, foreign, previous != nil
}

func canOmitPhysical(kind string, current *unstructured.Unstructured) bool {
	spec := asMap(current.Object["spec"])
	if !hasPhysical(kind, spec) {
		return true
	}
	for _, entry := range current.GetManagedFields() {
		if entry.Manager != FieldManager || entry.Subresource != "" {
			continue
		}
		var tree map[string]any
		if entry.APIVersion != current.GetAPIVersion() || entry.FieldsType != "FieldsV1" || entry.FieldsV1 == nil || json.Unmarshal(entry.FieldsV1.GetRawBytes(), &tree) != nil || tree == nil {
			return false
		}
		if branch, found := tree["f:spec"]; found {
			fields, ok := branch.(map[string]any)
			if !ok {
				return false
			}
			owned, ok := ownedValue(spec, fields)
			if !ok || hasPhysical(kind, asMap(owned)) {
				return false
			}
		}
	}
	return true
}

func (b *builder) preparePhysical() {
	existing := map[string]*unstructured.Unstructured{}
	counts := map[string]int{}
	for kind, items := range b.in.Existing {
		for i := range items {
			obj := &items[i]
			existing[kind+"/"+obj.GetName()] = obj
			if key, ok := KeyOf(obj); ok {
				counts[kind+"/"+key.qualified()]++
			}
		}
	}
	for _, candidate := range b.plan.Candidates {
		if candidate.Action != ActionCreate || (candidate.Kind != fleet.KindCable && candidate.Kind != fleet.KindPowerFeed && candidate.Kind != fleet.KindDevice) {
			continue
		}
		current := existing[candidate.Key()]
		if current == nil {
			if b.in.Snapshot.Physical != nil && !b.in.SharedOrdinaryCreates {
				candidate.Action, candidate.Reason, candidate.Message = ActionUnresolved, physicalReason, "projection requires an existing provider-owned record"
			}
			continue
		}
		if b.in.Snapshot.Physical == nil && canOmitPhysical(candidate.Kind, current) {
			continue
		}
		ref, _ := KeyOf(candidate.Object)
		matched, ok := KeyOf(current)
		if b.in.Snapshot.Physical != nil && ok && matched == ref && counts[candidate.Kind+"/"+ref.qualified()] == 1 && current.GetUID() != "" && current.GetResourceVersion() != "" && current.GetDeletionTimestamp() == nil && b.enrich(candidate, current, ref) {
			continue
		}
		candidate.Action, candidate.Reason, candidate.Message = ActionUnresolved, physicalReason, "complete source evidence, existing bindings or exclusive field ownership could not be verified"
	}
}

func (b *builder) enrich(candidate *Candidate, current *unstructured.Unstructured, ref SourceKey) bool {
	id, err := strconv.ParseInt(ref.ID, 10, 64)
	if err != nil {
		return false
	}
	projection := b.in.Snapshot.Physical
	previous, foreign, ok := projectionOwnership(current)
	if !ok {
		return false
	}
	before := candidate.Object.DeepCopy()
	before.Object["spec"] = previous
	appliedDisplayName(current, before)
	if AppliedDigest(before) != current.GetAnnotations()[AnnotationAppliedDigest] {
		return false
	}
	desired := candidate.Object.DeepCopy()
	spec := asMap(desired.Object["spec"])
	live := asMap(current.Object["spec"])
	apply := func(want, prior, stored map[string]any, other []map[string]any, keys []string, facts map[string]any) bool {
		if facts == nil {
			return false
		}
		for _, key := range keys {
			value, present := facts[key]
			_, owned := prior[key]
			_, exists := stored[key]
			if !owned && !present {
				continue
			}
			if !owned && exists {
				return false
			}
			if owned && !reflect.DeepEqual(prior[key], stored[key]) {
				return false
			}
			for _, manager := range other {
				if _, shared := manager[key]; shared {
					return false
				}
			}
			if key == "panelRef" {
				return false
			}
			delete(prior, key)
			if present {
				want[key] = value
			}
		}
		return true
	}
	switch candidate.Kind {
	case fleet.KindPowerFeed, fleet.KindCable:
		facts := projection.Feeds[id]
		if candidate.Kind == fleet.KindCable {
			facts = projection.Cables[id]
		}
		if !apply(spec, previous, live, foreign, physicalLeaves(candidate.Kind), facts) {
			return false
		}
	case fleet.KindDevice:
		desiredRows := componentIndex(spec)
		priorRows := componentIndex(previous)
		liveRows := componentIndex(live)
		for source, binding := range b.components {
			if binding.device != id {
				continue
			}
			facts, relevant := projection.Components[source]
			if !relevant {
				for _, collection := range []string{"dcim/front-ports/", "dcim/rear-ports/", "dcim/power-ports/", "dcim/power-outlets/"} {
					if strings.HasPrefix(source, collection) {
						return false
					}
				}
				continue
			}
			part := binding.component.ID
			want, prior, stored := desiredRows[part], priorRows[part], liveRows[part]
			if want == nil || (prior != nil && stored == nil) {
				return false
			}
			// A row this controller has not applied, such as one the plan
			// adds, holds no leaf it owns. A leaf another manager wrote on
			// it still holds the record in apply.
			if prior == nil {
				prior = map[string]any{}
			}
			if stored == nil {
				stored = map[string]any{}
			}
			var others []map[string]any
			for _, manager := range foreign {
				others = append(others, componentIndex(manager)[part])
			}
			var keys []string
			switch {
			case strings.HasPrefix(source, "dcim/front-ports/"), strings.HasPrefix(source, "dcim/rear-ports/"):
				keys = []string{"label"}
			case strings.HasPrefix(source, "dcim/power-ports/"):
				keys = []string{"maximumDrawW", "allocatedDrawW"}
			case strings.HasPrefix(source, "dcim/power-outlets/"):
				keys = []string{"feedLeg"}
			default:
				return false
			}
			if !apply(want, prior, stored, others, keys, facts) {
				return false
			}
		}
	}
	// The ordinary spec may differ from the one this controller applied; it
	// is written as an ordinary update. Every physical leaf this controller
	// owns on the record, or on a component row the plan keeps, must have
	// been proven above. A leaf on a row the plan removes goes with the row.
	for _, key := range physicalLeaves(candidate.Kind) {
		if _, left := previous[key]; left {
			return false
		}
	}
	kept, applied := componentIndex(spec), componentIndex(previous)
	for part, row := range applied {
		for _, key := range componentLeaves {
			if _, left := row[key]; left && kept[part] != nil {
				return false
			}
		}
	}
	// Removing a row this controller applied also releases its name and
	// type. If another manager has any field on that row, the row stays
	// without them, which Fleet rejects, so the removal holds instead. This
	// covers a staged move too, whose planned Device drops the row.
	for _, manager := range foreign {
		for part := range componentIndex(manager) {
			if applied[part] != nil && kept[part] == nil {
				return false
			}
		}
	}
	annotations := desired.GetAnnotations()
	annotations[AnnotationAppliedDigest] = AppliedDigest(desired)
	desired.SetAnnotations(annotations)
	candidate.Object = desired
	return true
}

func componentIndex(spec map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	rows, _ := spec["components"].([]any)
	for _, row := range rows {
		obj := asMap(row)
		id, _ := obj["id"].(string)
		out[id] = obj
	}
	return out
}
