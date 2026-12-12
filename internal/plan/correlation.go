// SPDX-License-Identifier: AGPL-3.0-only

package plan

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// This controller's correlation metadata on the Fleet records it creates.
// Fleet ignores metadata, so none of this is a Fleet API concept. Labels
// carry what the controller selects and matches on; annotations carry the
// observation a record was created from.
const (
	// LabelSource is the NetBoxSource's sourceID.
	LabelSource = "netbox.miloapis.com/source"
	// LabelType is the NetBox collection, with "/" written as "." so it is
	// a valid label value, for example dcim.devices.
	LabelType = "netbox.miloapis.com/type"
	// LabelID is the NetBox record ID.
	LabelID = "netbox.miloapis.com/id"

	AnnotationSnapshotDigest  = "netbox.miloapis.com/snapshot-digest"
	AnnotationMappingRevision = "netbox.miloapis.com/mapping-revision"
	AnnotationObservedAt      = "netbox.miloapis.com/observed-at"
	// AnnotationAppliedDigest is the sha256 of the labels, spec and display
	// name this controller last applied. A record whose digest and owned values
	// match the plan is Unchanged and is not applied again; the other annotations
	// then keep describing the observation those fields came from.
	AnnotationAppliedDigest = "netbox.miloapis.com/applied-digest"
	UnconfirmedCreateDigest = "unconfirmed-create"
	AnnotationDisplayName   = "kubernetes.io/display-name"
)

// AppliedDigest is the digest of an applied configuration's labels, spec and
// display name. It excludes the other annotations, which change with every
// observation.
func AppliedDigest(obj *unstructured.Unstructured) string {
	fields := map[string]any{"labels": obj.GetLabels(), "spec": obj.Object["spec"]}
	if name, ok := obj.GetAnnotations()[AnnotationDisplayName]; ok {
		fields["displayName"] = name
	}
	data, _ := json.Marshal(fields)
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// SourceKey identifies one NetBox record of one source.
type SourceKey struct {
	// Source is the sourceID.
	Source string
	// Type is the NetBox collection, such as dcim/devices.
	Type string
	// ID is the NetBox record ID.
	ID string
}

// String is the record's key within the source, such as dcim/devices/12.
func (k SourceKey) String() string { return k.Type + "/" + k.ID }

// qualified includes the source, for indexing records across sources.
func (k SourceKey) qualified() string { return k.Source + "/" + k.Type + "/" + k.ID }

// Labels returns the correlation labels.
func (k SourceKey) Labels() map[string]string {
	return map[string]string{LabelSource: k.Source, LabelType: strings.ReplaceAll(k.Type, "/", "."), LabelID: k.ID}
}

// KeyOf returns the correlation key of a Fleet record, and false when the
// record does not carry this controller's labels. Records without them were
// not written by this controller and are never adopted.
func KeyOf(obj *unstructured.Unstructured) (SourceKey, bool) {
	labels := obj.GetLabels()
	key := SourceKey{Source: labels[LabelSource], Type: strings.ReplaceAll(labels[LabelType], ".", "/"), ID: labels[LabelID]}
	return key, key.Source != "" && key.Type != "" && key.ID != ""
}

// NamePrefix starts every name this controller generates.
const NamePrefix = "netbox-"

// Name is this controller's naming rule: "netbox-" and the first 24 hex digits
// of the sha256 of the versioned, newline-separated tuple (sourceID,
// collection, id, Fleet kind). It depends only on the source record and the
// kind, never on mutable NetBox names, so NetBox renames never rename Fleet
// records, and a claim and device from one NetBox device get distinct names.
// Changing the sourceID changes every name, which is why it is immutable.
// This is not a Fleet convention.
func Name(key SourceKey, kind string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("netbox-provider-name/v1\n%s\n%s\n%s\n%s", key.Source, key.Type, key.ID, kind)))
	return NamePrefix + hex.EncodeToString(sum[:])[:24]
}

const maxDisplayName = 253

func displayAnnotation(name string) string {
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(name, "")))
	if len(name) <= maxDisplayName {
		return name
	}
	cut := maxDisplayName - len("…")
	for cut > 0 && !utf8.RuneStart(name[cut]) {
		cut--
	}
	return strings.TrimSpace(name[:cut]) + "…"
}

func ownsField(obj *unstructured.Unstructured, foreign bool, path ...string) bool {
	for _, entry := range obj.GetManagedFields() {
		if entry.Subresource != "" || (entry.Manager == FieldManager) == foreign {
			continue
		}
		if !foreign && entry.Operation != metav1.ManagedFieldsOperationApply {
			continue
		}
		var tree map[string]any
		if entry.FieldsV1 == nil || json.Unmarshal(entry.FieldsV1.GetRawBytes(), &tree) != nil {
			if foreign {
				return true
			}
			continue
		}
		if _, found, _ := unstructured.NestedFieldNoCopy(tree, path...); found {
			return true
		}
	}
	return false
}

func displayNamePath() []string {
	return []string{"f:metadata", "f:annotations", "f:" + AnnotationDisplayName}
}

func setDisplayName(obj *unstructured.Unstructured, name string, present bool) {
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	delete(annotations, AnnotationDisplayName)
	if present {
		annotations[AnnotationDisplayName] = name
	}
	obj.SetAnnotations(annotations)
}

func yieldDisplayName(current, candidate *unstructured.Unstructured) {
	if _, ok := candidate.GetAnnotations()[AnnotationDisplayName]; !ok || !ownsField(current, true, displayNamePath()...) {
		return
	}
	setDisplayName(candidate, "", false)
	annotations := candidate.GetAnnotations()
	annotations[AnnotationAppliedDigest] = AppliedDigest(candidate)
	candidate.SetAnnotations(annotations)
}

func appliedDisplayName(current, before *unstructured.Unstructured) {
	name, ok := current.GetAnnotations()[AnnotationDisplayName]
	setDisplayName(before, name, ok && ownsField(current, false, displayNamePath()...))
}
