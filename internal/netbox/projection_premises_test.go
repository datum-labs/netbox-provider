package netbox

import (
	"encoding/json"
	"testing"
)

func TestMixedPremisesAreRejected(t *testing.T) {
	for _, test := range []struct{ name, collection, row string }{
		{"foreign location", CollectionLocations, `{"id":11,"site":{"id":2},"parent":null}`},
		{"foreign rack", CollectionRacks, `{"id":101,"site":{"id":2},"location":null}`},
		{"missing parent", CollectionLocations, `{"id":11,"site":{"id":1},"parent":{"id":9}}`},
		{"missing rack location", CollectionRacks, `{"id":101,"site":{"id":1},"location":{"id":9}}`},
		{"nested foreign site", CollectionLocations, `{"id":11,"site":{"id":1},"parent":{"id":10,"site":{"id":2}}}`},
		{"parent cycle", CollectionLocations, `{"id":11,"site":{"id":1},"parent":{"id":11}}`},
		{"unreturned rack", CollectionDevices, `{"id":1,"site":{"id":1},"location":null,"rack":{"id":101}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			reader := physicalRead{site: 1}
			if err := reader.collectPremises(CollectionSites, []json.RawMessage{[]byte(`{"id":1}`)}); err != nil {
				t.Fatal(err)
			}
			if err := reader.collectPremises(CollectionLocations, []json.RawMessage{[]byte(`{"id":10,"site":{"id":1},"parent":null}`)}); err != nil {
				t.Fatal(err)
			}
			if err := reader.collectPremises(test.collection, []json.RawMessage{[]byte(test.row)}); err == nil && reader.validPremises() {
				t.Fatal("mixed premises accepted")
			}
		})
	}
}
