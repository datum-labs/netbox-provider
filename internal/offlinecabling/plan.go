// Package offlinecabling produces private comparisons for synthetic, prequalified inputs only.
package offlinecabling

import (
	"encoding/json"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

type Code string

const (
	OK          Code = "Compared"
	Invalid     Code = "InvalidObservation"
	ScopeDenied Code = "ScopeDenied"
	Incomplete  Code = "IncompleteObservation"
	Ineligible  Code = "IneligibleTarget"
	Ownership   Code = "OwnershipUnknownOrForeign"
)

type Key struct {
	Collection string
	ID         int64
}
type End struct {
	Type string
	ID   int64
}
type Length struct{ Value, Unit string }
type Facts struct {
	Length       *Length
	Color, Label string
}
type Owner uint8

const (
	Unknown Owner = iota
	Unowned
	Exclusive
	Foreign
)

type Binding struct {
	Site                                int64
	Device                              int64
	Ends                                [2]End
	Eligible                            bool
	Previous                            Facts
	LengthOwner, ColorOwner, LabelOwner Owner
}
type Scope struct {
	Source         string
	Site           int64
	QualifiedUnits map[string]bool
	Rows           map[Key]Binding
	LocalEnds      map[End]int64
	EndDevices     map[End]int64
}
type Delta struct {
	Key           Key
	Before, After Facts
}
type Report struct {
	Code Code
	Rows int
}

func number(value any) int64 {
	num, ok := value.(json.Number)
	if !ok {
		return 0
	}
	id, err := num.Int64()
	if err != nil || id <= 0 {
		return 0
	}
	return id
}
func member(value any, key string) any { obj, _ := value.(map[string]any); return obj[key] }
func blank(value any) bool             { return value == nil || value == "" }
func permitted(owner Owner, present bool) bool {
	return owner == Exclusive || owner == Unowned && !present
}

var colorPattern = regexp.MustCompile(`^[a-fA-F0-9]{6}$`)

func qualified(unit string, scope Scope) bool {
	switch unit {
	case "mm", "cm", "m", "km", "in", "ft", "yd", "mi":
		return scope.QualifiedUnits[unit]
	}
	return false
}
func supportedEnd(end End) bool {
	switch end.Type {
	case "dcim.interface", "dcim.powerport", "dcim.poweroutlet", "dcim.consoleport", "dcim.consoleserverport", "dcim.frontport", "dcim.rearport", "dcim.powerfeed":
		return end.ID > 0
	}
	return false
}
func sameLength(left, right *Length) bool {
	return left == right || left != nil && right != nil && *left == *right
}

func shape(value any, keys ...string) bool {
	obj, ok := value.(map[string]any)
	if !ok {
		return false
	}
	for key, value := range obj {
		if !slices.Contains(keys, key) {
			return false
		}
		if key == "display" || key == "name" {
			if _, ok := value.(string); !ok {
				return false
			}
		}
	}
	return true
}

func choiceShape(value any) bool {
	if !shape(value, "value", "label") {
		return false
	}
	label, present := value.(map[string]any)["label"]
	_, ok := label.(string)
	return !present || ok
}

func siteEvidence(obj map[string]any, site int64) bool {
	ref, present := obj["site"]
	return !present || shape(ref, "id", "name", "display") && number(member(ref, "id")) == site
}

func deviceEvidence(obj map[string]any, device, site int64) bool {
	ref, present := obj["device"]
	if !present {
		return true
	}
	return device > 0 && shape(ref, "id", "name", "display", "site") && number(member(ref, "id")) == device && siteEvidence(ref.(map[string]any), site)
}

func endpointEvidence(obj map[string]any, end End, scope Scope) bool {
	if !shape(obj, "object_id", "object_type", "object", "site", "device") || !siteEvidence(obj, scope.Site) || !deviceEvidence(obj, scope.EndDevices[end], scope.Site) {
		return false
	}
	ref, present := obj["object"]
	if !present {
		return true
	}
	if !shape(ref, "id", "name", "display", "site", "device") || number(member(ref, "id")) != end.ID {
		return false
	}
	nested := ref.(map[string]any)
	return siteEvidence(nested, scope.Site) && deviceEvidence(nested, scope.EndDevices[end], scope.Site)
}

// Compare accepts a complete, single NetBox list page for exactly the approved
// keys of one collection. No partial result or diagnostic containing data is returned.
func Compare(scope Scope, source, collection string, page []byte) ([]Delta, Report) {
	fail := func(code Code) ([]Delta, Report) { return nil, Report{Code: code} }
	if scope.Source == "" || source != scope.Source || scope.Site <= 0 || len(scope.Rows) == 0 {
		return fail(ScopeDenied)
	}
	switch collection {
	case "dcim/cables", "dcim/front-ports", "dcim/rear-ports":
	default:
		return fail(ScopeDenied)
	}
	obj, ok := readJSON(page)
	if !ok || !shape(obj, "results", "next", "previous", "count") {
		return fail(Invalid)
	}
	rows, ok := obj["results"].([]any)
	next, hasNext := obj["next"]
	prev, hasPrev := obj["previous"]
	if !ok || !hasNext || !hasPrev || next != nil || prev != nil || len(rows) != len(scope.Rows) || number(obj["count"]) != int64(len(rows)) {
		return fail(Incomplete)
	}
	var changes []Delta
	var hasIneligible bool
	seen := map[Key]bool{}
	for _, raw := range rows {
		row, _ := raw.(map[string]any)
		key := Key{collection, number(row["id"])}
		binding, ok := scope.Rows[key]
		if !ok || key.ID == 0 || seen[key] || binding.Site != scope.Site {
			return fail(ScopeDenied)
		}
		seen[key] = true
		if !siteEvidence(row, scope.Site) {
			return fail(ScopeDenied)
		}
		eligible := binding.Eligible
		after := binding.Previous
		if collection == "dcim/cables" {
			if !shape(row, "id", "site", "name", "display", "label", "a_terminations", "b_terminations", "status", "length", "length_unit", "color") {
				return fail(ScopeDenied)
			}
			if label, found := row["label"]; found && label != nil {
				if _, ok := label.(string); !ok {
					return fail(Invalid)
				}
			}
			seenEnds := map[End]bool{}
			for index, side := range []string{"a_terminations", "b_terminations"} {
				ends, ok := row[side].([]any)
				if !ok || len(ends) == 0 {
					return fail(Incomplete)
				}
				for _, rawEnd := range ends {
					endpoint, ok := rawEnd.(map[string]any)
					endType, _ := endpoint["object_type"].(string)
					end := End{endType, number(endpoint["object_id"])}
					if !ok || end.ID <= 0 || seenEnds[end] || !endpointEvidence(endpoint, end, scope) {
						return fail(ScopeDenied)
					}
					seenEnds[end] = true
					if end.Type == "circuits.circuittermination" {
						eligible = false
					} else if !supportedEnd(end) || scope.LocalEnds[end] != scope.Site {
						return fail(ScopeDenied)
					}
					if len(ends) > 1 {
						eligible = false
					} else if end != binding.Ends[index] {
						return fail(ScopeDenied)
					}
				}
			}
			if !choiceShape(row["status"]) {
				return fail(Invalid)
			}
			switch member(row["status"], "value") {
			case "planned":
				eligible = false
			case "connected":
			default:
				return fail(Invalid)
			}
			length, hasLength := row["length"]
			unitRaw, hasUnit := row["length_unit"]
			color, hasColor := row["color"]
			if !hasLength || !hasUnit || !hasColor {
				return fail(Incomplete)
			}
			after.Length = nil
			if !blank(length) || !blank(unitRaw) {
				value, valid := exactDecimal(length)
				unit, _ := member(unitRaw, "value").(string)
				if !valid || !choiceShape(unitRaw) || !qualified(unit, scope) {
					return fail(Invalid)
				}
				after.Length = &Length{value, unit}
			}
			after.Color = ""
			if !blank(color) {
				text, ok := color.(string)
				if !ok || !colorPattern.MatchString(text) {
					return fail(Invalid)
				}
				after.Color = strings.ToLower(text)
			}
			if !sameLength(after.Length, binding.Previous.Length) && !permitted(binding.LengthOwner, binding.Previous.Length != nil) || after.Color != binding.Previous.Color && !permitted(binding.ColorOwner, binding.Previous.Color != "") {
				return fail(Ownership)
			}
		} else {
			if !shape(row, "id", "site", "device", "label", "name", "display") || binding.Device <= 0 || row["device"] == nil || !deviceEvidence(row, binding.Device, scope.Site) {
				return fail(ScopeDenied)
			}
			value, present := row["label"]
			if !present {
				return fail(Incomplete)
			}
			after.Label = ""
			if value != nil {
				text, ok := value.(string)
				if !ok || utf8.RuneCountInString(text) > 100 || strings.IndexFunc(text, unicode.IsControl) >= 0 {
					return fail(Invalid)
				}
				if strings.TrimSpace(text) != "" {
					after.Label = text
				}
			}
			if after.Label != binding.Previous.Label && !permitted(binding.LabelOwner, binding.Previous.Label != "") {
				return fail(Ownership)
			}
		}
		if !eligible {
			hasIneligible = true
			continue
		}
		if !sameLength(after.Length, binding.Previous.Length) || after.Color != binding.Previous.Color || after.Label != binding.Previous.Label {
			changes = append(changes, Delta{key, binding.Previous, after})
		}
	}
	if hasIneligible {
		return fail(Ineligible)
	}
	sort.Slice(changes, func(left, right int) bool { return changes[left].Key.ID < changes[right].Key.ID })
	return changes, Report{OK, len(rows)}
}

// InputFailure drops the entire external error; no message, URL or body is copied.
func InputFailure(_ error) Report { return Report{Code: Incomplete} }
