package netbox

import (
	"encoding/json"
	"encoding/json/jsontext"
	"strings"
)

type premiseKey struct {
	collection string
	id         int64
}
type premiseLink struct {
	from  premiseKey
	field string
	to    premiseKey
}

var premiseRelations = map[string]map[string]string{
	CollectionSites: {}, CollectionLocations: {"site": CollectionSites, "parent": CollectionLocations}, CollectionRacks: {"site": CollectionSites, "location": CollectionLocations}, CollectionDevices: {"site": CollectionSites, "location": CollectionLocations, "rack": CollectionRacks}, CollectionPowerPanels: {"site": CollectionSites, "location": CollectionLocations}, CollectionPowerFeeds: {"rack": CollectionRacks, "power_panel": CollectionPowerPanels},
}

func exactPremiseKeys(row map[string]json.RawMessage, keys ...string) bool {
	for name := range row {
		for _, key := range keys {
			if name != key && strings.EqualFold(name, key) {
				return false
			}
		}
	}
	return true
}

func (read *physicalRead) collectPremises(collection string, rows []json.RawMessage) error {
	if _, needed := premiseRelations[collection]; !needed {
		return nil
	}
	if read.premises == nil {
		read.premises = map[premiseKey]map[string]int64{}
		read.deviceStatus = map[int64]string{}
	}
	for _, raw := range rows {
		if !jsontext.Value(raw).IsValid() {
			return errPhysical
		}
		if !read.premiseObject(collection, raw, true, 0) {
			return errPhysical
		}
	}
	return nil
}

func (read *physicalRead) premiseObject(collection string, raw json.RawMessage, top bool, depth int) bool {
	var row map[string]json.RawMessage
	if depth > 8 || json.Unmarshal(raw, &row) != nil || !exactPremiseKeys(row, "id", "site", "parent", "location", "rack", "power_panel", "status") {
		return false
	}
	key := premiseKey{collection, referenceID(raw)}
	if key.id <= 0 || collection == CollectionSites && key.id != read.site {
		return false
	}
	relations := map[string]int64{}
	if status, supplied := row["status"]; collection == CollectionDevices && (supplied || top) {
		var choice map[string]json.RawMessage
		var value string
		if json.Unmarshal(status, &choice) != nil || !exactPremiseKeys(choice, "value", "label") || json.Unmarshal(choice["value"], &value) != nil {
			return false
		}
		if label, supplied := choice["label"]; supplied && (len(label) == 0 || label[0] != '"') {
			return false
		}
		switch value {
		case "active", "offline", "planned", "staged", "failed", "inventory", "decommissioning":
		default:
			return false
		}
		if previous, seen := read.deviceStatus[key.id]; seen && previous != value {
			return false
		}
		read.deviceStatus[key.id] = value
	}
	if top {
		if _, duplicate := read.premises[key]; duplicate {
			return false
		}
		read.premises[key] = relations
	}
	for field, target := range premiseRelations[collection] {
		value, found := row[field]
		if !found {
			if top {
				return false
			}
			continue
		}
		var id int64
		if string(value) != "null" {
			id = referenceID(value)
			if id <= 0 || !read.premiseObject(target, value, false, depth+1) {
				return false
			}
		} else if field == "site" || field == "power_panel" {
			return false
		}
		if top {
			relations[field] = id
		}
		read.assertions = append(read.assertions, premiseLink{key, field, premiseKey{target, id}})
	}
	return true
}

func (read *physicalRead) validPremises() bool {
	for _, edge := range read.assertions {
		observed, found := read.premises[edge.from][edge.field]
		if !found || observed != edge.to.id {
			return false
		}
		if edge.to.id != 0 && read.premises[edge.to] == nil {
			return false
		}
	}
	finished := map[int64]bool{}
	for key := range read.premises {
		if key.collection != CollectionLocations {
			continue
		}
		path := map[int64]bool{}
		for id := key.id; id != 0 && !finished[id]; id = read.premises[premiseKey{CollectionLocations, id}]["parent"] {
			if path[id] {
				return false
			}
			path[id] = true
		}
		for id := range path {
			finished[id] = true
		}
	}
	return true
}
