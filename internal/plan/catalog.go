// SPDX-License-Identifier: AGPL-3.0-only

package plan

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	netboxv1alpha1 "go.miloapis.com/netbox-provider/api/v1alpha1"
	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/netbox"
)

// Reasons for the hardware catalog.
const (
	ReasonManufacturerAbsent       = "ManufacturerAbsent"
	ReasonCanonicalNameInvalid     = "CanonicalNameInvalid"
	ReasonCanonicalNameCollision   = "CanonicalNameCollision"
	ReasonModelKeyInvalid          = "ModelKeyInvalid"
	ReasonModelKeyCollision        = "ModelKeyCollision"
	ReasonTemplatesInvalid         = "TemplatesInvalid"
	ReasonCatalogDuplicate         = "CatalogDuplicate"
	ReasonDeviceTypeHeightMismatch = "DeviceTypeHeightMismatch"
	deviceTypeReboundMessage       = "NetBox moved the device to another device type; Fleet never removes or rebinds a Device's deviceTypeRef"
	deviceTypeManufacturerMessage  = "the device type's manufacturer changed in NetBox; Fleet keeps a DeviceType's manufacturerRef immutable"
	deviceTypeModelMessage         = "the device type's model key changed in NetBox; Fleet keeps a DeviceType's model immutable"
)

// Source record types for the catalog.
const (
	TypeManufacturer = netbox.CollectionManufacturers
	TypeDeviceType   = netbox.CollectionDeviceTypes
)

// canonicalName is Fleet's Manufacturer canonicalName rule: printable ASCII,
// starting with a letter or digit and not ending in a space.
var canonicalName = regexp.MustCompile(`^[A-Za-z0-9]([ -~]*[!-~])?$`)

var templateTypes = map[string]string{
	netbox.CollectionInterfaceTemplates:         fleet.ComponentNetworkPort,
	netbox.CollectionPowerPortTemplates:         fleet.ComponentPowerInlet,
	netbox.CollectionPowerOutletTemplates:       fleet.ComponentPowerOutlet,
	netbox.CollectionConsolePortTemplates:       fleet.ComponentConsolePort,
	netbox.CollectionConsoleServerPortTemplates: fleet.ComponentConsoleServerPort,
	netbox.CollectionFrontPortTemplates:         fleet.ComponentFrontPort,
	netbox.CollectionRearPortTemplates:          fleet.ComponentRearPort,
	netbox.CollectionModuleBayTemplates:         fleet.ComponentModule,
	netbox.CollectionDeviceBayTemplates:         fleet.ComponentDeviceBay,
	netbox.CollectionInventoryItemTemplates:     fleet.ComponentInventoryItem,
}

// ModelKey is the normalized model key of a NetBox device type: its slug,
// or its model when it has no slug, lowercased, with every run of characters
// other than ASCII letters and digits replaced by one hyphen, and hyphens
// trimmed from both ends. "Example 1U_Server" and "example-1u-server" both
// become "example-1u-server".
func ModelKey(slug, model string) string {
	source := slug
	if source == "" {
		source = model
	}
	var out strings.Builder
	pending := false
	for _, r := range strings.ToLower(source) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			if pending && out.Len() > 0 {
				out.WriteByte('-')
			}
			pending = false
			out.WriteRune(r)
			continue
		}
		pending = true
	}
	return out.String()
}

// usedDeviceTypes returns the device types of devices the mapping classifies
// as physical. Only those types, and their manufacturers, are imported.
func (b *builder) usedDeviceTypes() map[int64]bool {
	mappings := map[int64]netboxv1alpha1.DeviceMapping{}
	for _, m := range b.in.Mapping.Devices {
		mappings[m.ID] = m
	}
	excludedRoles := map[string]bool{}
	for _, e := range b.in.Mapping.Exclusions {
		for _, slug := range e.RoleSlugs {
			excludedRoles[slug] = true
		}
	}
	used := map[int64]bool{}
	for _, d := range b.in.Snapshot.Devices {
		m, ok := mappings[d.ID]
		if !ok || m.Classification != netboxv1alpha1.DeviceClassificationPhysical || d.DeviceType == nil {
			continue
		}
		if d.Role != nil && excludedRoles[d.Role.Slug] {
			continue
		}
		used[d.DeviceType.ID] = true
	}
	return used
}

