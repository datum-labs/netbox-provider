package netbox

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"go.miloapis.com/netbox-provider/internal/offlinecabling"
	"go.miloapis.com/netbox-provider/internal/powerobserve"
)

type PhysicalObservation struct {
	SchemaSHA256  string
	Site          int64
	Cables, Feeds map[int64]map[string]any
	Components    map[string]map[string]any
}

type physicalRead struct {
	site         int64
	pin          string
	units        map[string]bool
	rows         map[string][]json.RawMessage
	premises     map[premiseKey]map[string]int64
	assertions   []premiseLink
	deviceStatus map[int64]string
}

var errProfile = errors.New("physical inventory schema is unqualified")
var errPhysical = errors.New("physical inventory observation is incomplete or unsupported")

func (client *Client) qualifyPhysical(ctx context.Context, scope Scope) (*physicalRead, error) {
	if len(scope.SiteIDs) != 1 || scope.SiteIDs[0] <= 0 || len(scope.SchemaSHA256) != 64 {
		return nil, errProfile
	}
	endpoint := client.collectionURL("schema")
	endpoint.RawQuery = "format=json"
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, errProfile
	}
	request.Header.Set("Authorization", client.auth)
	request.Header.Set("Accept", "application/json")
	response, err := client.http.Do(request)
	if err != nil {
		return nil, errProfile
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == 401 || response.StatusCode == 403 {
		return nil, ErrCredentialsRejected
	}
	if response.StatusCode != 200 {
		return nil, errProfile
	}
	const maxSchema = 16 << 20
	data, err := io.ReadAll(io.LimitReader(response.Body, maxSchema+1))
	if err != nil || len(data) > maxSchema || fmt.Sprintf("%x", sha256.Sum256(data)) != scope.SchemaSHA256 || !jsontext.Value(data).IsValid() {
		return nil, errProfile
	}
	var schema struct {
		Components struct {
			Schemas map[string]struct{ Properties map[string]json.RawMessage }
		}
	}
	if json.Unmarshal(data, &schema) != nil {
		return nil, errProfile
	}
	for name, keys := range map[string]string{"Device": "site location rack status", "Location": "site parent", "Rack": "site location", "Cable": "length length_unit color a_terminations b_terminations status", "FrontPort": "label device", "RearPort": "label device", "PowerPort": "device maximum_draw allocated_draw", "PowerOutlet": "device power_port feed_leg", "PowerFeed": "rack power_panel type phase max_utilization status", "PowerPanel": "site name location"} {
		for _, key := range strings.Fields(keys) {
			if schema.Components.Schemas[name].Properties[key] == nil {
				return nil, errProfile
			}
		}
	}
	var unitChoice struct {
		Properties map[string]struct{ Enum []string }
	}
	if json.Unmarshal(schema.Components.Schemas["Cable"].Properties["length_unit"], &unitChoice) != nil {
		return nil, errProfile
	}
	units := map[string]bool{}
	for _, unit := range unitChoice.Properties["value"].Enum {
		units[unit] = true
	}
	if len(units) == 0 {
		return nil, errProfile
	}
	return &physicalRead{site: scope.SiteIDs[0], pin: scope.SchemaSHA256, units: units, rows: map[string][]json.RawMessage{}}, nil
}

var projectedColumns = map[string]string{
	CollectionCables: "id site a_terminations b_terminations length length_unit color status", CollectionFrontPorts: "id site device label", CollectionRearPorts: "id site device label", CollectionPowerPorts: "id device maximum_draw allocated_draw", CollectionPowerOutlets: "id device power_port feed_leg", CollectionPowerFeeds: "id power_panel type phase max_utilization status", CollectionPowerPanels: "id site name",
}

func (read *physicalRead) collect(collection string, rows []json.RawMessage) error {
	columns, needed := projectedColumns[collection]
	if err := read.collectPremises(collection, rows); err != nil {
		return err
	}
	if !needed {
		return nil
	}
	selected := make([]json.RawMessage, 0, len(rows))
	for _, raw := range rows {
		var row map[string]json.RawMessage
		if !jsontext.Value(raw).IsValid() || json.Unmarshal(raw, &row) != nil {
			return errPhysical
		}
		if !read.consistentRelations(row) {
			return errPhysical
		}
		if collection == CollectionFrontPorts || collection == CollectionRearPorts {
			if err := trimBriefDevice(row); err != nil {
				return err
			}
		}
		if collection == CollectionCables {
			for _, side := range []string{"a_terminations", "b_terminations"} {
				if value, present := row[side]; present {
					ends, err := physicalTerminations(value, referenceID(raw))
					if err != nil {
						return err
					}
					row[side] = ends
				}
			}
		}
		projected := map[string]json.RawMessage{}
		for _, field := range strings.Fields(columns) {
			for key := range row {
				if key != field && strings.EqualFold(key, field) {
					return errPhysical
				}
			}
			if value, ok := row[field]; ok {
				projected[field] = value
			}
		}
		out, err := json.Marshal(projected)
		if err != nil {
			return errPhysical
		}
		selected = append(selected, out)
	}
	read.rows[collection] = selected
	return nil
}

