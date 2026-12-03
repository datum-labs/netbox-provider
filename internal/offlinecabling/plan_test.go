package offlinecabling

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

const cable = `{"id":1,"status":{"value":"connected"},"a_terminations":[{"object_type":"dcim.interface","object_id":31}],"b_terminations":[{"object_type":"dcim.frontport","object_id":32}],"length":25e-1,"length_unit":{"value":"ft","label":"untrusted"},"color":"00AB12"}`

func page(rows ...string) []byte {
	return []byte(fmt.Sprintf(`{"count":%d,"next":null,"previous":null,"results":[%s]}`, len(rows), strings.Join(rows, ",")))
}
func cableScope() Scope {
	ends := [2]End{{"dcim.interface", 31}, {"dcim.frontport", 32}}
	return Scope{Source: "example", Site: 10, QualifiedUnits: map[string]bool{"ft": true}, Rows: map[Key]Binding{{"dcim/cables", 1}: {Site: 10, Ends: ends, Eligible: true, LengthOwner: Unowned, ColorOwner: Unowned}}, LocalEnds: map[End]int64{ends[0]: 10, ends[1]: 10}, EndDevices: map[End]int64{ends[0]: 42, ends[1]: 43}}
}

func TestComparison(t *testing.T) {
	scope := cableScope()
	key := Key{"dcim/cables", 1}
	for _, token := range []string{"25e-1", `"2.5000000"`} {
		changes, report := Compare(scope, "example", key.Collection, page(strings.Replace(cable, "25e-1", token, 1)))
		if report != (Report{OK, 1}) || len(changes) != 1 || *changes[0].After.Length != (Length{"2.5", "ft"}) || changes[0].After.Color != "00ab12" {
			t.Fatal(report)
		}
	}
	binding := scope.Rows[key]
	binding.Previous = Facts{Length: &Length{"2.5", "ft"}, Color: "00ab12"}
	binding.LengthOwner = Exclusive
	binding.ColorOwner = Exclusive
	scope.Rows[key] = binding
	changes, report := Compare(scope, "example", key.Collection, page(cable))
	if report.Code != OK || len(changes) != 0 {
		t.Fatal(report)
	}
	empty := strings.NewReplacer("25e-1", "null", `{"value":"ft","label":"untrusted"}`, "null", `"00AB12"`, `""`).Replace(cable)
	changes, report = Compare(scope, "example", key.Collection, page(empty))
	if report.Code != OK || len(changes) != 1 || changes[0].After != (Facts{}) {
		t.Fatal(report)
	}
	binding.ColorOwner = Foreign
	scope.Rows[key] = binding
	changes, report = Compare(scope, "example", key.Collection, page(empty))
	if report.Code != Ownership || changes != nil || binding.Previous.Color != "00ab12" {
		t.Fatal(report)
	}
}

func TestRejectedObservation(t *testing.T) {
	for _, test := range []struct {
		from, to string
		code     Code
	}{
		{`"color":"00AB12"`, `"display":"sentinel"`, Incomplete}, {`25e-1`, `null`, Invalid}, {`"ft"`, `"m"`, Invalid}, {`00AB12`, `sentinel`, Invalid}, {`"id":1`, `"id":2`, ScopeDenied}, {`"id":1`, `"site":{"id":999},"id":1`, ScopeDenied}, {`"id":1`, `"id":2,"id":1`, Invalid}, {`"object_id":31`, `"object_id":31,"object":{"id":33}`, ScopeDenied}, {`dcim.frontport`, `circuits.circuittermination`, Ineligible}, {`connected`, `planned`, Ineligible}, {`"next":null`, `"next":"sentinel"`, Incomplete}, {`"count":1`, `"count":2`, Incomplete}} {
		data := strings.Replace(string(page(cable)), test.from, test.to, 1)
		scope := cableScope()
		if test.to == "circuits.circuittermination" {
			key := Key{"dcim/cables", 1}
			binding := scope.Rows[key]
			binding.Ends[1].Type = test.to
			scope.Rows[key] = binding
		}
		changes, report := Compare(scope, "example", "dcim/cables", []byte(data))
		if changes != nil || report != (Report{test.code, 0}) || strings.Contains(fmt.Sprint(report), "sentinel") {
			t.Fatal(test.from, report)
		}
	}
	scope := cableScope()
	delete(scope.LocalEnds, End{"dcim.interface", 31})
	if _, report := Compare(scope, "example", "dcim/cables", page(cable)); report.Code != ScopeDenied {
		t.Fatal(report)
	}
	if _, report := Compare(cableScope(), "wrong", "dcim/cables", page(cable)); report.Code != ScopeDenied {
		t.Fatal(report)
	}
	for _, failure := range []string{"transport", "admission", "API"} {
		if report := InputFailure(errors.New(failure + " sentinel")); report != (Report{Incomplete, 0}) {
			t.Fatal(report)
		}
	}
}