// catalog plans the Manufacturers and DeviceTypes of the used device types.
func (b *builder) catalog() {
	used := b.usedDeviceTypes()
	manufacturers := map[int64]netbox.Manufacturer{}
	for _, m := range b.in.Snapshot.Manufacturers {
		manufacturers[m.ID] = m
	}
	var types []netbox.DeviceType
	usedManufacturer := map[int64]bool{}
	for _, t := range b.in.Snapshot.DeviceTypes {
		if used[t.ID] {
			types = append(types, t)
			if t.Manufacturer != nil {
				usedManufacturer[t.Manufacturer.ID] = true
			}
		}
	}
	var manufacturerIDs []int64
	for id := range usedManufacturer {
		manufacturerIDs = append(manufacturerIDs, id)
	}
	sort.Slice(manufacturerIDs, func(i, j int) bool { return manufacturerIDs[i] < manufacturerIDs[j] })

	byCanonical := map[string][]*Candidate{}
	for _, id := range manufacturerIDs {
		source := TypeManufacturer + "/" + strconv.FormatInt(id, 10)
		m, ok := manufacturers[id]
		if !ok {
			b.record(source, netboxv1alpha1.RecordStateUnresolved, ReasonManufacturerAbsent, "the manufacturer is not in the snapshot")
			continue
		}
		if len(m.Name) > 253 || !canonicalName.MatchString(m.Name) {
			b.record(source, netboxv1alpha1.RecordStateUnresolved, ReasonCanonicalNameInvalid,
				"the manufacturer's name is not printable ASCII of at most 253 characters, starting with a letter or digit and not ending in a space, as Fleet requires; it is never altered to fit")
			continue
		}
		c := b.add(fleet.KindManufacturer, source, m.Name, fleet.ManufacturerSpec{DisplayName: m.Name, CanonicalName: m.Name}, b.ref(TypeManufacturer, id))
		b.manufacturerByID[id] = c
		b.canonical[c.Name] = m.Name
		byCanonical[strings.ToLower(m.Name)] = append(byCanonical[strings.ToLower(m.Name)], c)
	}
	for _, group := range byCanonical {
		quarantineGroup(group, ReasonCanonicalNameCollision, "NetBox manufacturers %s have the same canonical name ignoring case; none is written until they are merged or renamed")
	}

	byKey := map[string][]*Candidate{}
	for _, t := range types {
		source := TypeDeviceType + "/" + strconv.FormatInt(t.ID, 10)
		unresolved := func(reason, message string) {
			b.record(source, netboxv1alpha1.RecordStateUnresolved, reason, message)
		}
		if t.Manufacturer == nil {
			unresolved(ReasonManufacturerAbsent, "the device type has no manufacturer")
			continue
		}
		manufacturer, ok := b.manufacturerByID[t.Manufacturer.ID]
		if !ok {
			unresolved(ReasonDependencyBlocked, "the device type's manufacturer is not planned")
			continue
		}
		if t.Model == "" {
			unresolved(ReasonModelAbsent, "the device type has no model")
			continue
		}
		key := ModelKey(t.Slug, t.Model)
		if key == "" || len(key) > 253 {
			unresolved(ReasonModelKeyInvalid, "the device type's slug and model yield no model key of 1 to 253 characters")
			continue
		}
		if len(t.Model) > 253 {
			unresolved(ReasonFieldTooLong, "the device type's model exceeds Fleet's 253 character limit")
			continue
		}
		templates, problem := b.componentTemplates(t.ID)
		if problem != "" {
			unresolved(ReasonTemplatesInvalid, "the device type's component templates cannot be recorded exactly: "+problem)
			continue
		}
		spec := fleet.DeviceTypeSpec{
			DisplayName:        t.Model,
			ManufacturerRef:    fleet.LocalReference{Name: manufacturer.Name},
			Model:              key,
			ComponentTemplates: templates,
		}
		shape := fleet.ModelShape{}
		if t.UHeight != nil && *t.UHeight >= 0 && *t.UHeight <= 100 {
			h := float64(*t.UHeight)
			shape.HeightUnits = &h
		}
		if t.IsFullDepth != nil {
			v := *t.IsFullDepth
			shape.FullDepth = &v
		}
		if shape != (fleet.ModelShape{}) {
			spec.ModelShape = &shape
		}
		c := b.add(fleet.KindDeviceType, source, t.Model, spec, b.ref(TypeDeviceType, t.ID), manufacturer.Key())
		b.deviceTypeByID[t.ID] = c
		group := manufacturer.Name + "/" + key
		byKey[group] = append(byKey[group], c)
	}
	for _, group := range byKey {
		quarantineGroup(group, ReasonModelKeyCollision, "NetBox device types %s of one manufacturer have the same model key; none is written until they are told apart")
	}
}