func physicalTerminations(raw json.RawMessage, cableID int64) (json.RawMessage, error) {
	var ends []map[string]json.RawMessage
	if json.Unmarshal(raw, &ends) != nil || ends == nil || cableID <= 0 {
		return nil, errPhysical
	}
	for _, end := range ends {
		value, present := end["object"]
		if !present {
			continue
		}
		var object map[string]json.RawMessage
		if json.Unmarshal(value, &object) != nil || object == nil {
			return nil, errPhysical
		}
		for _, key := range []string{"url", "description", "_occupied"} {
			delete(object, key)
		}
		if back, ok := object["cable"]; ok {
			var brief map[string]json.RawMessage
			if json.Unmarshal(back, &brief) != nil || referenceID(back) != cableID {
				return nil, errPhysical
			}
			for key := range brief {
				switch key {
				case "id", "url", "display", "description", "label":
				default:
					return nil, errPhysical
				}
			}
			delete(object, "cable")
		}
		if string(end["object_type"]) == `"circuits.circuittermination"` {
			delete(object, "circuit")
			delete(object, "term_side")
		}
		if err := trimBriefDevice(object); err != nil {
			return nil, err
		}
		encoded, err := json.Marshal(object)
		if err != nil {
			return nil, errPhysical
		}
		end["object"] = encoded
	}
	return json.Marshal(ends)
}

func trimBriefDevice(row map[string]json.RawMessage) error {
	dev, present := row["device"]
	if !present {
		return nil
	}
	var device map[string]json.RawMessage
	if json.Unmarshal(dev, &device) != nil || device == nil {
		return errPhysical
	}
	delete(device, "url")
	delete(device, "description")
	encoded, err := json.Marshal(device)
	if err != nil {
		return errPhysical
	}
	row["device"] = encoded
	return nil
}

func referenceID(raw json.RawMessage) int64 {
	var fields map[string]json.RawMessage
	var id int64
	if json.Unmarshal(raw, &fields) != nil || json.Unmarshal(fields["id"], &id) != nil || id <= 0 {
		return 0
	}
	return id
}

func (read *physicalRead) consistentRelations(row map[string]json.RawMessage) bool {
	for _, name := range []string{"site", "device", "power_panel", "power_port"} {
		for key := range row {
			if key != name && strings.EqualFold(key, name) {
				return false
			}
		}
	}
	if site, found := row["site"]; found && referenceID(site) != read.site {
		return false
	}
	for _, name := range []string{"device", "power_panel", "power_port"} {
		raw, found := row[name]
		if !found || string(raw) == "null" {
			continue
		}
		var ref map[string]json.RawMessage
		if json.Unmarshal(raw, &ref) != nil {
			return false
		}
		if name == "device" && !read.premiseObject(CollectionDevices, raw, false, 0) || name == "power_panel" && !read.premiseObject(CollectionPowerPanels, raw, false, 0) {
			return false
		}
		for key := range ref {
			for _, field := range []string{"site", "device", "id"} {
				if key != field && strings.EqualFold(key, field) {
					return false
				}
			}
		}
		if site, found := ref["site"]; found && referenceID(site) != read.site {
			return false
		}
		if owner, found := ref["device"]; found {
			if name != "power_port" || !read.premiseObject(CollectionDevices, owner, false, 0) || referenceID(owner) != referenceID(row["device"]) {
				return false
			}
		}
	}
	return true
}

