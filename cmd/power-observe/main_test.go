package main

import (
	"go.miloapis.com/netbox-provider/internal/powerobserve"
	"testing"
)

func TestAmbiguousEnvelopeRejected(t *testing.T) {
	for _, input := range []string{`{"SourceComplete":true,"SourceComplete":false}`, `{"SourceComplete":false,"SourceComplete":true}`, `{"sourcecomplete":true}`, `{"Profile":{"Version":"other","Version":"4.4.0"}}`, `{"Profile":{"Version":"4.4.0","Version":"other"}}`, `{"Profile":{"version":"4.4.0"}}`, `{} {}`} {
		var scope powerobserve.Scope
		if decodeScope([]byte(input), &scope) {
			t.Fatal(input)
		}
	}
}

func TestEnvelopeRejectsMalformedName(t *testing.T) {
	for _, name := range []string{"\xff", `\ud800`} {
		var scope powerobserve.Scope
		if decodeScope([]byte(`{"Panels":[{"name":"First"},{"name":"`+name+`"}]}`), &scope) || scope.Panels != nil {
			t.Fatal("accepted or partially decoded malformed text")
		}
	}
}
