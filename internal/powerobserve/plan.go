package powerobserve

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"regexp"
	"strconv"
	"strings"
)

type Profile struct{ Version, SchemaSHA256, ProjectionSHA256 string }
type Scope struct {
	Profile                            Profile
	SourceComplete, FleetListsComplete bool
	Panels, Feeds, Ports, Outlets      []json.RawMessage
}

type Decision struct {
	Collection, State, Reason string
	ID                        int64
	Values                    map[string]any
	Unset                     []string
}

type Result struct {
	Complete  bool
	Reason    string
	Decisions []Decision
}

func (result Result) Counts() map[string]int {
	counts := map[string]int{}
	for _, decision := range result.Decisions {
		counts[decision.Collection+"/"+decision.State+"/"+decision.Reason]++
	}
	return counts
}

var digest = regexp.MustCompile(`^[a-f0-9]{64}$`)

type field struct {
	key, target, kind string
	nullable          bool
}

var fields = map[string][]field{
	"panels":  {{"site", "siteID", "ref", false}, {"name", "displayName", "name", false}},
	"feeds":   {{"power_panel", "panelID", "ref", false}, {"type", "designation", "designation", false}, {"phase", "phase", "phase", false}, {"max_utilization", "maxUtilizationPercent", "percent", false}, {"status", "status", "status", false}},
	"ports":   {{"device", "deviceID", "ref", false}, {"maximum_draw", "maximumDrawW", "watts", true}, {"allocated_draw", "allocatedDrawW", "watts", true}},
	"outlets": {{"device", "deviceID", "ref", false}, {"power_port", "inletID", "ref", true}, {"feed_leg", "feedLeg", "leg", true}},
}

func noncanonical(name, key string) bool { return name != key && strings.EqualFold(name, key) }

func canonicalRow(row map[string]json.RawMessage, projected []field) bool {
	for name := range row {
		if noncanonical(name, "id") {
			return false
		}
		for _, member := range projected {
			if noncanonical(name, member.key) {
				return false
			}
		}
	}
	return true
}

func exactMember(raw json.RawMessage, key string) json.RawMessage {
	var members map[string]json.RawMessage
	if json.Unmarshal(raw, &members) != nil {
		return nil
	}
	for name := range members {
		if noncanonical(name, key) {
			return nil
		}
	}
	return members[key]
}

func value(kind string, raw json.RawMessage) (any, bool) {
	switch kind {
	case "watts", "percent":
		n, err := strconv.ParseInt(string(raw), 10, 32)
		return n, err == nil && n >= 1 && (kind != "percent" || n <= 100)
	case "ref":
		var id int64
		err := json.Unmarshal(exactMember(raw, "id"), &id)
		return id, err == nil && id > 0
	case "name":
		var name string
		err := json.Unmarshal(raw, &name)
		return name, err == nil && len([]rune(name)) > 0 && len([]rune(name)) <= 253
	}
	var choice string
	if json.Unmarshal(exactMember(raw, "value"), &choice) != nil {
		return nil, false
	}
	switch kind {
	case "designation":
		switch choice {
		case "primary":
			return "Primary", true
		case "redundant":
			return "Redundant", true
		}
	case "phase":
		return choice, choice == "single-phase" || choice == "three-phase"
	case "leg":
		return choice, choice == "A" || choice == "B" || choice == "C"
	case "status":
		return choice, choice == "planned" || choice == "active" || choice == "offline" || choice == "failed"
	}
	return nil, false
}

func (decision *Decision) withhold(state, reason string) {
	decision.State = state
	decision.Reason = reason
	decision.Values = nil
	decision.Unset = nil
}

func Plan(lock Profile, scope Scope) Result {
	if lock.Version != "4.4.0" || !digest.MatchString(lock.SchemaSHA256) || !digest.MatchString(lock.ProjectionSHA256) || lock != scope.Profile {
		return Result{Reason: "ProfileUnqualified"}
	}
	if !scope.SourceComplete || !scope.FleetListsComplete || scope.Panels == nil || scope.Feeds == nil || scope.Ports == nil || scope.Outlets == nil {
		return Result{Reason: "IncompleteObservation"}
	}
	return CompareRows(scope.Panels, scope.Ports, scope.Feeds, scope.Outlets)
}

func CompareRows(panelRows, portRows, feedRows, outletRows []json.RawMessage) Result {
	if panelRows == nil || portRows == nil || feedRows == nil || outletRows == nil {
		return Result{Reason: "IncompleteObservation"}
	}
	result := Result{Complete: true}
	panels := map[int64]bool{}
	inlets := map[int64]int64{}
	blockedDevices := map[int64]bool{}
	owners := map[int]int64{}
	for _, collection := range []struct {
		name string
		rows []json.RawMessage
	}{{"panels", panelRows}, {"ports", portRows}, {"feeds", feedRows}, {"outlets", outletRows}} {
		seen := map[int64]bool{}
		for _, raw := range collection.rows {
			if !jsontext.Value(raw).IsValid() {
				return Result{Reason: "InvalidRowJSON"}
			}
			var row map[string]json.RawMessage
			var id int64
			if json.Unmarshal(raw, &row) != nil || !canonicalRow(row, fields[collection.name]) {
				return Result{Reason: "InvalidRowJSON"}
			}
			if json.Unmarshal(row["id"], &id) != nil || id <= 0 || seen[id] {
				return Result{Reason: "AmbiguousIdentity"}
			}
			seen[id] = true
			decision := Decision{Collection: collection.name, ID: id, State: "Declared", Values: map[string]any{}}
			var deviceID int64
			if collection.name == "ports" || collection.name == "outlets" {
				owner, ok := value("ref", row["device"])
				if !ok {
					return Result{Reason: "UnknownDevice"}
				}
				deviceID = owner.(int64)
				owners[len(result.Decisions)] = deviceID
			}
			for _, f := range fields[collection.name] {
				member, present := row[f.key]
				if !present {
					decision.withhold("Unknown", "Missing/"+f.key)
					break
				}
				if bytes.Equal(bytes.TrimSpace(member), []byte("null")) && f.nullable {
					decision.Unset = append(decision.Unset, f.target)
					continue
				}
				v, ok := value(f.kind, member)
				if !ok {
					decision.withhold("Invalid", "Invalid/"+f.key)
					break
				}
				decision.Values[f.target] = v
			}
			if decision.State == "Declared" {
				switch collection.name {
				case "panels":
					panels[id] = true
				case "ports":
					maximum, maxOK := decision.Values["maximumDrawW"].(int64)
					allocated, allocOK := decision.Values["allocatedDrawW"].(int64)
					if maxOK && allocOK && allocated > maximum {
						decision.withhold("Invalid", "DrawPair")
					} else {
						inlets[id] = deviceID
					}
				case "feeds":
					if decision.Values["status"] == "planned" {
						decision.withhold("Excluded", "NotInstalled")
					} else if !panels[decision.Values["panelID"].(int64)] {
						decision.withhold("Unknown", "PanelUnresolved")
					}
				case "outlets":
					if inlet, ok := decision.Values["inletID"].(int64); ok && inlets[inlet] != deviceID {
						decision.withhold("Unknown", "InletUnresolved")
					}
				}
			}
			if deviceID > 0 && decision.State != "Declared" {
				blockedDevices[deviceID] = true
			}
			result.Decisions = append(result.Decisions, decision)
		}
	}
	for index, owner := range owners {
		if blockedDevices[owner] && result.Decisions[index].State == "Declared" {
			result.Decisions[index].withhold("Unknown", "DeviceProjectionIncomplete")
		}
	}
	return result
}