func TestIneligibleCableStillRequiresCompleteConsistentEvidence(t *testing.T) {
	scope := cableScope()
	planned := strings.Replace(cable, "connected", "planned", 1)
	for _, test := range []struct {
		name, from, to string
		code           Code
	}{
		{"partial length", `"length":25e-1,`, ``, Incomplete},
		{"invalid color", `00AB12`, `invalid`, Invalid},
		{"missing end", `[{"object_type":"dcim.interface","object_id":31}]`, `[]`, Incomplete},
		{"contradictory circuit", `"object_type":"dcim.interface","object_id":31`, `"object_type":"circuits.circuittermination","object_id":31,"object":{"id":30}`, ScopeDenied},
		{"unreturned additional end", `"object_id":31}`, `"object_id":31},{"object_type":"dcim.interface","object_id":99}`, ScopeDenied},
		{"unrecognized type", `dcim.interface`, `dcim.unknown`, ScopeDenied},
		{"duplicate end", `"object_id":31}`, `"object_id":31},{"object_type":"dcim.interface","object_id":31}`, ScopeDenied},
		{"unknown status", `planned`, `unknown`, Invalid},
	} {
		t.Run(test.name, func(t *testing.T) {
			delta, report := Compare(scope, "example", "dcim/cables", page(strings.Replace(planned, test.from, test.to, 1)))
			if delta != nil || report.Code != test.code {
				t.Fatalf("unexpected result: %+v", report)
			}
		})
	}
}

func TestDecimalBounds(t *testing.T) {
	for _, valid := range []string{"0.000001", "999999999999.999999", "1"} {
		out, ok := exactDecimal(json.Number(valid))
		if !ok || out != valid {
			t.Fatal(valid)
		}
	}
	for _, invalid := range []string{"0", "-1", "1e9999999999", "1e-19", "1e12", "0.0000001", strings.Repeat("1", 65), ".4", " 1", "0001"} {
		if _, ok := exactDecimal(invalid); ok {
			t.Fatal(invalid)
		}
	}
}

func TestRecognizedKeySpelling(t *testing.T) {
	for _, pair := range [][2]string{
		{`"next":null`, `"next":null,"Next":"more"`},
		{`"id":1`, `"id":1,"Site":{"id":20}`},
		{`"object_id":31`, `"object_id":31,"object":{"id":31,"ID":32}`},
		{`"object_id":31`, `"object_id":31,"Object":{"id":32}`},
		{`"value":"ft"`, `"value":"ft","VALUE":"mi"`},
	} {
		input := strings.Replace(string(page(cable)), pair[0], pair[1], 1)
		changes, report := Compare(cableScope(), "example", "dcim/cables", []byte(input))
		if changes != nil || report != (Report{Invalid, 0}) {
			t.Fatal(pair, report)
		}
	}
}