// quarantineGroup quarantines every candidate of a group of two or more,
// naming their sources.
func quarantineGroup(group []*Candidate, reason, format string) {
	if len(group) < 2 {
		return
	}
	var sources []string
	for _, c := range group {
		sources = append(sources, c.Source)
	}
	sort.Strings(sources)
	for _, c := range group {
		c.Action, c.Reason, c.Message = ActionQuarantined, reason, fmt.Sprintf(format, strings.Join(sources, ", "))
	}
}

// componentTemplates returns a device type's nominal components, or why they
// cannot be recorded exactly.
func (b *builder) componentTemplates(deviceType int64) ([]fleet.ComponentTemplate, string) {
	var out []fleet.ComponentTemplate
	for _, collection := range netbox.TemplateCollections {
		for _, t := range b.in.Snapshot.Templates[collection] {
			if t.DeviceType == nil || t.DeviceType.ID != deviceType {
				continue
			}
			if collection == netbox.CollectionInterfaceTemplates && logicalInterfaceTypes[netbox.ChoiceValue(t.Type)] {
				continue
			}
			c := fleet.ComponentTemplate{ID: componentID(collection, t.ID), Name: t.Name, Type: templateTypes[collection]}
			if c.Name == "" {
				c.Name = c.ID
			}
			if collection != netbox.CollectionModuleBayTemplates && collection != netbox.CollectionDeviceBayTemplates && collection != netbox.CollectionInventoryItemTemplates {
				c.Connector = netbox.ChoiceValue(t.Type)
			}
			if tooLong(c.Name, c.Connector) {
				return nil, c.ID + " has a field longer than Fleet's 253 character limit"
			}
			if t.Positions != nil || collection == netbox.CollectionRearPortTemplates {
				if t.Positions == nil || *t.Positions < 1 || *t.Positions > 256 {
					return nil, c.ID + " has no position count from 1 to 256; it is never inferred"
				}
				c.Positions = int32(*t.Positions)
			}
			out = append(out, c)
		}
	}
	if len(out) > maxComponents {
		return nil, fmt.Sprintf("%d templates exceed Fleet's limit of %d", len(out), maxComponents)
	}
	return out, ""
}

// catalogDuplicates quarantines a planned Manufacturer or DeviceType that a
// record from another writer already describes. Fleet cannot enforce that
// uniqueness across objects, so a human decides which record to keep. It runs
// on every reconcile, before records are compared with what exists, so a
// duplicate that appears after this controller's record was written also
// quarantines it, and nothing more is applied to it. Neither record is changed
// or deleted.
//
// A Manufacturer matches when its canonical name equals another writer's
// canonical name or one of its aliases, ignoring case. A DeviceType matches
// when its manufacturer matches the other type's manufacturer that way and the
// model keys are equal after the same normalization.
func (b *builder) catalogDuplicates() {
	ours := func(obj *unstructured.Unstructured) bool {
		ref, ok := KeyOf(obj)
		return ok && ref.Source == b.in.System
	}
	// otherNames maps a lowercased canonical name or alias to the other
	// writer's Manufacturer; namesOf lists every existing Manufacturer's
	// lowercased canonical name and aliases.
	otherNames := map[string]string{}
	namesOf := map[string][]string{}
	for i := range b.in.Existing[fleet.KindManufacturer] {
		obj := &b.in.Existing[fleet.KindManufacturer][i]
		canonical, _, _ := unstructured.NestedString(obj.Object, "spec", "canonicalName")
		aliases, _, _ := unstructured.NestedStringSlice(obj.Object, "spec", "aliases")
		names := []string{strings.ToLower(canonical)}
		for _, alias := range aliases {
			names = append(names, strings.ToLower(alias))
		}
		namesOf[obj.GetName()] = names
		if !ours(obj) {
			for _, name := range names {
				otherNames[name] = obj.GetName()
			}
		}
	}
	for _, c := range b.plan.Candidates {
		// Before reconcile, every planned record is ActionCreate, whether or
		// not it already exists; anything else was quarantined earlier.
		if c.Kind != fleet.KindManufacturer || c.Action != ActionCreate {
			continue
		}
		if other, ok := otherNames[strings.ToLower(b.canonical[c.Name])]; ok {
			c.Action, c.Reason = ActionQuarantined, ReasonCatalogDuplicate
			c.Message = fmt.Sprintf("Manufacturer %q from another writer already names %q, as this controller's Manufacturer %q does; neither is changed, and this one is not written until someone decides which to keep", other, b.canonical[c.Name], c.Name)
		}
	}
	otherTypes := map[string]string{}
	for i := range b.in.Existing[fleet.KindDeviceType] {
		obj := &b.in.Existing[fleet.KindDeviceType][i]
		if ours(obj) {
			continue
		}
		manufacturer, _, _ := unstructured.NestedString(obj.Object, "spec", "manufacturerRef", "name")
		model, _, _ := unstructured.NestedString(obj.Object, "spec", "model")
		for _, name := range namesOf[manufacturer] {
			otherTypes[name+"/"+ModelKey("", model)] = obj.GetName()
		}
	}
	for _, c := range b.plan.Candidates {
		if c.Kind != fleet.KindDeviceType || c.Action != ActionCreate {
			continue
		}
		manufacturer, _, _ := unstructured.NestedString(c.Object.Object, "spec", "manufacturerRef", "name")
		model, _, _ := unstructured.NestedString(c.Object.Object, "spec", "model")
		if other, ok := otherTypes[strings.ToLower(b.canonical[manufacturer])+"/"+ModelKey("", model)]; ok {
			c.Action, c.Reason = ActionQuarantined, ReasonCatalogDuplicate
			c.Message = fmt.Sprintf("DeviceType %q from another writer already describes %s %s, as this controller's DeviceType %q does; neither is changed, and this one is not written until someone decides which to keep", other, b.canonical[manufacturer], model, c.Name)
		}
	}
}