func (read *physicalRead) finish(snapshot *Snapshot) (*PhysicalObservation, error) {
	out := &PhysicalObservation{SchemaSHA256: read.pin, Site: read.site, Cables: map[int64]map[string]any{}, Feeds: map[int64]map[string]any{}, Components: map[string]map[string]any{}}
	if len(snapshot.Sites) != 1 || snapshot.Sites[0].ID != read.site {
		return nil, errPhysical
	}
	if !read.validPremises() {
		return nil, errPhysical
	}
	devices := map[int64]bool{}
	for _, device := range snapshot.Devices {
		if device.Site == nil || device.Site.ID != read.site {
			return nil, errPhysical
		}
		devices[device.ID] = true
	}
	for _, panel := range snapshot.PowerPanels {
		if panel.Site == nil || panel.Site.ID != read.site {
			return nil, errPhysical
		}
	}
	local := map[offlinecabling.End]int64{}
	owners := map[offlinecabling.End]int64{}
	for collection, typ := range map[string]string{CollectionInterfaces: "dcim.interface", CollectionFrontPorts: "dcim.frontport", CollectionRearPorts: "dcim.rearport", CollectionPowerPorts: "dcim.powerport", CollectionPowerOutlets: "dcim.poweroutlet", CollectionConsolePorts: "dcim.consoleport", CollectionConsoleServerPorts: "dcim.consoleserverport"} {
		for _, row := range snapshot.Components[collection] {
			if row.Device == nil || !devices[row.Device.ID] {
				return nil, errPhysical
			}
			end := offlinecabling.End{Type: typ, ID: row.ID}
			local[end] = read.site
			owners[end] = row.Device.ID
		}
	}
	plannedFeeds := map[offlinecabling.End]bool{}
	for _, feed := range snapshot.PowerFeeds {
		end := offlinecabling.End{Type: "dcim.powerfeed", ID: feed.ID}
		local[end] = read.site
		plannedFeeds[end] = feed.Status != nil && feed.Status.Value == "planned"
	}
	usedEnds := map[offlinecabling.End]bool{}
	for _, collection := range []string{CollectionCables, CollectionFrontPorts, CollectionRearPorts} {
		for index, raw := range read.rows[collection] {
			binding := offlinecabling.Binding{Eligible: true, Site: read.site, LengthOwner: offlinecabling.Unowned, ColorOwner: offlinecabling.Unowned, LabelOwner: offlinecabling.Unowned}
			var id int64
			if collection == CollectionCables {
				row := snapshot.Cables[index]
				id = row.ID
				for side, ends := range [][]Termination{row.ATerminations, row.BTerminations} {
					for _, termination := range ends {
						end := offlinecabling.End{Type: termination.ObjectType, ID: termination.ObjectID}
						if len(ends) == 1 {
							binding.Ends[side] = end
						}
						if device := owners[end]; device != 0 && read.deviceStatus[device] != "active" || plannedFeeds[end] {
							binding.Eligible = false
						}
						if usedEnds[end] {
							return nil, errPhysical
						}
						usedEnds[end] = true
					}
				}
			} else {
				row := snapshot.Components[collection][index]
				id = row.ID
				binding.Device = row.Device.ID
				binding.Eligible = read.deviceStatus[binding.Device] == "active"
			}
			key := offlinecabling.Key{Collection: collection, ID: id}
			scope := offlinecabling.Scope{Source: "scoped", Site: read.site, Rows: map[offlinecabling.Key]offlinecabling.Binding{key: binding}, QualifiedUnits: read.units, LocalEnds: local, EndDevices: owners}
			page := append([]byte(`{"count":1,"next":null,"previous":null,"results":[`), raw...)
			page = append(page, ']', '}')
			delta, report := offlinecabling.Compare(scope, "scoped", collection, page)
			if report.Code == offlinecabling.Ineligible {
				continue
			}
			if report.Code != offlinecabling.OK {
				return nil, errPhysical
			}
			fields := map[string]any{}
			if len(delta) > 0 {
				facts := delta[0].After
				if facts.Length != nil {
					fields["length"] = map[string]any{"value": facts.Length.Value, "unit": facts.Length.Unit}
				}
				if facts.Color != "" {
					fields["color"] = facts.Color
				}
				if facts.Label != "" {
					fields["label"] = facts.Label
				}
			}
			if collection == CollectionCables {
				out.Cables[id] = fields
			} else {
				out.Components[collection+"/"+strconv.FormatInt(id, 10)] = fields
			}
		}
	}
	result := powerobserve.CompareRows(read.rows[CollectionPowerPanels], read.rows[CollectionPowerPorts], read.rows[CollectionPowerFeeds], read.rows[CollectionPowerOutlets])
	if !result.Complete {
		return nil, errPhysical
	}
	for _, decision := range result.Decisions {
		if decision.Collection == "feeds" && decision.State == "Excluded" && decision.Reason == "NotInstalled" {
			continue
		}
		if decision.State != "Declared" {
			return nil, errPhysical
		}
		fields := map[string]any{}
		for _, key := range []string{"designation", "maxUtilizationPercent", "maximumDrawW", "allocatedDrawW", "feedLeg"} {
			if value, ok := decision.Values[key]; ok {
				fields[key] = value
			}
		}
		switch decision.Collection {
		case "feeds":
			out.Feeds[decision.ID] = fields
		case "ports", "outlets":
			collection := CollectionPowerPorts
			if decision.Collection == "outlets" {
				collection = CollectionPowerOutlets
			}
			if read.deviceStatus[decision.Values["deviceID"].(int64)] != "active" {
				continue
			}
			out.Components[collection+"/"+strconv.FormatInt(decision.ID, 10)] = fields
		}
	}
	return out, nil
}