func TestQualifiedEndpointEvidence(t *testing.T) {
	scope := cableScope()
	key := Key{"dcim/cables", 2}
	scope.Rows[key] = scope.Rows[Key{key.Collection, 1}]
	second := strings.Replace(cable, `"id":1`, `"id":2`, 1)
	for _, test := range []struct {
		evidence string
		valid    bool
	}{
		{`"site":{"id":10},"object":{"id":31,"site":{"id":10},"device":{"id":42,"site":{"id":10}}}`, true},
		{`"object":{"id":31,"device":{"id":42,"site":{"id":20}}}`, false},
		{`"object":{"id":31,"device":{"id":43,"site":{"id":10}}}`, false},
		{`"object":{"id":31,"site":null}`, false}, {`"device":{"id":42,"site":20}`, false},
		{`"object":{"id":31,"location":{"site":{"id":20}}}`, false},
	} {
		row := strings.Replace(second, `"object_id":31`, `"object_id":31,`+test.evidence, 1)
		changes, report := Compare(scope, "example", key.Collection, page(cable, row))
		if test.valid {
			if len(changes) != 2 || report.Code != OK {
				t.Fatal(report)
			}
		} else if changes != nil || report != (Report{ScopeDenied, 0}) {
			t.Fatal(test.evidence, report)
		}
	}
	delete(scope.EndDevices, End{"dcim.interface", 31})
	row := strings.Replace(second, `"object_id":31`, `"object_id":31,"device":{"id":42}`, 1)
	if changes, report := Compare(scope, "example", key.Collection, page(cable, row)); changes != nil || report.Code != ScopeDenied {
		t.Fatal(report)
	}
}

func TestPortScopeAndUnicode(t *testing.T) {
	key := Key{"dcim/front-ports", 1}
	scope := Scope{Source: "example", Site: 10, Rows: map[Key]Binding{key: {Site: 10, Device: 42, Eligible: true, LabelOwner: Unowned}}}
	for _, test := range []struct{ text, want string }{
		{`P�`, "P�"}, {`P\uFFFD`, "P�"}, {`\uD83D\uDE00`, "😀"}, {`\\uD800`, `\uD800`},
		{`\uD800`, ""}, {`\uDC00`, ""}, {`\uD800\u0061`, ""}, {`\uD800\uD800`, ""},
	} {
		row := `{"id":1,"device":{"id":42,"site":{"id":10}},"label":"` + test.text + `"}`
		changes, report := Compare(scope, "example", key.Collection, page(row))
		if test.want == "" {
			if changes != nil || report.Code != Invalid {
				t.Fatal(test.text, report)
			}
		} else if len(changes) != 1 || changes[0].After.Label != test.want || report.Code != OK {
			t.Fatal(test.text, report)
		}
	}
	for _, site := range []string{`{"id":20}`, `null`, `{"slug":"example"}`} {
		row := `{"id":1,"device":{"id":42,"site":` + site + `},"label":"A"}`
		if changes, report := Compare(scope, "example", key.Collection, page(row)); changes != nil || report.Code != ScopeDenied {
			t.Fatal(site, report)
		}
	}
}

func TestMalformedPage(t *testing.T) {
	for _, input := range [][]byte{
		[]byte(`{"results":[`), append(page(cable), '0'),
		[]byte(strings.Repeat("[", 34) + strings.Repeat("]", 34)),
		[]byte(strings.Repeat(" ", maxInput+1)), {0xff},
		page(strings.Replace(cable, `"00AB12"`, `{"private":"sentinel"}`, 1)),
	} {
		changes, report := Compare(cableScope(), "example", "dcim/cables", input)
		if changes != nil || report != (Report{Invalid, 0}) {
			t.Fatal(report)
		}
	}
}

func TestLabelBatch(t *testing.T) {
	for _, collection := range []string{"dcim/front-ports", "dcim/rear-ports"} {
		binding := Binding{Site: 10, Device: 42, Eligible: true, LabelOwner: Unowned}
		scope := Scope{Source: "example", Site: 10, Rows: map[Key]Binding{{collection, 1}: binding, {collection, 2}: binding}}
		first := `{"id":1,"device":{"id":42},"name":"not-label","label":" Panel A / 1 "}`
		second := strings.Replace(first, `"id":1`, `"id":2`, 1)
		changes, report := Compare(scope, "example", collection, page(second, first))
		if report.Code != OK || len(changes) != 2 || changes[0].Key.ID != 1 || changes[0].After.Label != " Panel A / 1 " || changes[1].After.Label != changes[0].After.Label {
			t.Fatal(report)
		}
		for _, bad := range []string{strings.Replace(second, "42", "43", 1), strings.Replace(second, `"label"`, `"display"`, 1), strings.Replace(second, "Panel A / 1", `A\nB`, 1), strings.Replace(second, "Panel A / 1", strings.Repeat("é", 101), 1), first} {
			changes, report = Compare(scope, "example", collection, page(first, bad))
			if changes != nil || report.Code == OK {
				t.Fatal(report)
			}
		}
	}
}