// attachDeviceTypes sets each planned Device's and DeviceClaim's
// deviceTypeRef. A Device whose type is not written in this plan keeps the
// reference it already has, since Fleet never lets one be removed; without
// one, its claim is unresolved and blocks it. A Device whose NetBox type
// changed keeps its reference and is quarantined after reconciliation: Fleet
// never rebinds it.
//
// A DeviceClaim names the type its Device names, so Fleet matches the
// arriving Device to its slot: the existing Device's reference, or else the
// DeviceType planned for the NetBox device type. A claim that names a planned
// DeviceType depends on it, so the type is applied first; Fleet refuses a
// claim whose DeviceType does not exist. A claim whose type cannot be named
// is unresolved and not written, and its Device is blocked with it. An
// existing claim without a reference, written before Fleet required one,
// gains it in place on its next Update.
func (b *builder) attachDeviceTypes() {
	usable := func(c *Candidate) bool {
		return c != nil && (c.Action == ActionCreate || c.Action == ActionUpdate || c.Action == ActionUnchanged)
	}
	existing := map[string]*unstructured.Unstructured{}
	for i := range b.in.Existing[fleet.KindDevice] {
		obj := &b.in.Existing[fleet.KindDevice][i]
		existing[obj.GetName()] = obj
	}
	for _, c := range b.plan.Candidates {
		typeID, ok := b.deviceTypeOf[c]
		if (c.Kind != fleet.KindDevice && c.Kind != fleet.KindDeviceClaim) || !ok {
			continue
		}
		want, blocked := "", ""
		tc := b.deviceTypeByID[typeID]
		switch {
		case tc == nil:
			blocked = TypeDeviceType + "/" + strconv.FormatInt(typeID, 10) + " is not planned; see its record"
		case !usable(tc):
			blocked = fmt.Sprintf("%s is not written: %s", tc.Key(), tc.Reason)
		default:
			manufacturer, _, _ := unstructured.NestedString(tc.Object.Object, "spec", "manufacturerRef", "name")
			switch m := b.byKey[fleet.KindManufacturer+"/"+manufacturer]; {
			case m == nil:
				blocked = fmt.Sprintf("%s/%s is not planned", fleet.KindManufacturer, manufacturer)
			case !usable(m):
				blocked = fmt.Sprintf("%s is not written: %s", m.Key(), m.Reason)
			default:
				want = tc.Name
			}
		}
		if c.Kind == fleet.KindDeviceClaim {
			ref, reason, message := b.claimType(c, tc, want, blocked, existing)
			if ref == "" {
				if c.Action == ActionCreate {
					c.Action, c.Reason, c.Message = ActionUnresolved, reason, message
				}
				continue
			}
			if ref == want {
				c.DependsOn = append(c.DependsOn, tc.Key())
			}
			setTypeRef(c, ref)
			continue
		}
		current := ""
		if obj := existing[c.Name]; obj != nil {
			current, _, _ = unstructured.NestedString(obj.Object, "spec", "deviceTypeRef", "name")
		}
		ref := want
		switch {
		case current != "" && want != "" && current != want:
			ref = current
			b.rebound[c] = true
		case current != "":
			ref = current
		case want != "":
			c.DependsOn = append(c.DependsOn, tc.Key())
		}
		if ref == "" {
			continue
		}
		setTypeRef(c, ref)
	}
}

