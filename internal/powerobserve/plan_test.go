package powerobserve

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestNoncanonicalRowKeysWithholdObservation(t *testing.T) {
	for _, shape := range []struct {
		name, keys string
		rows       func(*Scope) *[]json.RawMessage
	}{
		{"panels", "id site name", func(scope *Scope) *[]json.RawMessage { return &scope.Panels }},
		{"feeds", "id power_panel type phase max_utilization status", func(scope *Scope) *[]json.RawMessage { return &scope.Feeds }},
		{"ports", "id device maximum_draw allocated_draw", func(scope *Scope) *[]json.RawMessage { return &scope.Ports }},
		{"outlets", "id device power_port feed_leg", func(scope *Scope) *[]json.RawMessage { return &scope.Outlets }},
	} {
		for _, key := range strings.Fields(shape.keys) {
			canonical := fmt.Sprintf(`%q:null`, key)
			variant := fmt.Sprintf(`%q:80`, strings.ToUpper(key))
			for index, members := range []string{canonical + "," + variant, variant + "," + canonical, variant} {
				t.Run(fmt.Sprintf("%s/%s/%d", shape.name, key, index), func(t *testing.T) {
					scope := observed()
					scope.Panels = []json.RawMessage{json.RawMessage(`{"id":1,"site":{"id":1},"name":"Example"}`)}
					if key != "id" {
						members = `"id":2,` + members
					}
					if shape.name == "ports" && key != "device" {
						members = `"device":{"id":1},` + members
					}
					if shape.name == "ports" && key == "maximum_draw" {
						members = `"allocated_draw":null,` + members
					}
					rows := shape.rows(&scope)
					*rows = append(*rows, json.RawMessage("{"+members+"}"))
					result := Plan(scope.Profile, scope)
					if result.Complete || result.Reason != "InvalidRowJSON" || len(result.Decisions) != 0 || len(result.Counts()) != 0 {
						t.Fatalf("expected sanitized failure without declarations, unsets or partial counts: %+v", result)
					}
				})
			}
		}
	}
}

func TestAmbiguousRowsNeverDeclareOrUnset(t *testing.T) {
	for _, members := range []string{
		`"allocated_draw":1,"allocated_draw":null`, `"allocated_draw":null,"allocated_draw":1`,
		`"allocated_draw":1,"extra":[{"id":2,"id":3}]`, `"allocated_draw":1,"extra":[{"id":3,"id":2}]`,
	} {
		scope := observed()
		scope.Ports = []json.RawMessage{json.RawMessage(`{"id":3,"device":{"id":4},"maximum_draw":10,` + members + `}`)}
		result := Plan(scope.Profile, scope)
		if result.Complete || result.Reason != "InvalidRowJSON" || len(result.Decisions) != 0 {
			t.Fatal(result)
		}
	}
	for _, members := range []string{`"ID":4`, `"ID":4,"id":5`, `"id":5,"ID":4`, `"id":4,"id":5`, `"id":5,"id":4`} {
		scope := observed()
		scope.Ports = []json.RawMessage{json.RawMessage(`{"id":3,"device":{` + members + `},"maximum_draw":null,"allocated_draw":null}`)}
		result := Plan(scope.Profile, scope)
		if result.Complete || len(result.Decisions) != 0 {
			t.Fatal(result)
		}
	}
	for _, members := range []string{`"VALUE":"A"`, `"VALUE":"B","value":"A"`, `"value":"A","VALUE":"B"`, `"value":"A","value":"B"`, `"value":"B","value":"A"`} {
		scope := observed()
		scope.Outlets = []json.RawMessage{json.RawMessage(`{"id":3,"device":{"id":4},"power_port":null,"feed_leg":{` + members + `}}`)}
		result := Plan(scope.Profile, scope)
		if !result.Complete {
			if result.Reason != "InvalidRowJSON" || len(result.Decisions) != 0 {
				t.Fatal(result)
			}
			continue
		}
		if decision := result.Decisions[0]; decision.State != "Invalid" || decision.Values != nil || decision.Unset != nil {
			t.Fatal(decision)
		}
	}
}

func observed() Scope {
	empty := []json.RawMessage{}
	return Scope{Profile: Profile{"4.4.0", strings.Repeat("a", 64), strings.Repeat("b", 64)}, SourceComplete: true, FleetListsComplete: true, Panels: empty, Feeds: empty, Ports: empty, Outlets: empty}
}