func setTypeRef(c *Candidate, ref string) {
	_ = unstructured.SetNestedField(c.Object.Object, map[string]any{"name": ref}, "spec", "deviceTypeRef")
	annotations := c.Object.GetAnnotations()
	annotations[AnnotationAppliedDigest] = AppliedDigest(c.Object)
	c.Object.SetAnnotations(annotations)
}

// claimType returns the DeviceType a claim names, or why it can name none.
// It is the type its existing Device names; else the type this plan writes
// for the device's NetBox type; else the type the stored claim already
// names, so a claim is not stranded when its NetBox type stops being
// written. A claim whose reference Fleet's admission checks, on create or
// when it changes, must name a DeviceType that exists, is not being deleted
// and, for RackUnits placement, records the claim's height when it records
// one; otherwise Fleet would refuse the write.
func (b *builder) claimType(c, tc *Candidate, want, blocked string, devices map[string]*unstructured.Unstructured) (string, string, string) {
	var stored *unstructured.Unstructured
	for i := range b.in.Existing[fleet.KindDeviceClaim] {
		if obj := &b.in.Existing[fleet.KindDeviceClaim][i]; obj.GetName() == c.Name {
			stored = obj
		}
	}
	storedRef := ""
	if stored != nil {
		storedRef, _, _ = unstructured.NestedString(stored.Object, "spec", "deviceTypeRef", "name")
		b.standing[c.Key()] = true
	}
	ref := ""
	if obj := devices[b.claimDevice[c]]; obj != nil {
		ref, _, _ = unstructured.NestedString(obj.Object, "spec", "deviceTypeRef", "name")
	}
	if ref == "" {
		ref = want
	}
	if ref == "" {
		ref = storedRef
	}
	if ref == "" {
		return "", ReasonDeviceTypeUnavailable, "Fleet requires a DeviceClaim to name its DeviceType, and this device's type has none: " + blocked
	}
	if stored != nil && storedRef == ref {
		return ref, "", ""
	}
	var spec map[string]any
	if ref == want {
		spec, _ = tc.Object.Object["spec"].(map[string]any)
	} else {
		var model *unstructured.Unstructured
		for i := range b.in.Existing[fleet.KindDeviceType] {
			if obj := &b.in.Existing[fleet.KindDeviceType][i]; obj.GetName() == ref {
				model = obj
			}
		}
		switch {
		case model == nil:
			return "", ReasonDeviceTypeUnavailable, fmt.Sprintf("DeviceType %s does not exist in the target namespace, and Fleet refuses a claim that names it", ref)
		case model.GetDeletionTimestamp() != nil:
			return "", ReasonDeviceTypeUnavailable, fmt.Sprintf("DeviceType %s is being deleted, and Fleet refuses a claim that names it", ref)
		}
		spec, _ = model.Object["spec"].(map[string]any)
	}
	scope, _, _ := unstructured.NestedString(c.Object.Object, "spec", "placement", "scope")
	height, hasHeight, _ := unstructured.NestedFieldNoCopy(c.Object.Object, "spec", "placement", "height")
	units, hasUnits, _ := unstructured.NestedFieldNoCopy(spec, "modelShape", "heightUnits")
	if scope == string(netboxv1alpha1.PlacementScopeRackUnits) && hasHeight && hasUnits {
		claimed, ok1 := number(height)
		recorded, ok2 := number(units)
		if ok1 && ok2 && claimed != recorded {
			return "", ReasonDeviceTypeHeightMismatch, fmt.Sprintf("the claim spans %vU but DeviceType %s records %vU, and Fleet refuses a claim whose height differs from its model's", claimed, ref, recorded)
		}
	}
	return ref, "", ""
}

func number(v any) (float64, bool) {
	switch n := v.(type) {
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	case int:
		return float64(n), true
	case float64:
		return n, true
	}
	return 0, false
}