func TestPanelNameUnicode(t *testing.T) {
	for _, name := range []string{"\xff", `\ud800`, `\udfff`, "�", `\ufffd`} {
		scope := observed()
		scope.Panels = []json.RawMessage{json.RawMessage(`{"id":1,"site":{"id":1},"name":"First"}`), json.RawMessage(`{"id":2,"site":{"id":1},"name":"` + name + `"}`)}
		result := Plan(scope.Profile, scope)
		if name == "�" || name == `\ufffd` {
			if !result.Complete || len(result.Decisions) != 2 || result.Decisions[1].Values["displayName"] != "�" {
				t.Fatal(result)
			}
		} else if result.Complete || result.Reason != "InvalidRowJSON" || len(result.Decisions) != 0 || len(result.Counts()) != 0 {
			t.Fatal(result)
		}
	}
}

func TestScopedDeclarations(t *testing.T) {
	scope := observed()
	scope.Panels = []json.RawMessage{json.RawMessage(`{"id":1,"name":"Example","site":{"id":2}}`)}
	scope.Feeds = []json.RawMessage{json.RawMessage(`{"id":3,"power_panel":{"id":1},"status":{"value":"active"},"type":{"value":"redundant"},"phase":{"value":"three-phase"},"max_utilization":100}`)}
	result := Plan(scope.Profile, scope)
	feed := result.Decisions[1]
	if !result.Complete || feed.Values["panelID"] != int64(1) || feed.Values["designation"] != "Redundant" || feed.Values["phase"] != "three-phase" || feed.Values["maxUtilizationPercent"] != int64(100) {
		t.Fatal(result)
	}
	scope.Panels = []json.RawMessage{}
	if reason := Plan(scope.Profile, scope).Decisions[0].Reason; reason != "PanelUnresolved" {
		t.Fatal(reason)
	}
	scope = observed()
	scope.Ports = []json.RawMessage{json.RawMessage(`{"id":4,"device":{"id":5},"maximum_draw":null,"allocated_draw":1}`)}
	scope.Outlets = []json.RawMessage{json.RawMessage(`{"id":6,"device":{"id":5},"power_port":{"id":4},"feed_leg":{"value":"B"}}`)}
	result = Plan(scope.Profile, scope)
	if result.Decisions[1].Values["feedLeg"] != "B" || result.Decisions[0].Unset[0] != "maximumDrawW" || result.Decisions[0].Values["allocatedDrawW"] != int64(1) {
		t.Fatal(result)
	}
	for _, tc := range []struct{ members, reason string }{{`"maximum_draw":500`, "Missing/allocated_draw"}, {`"maximum_draw":0,"allocated_draw":null`, "Invalid/maximum_draw"}, {`"maximum_draw":500,"allocated_draw":501`, "DrawPair"}, {`"maximum_draw":2147483648,"allocated_draw":null`, "Invalid/maximum_draw"}, {`"maximum_draw":1.5,"allocated_draw":null`, "Invalid/maximum_draw"}} {
		scope.Ports[0] = json.RawMessage(`{"id":4,"device":{"id":5},` + tc.members + `}`)
		result = Plan(scope.Profile, scope)
		if got := result.Decisions[0]; got.Reason != tc.reason || got.Values != nil || got.Unset != nil || result.Decisions[1].State == "Declared" {
			t.Fatal(tc, result)
		}
	}
}

func TestProfileAndReadFailures(t *testing.T) {
	for _, change := range []func(*Scope){func(s *Scope) { s.Profile.Version = "other" }, func(s *Scope) { s.Profile.ProjectionSHA256 = strings.Repeat("c", 64) }, func(s *Scope) { s.SourceComplete = false }, func(s *Scope) { s.FleetListsComplete = false }, func(s *Scope) { s.Outlets = nil }, func(s *Scope) { s.Panels = []json.RawMessage{json.RawMessage(`{"id":1}`), json.RawMessage(`{"id":1}`)} }} {
		scope := observed()
		lock := scope.Profile
		change(&scope)
		result := Plan(lock, scope)
		if result.Complete || len(result.Decisions) > 0 || result.Reason == "" {
			t.Fatal(result)
		}
	}
}
