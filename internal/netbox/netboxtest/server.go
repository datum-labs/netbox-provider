// SPDX-License-Identifier: AGPL-3.0-only

// Package netboxtest serves synthetic NetBox collections over local TLS for
// tests. It is never used against a real NetBox.
package netboxtest

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// Prefix is the installation path prefix the server uses, to exercise
// prefix handling.
const Prefix = "/netbox"

// Server is a fake NetBox.
type Server struct {
	*httptest.Server

	mu       sync.Mutex
	data     map[string][]map[string]any
	pageSize int
	failWith map[string]int
	schema   []byte
	// acceptOnly, when set, is the only Authorization header accepted.
	acceptOnly string
	requests   atomic.Int32
	auth       []string
	// throughDevices scopes components and cables by their devices' sites.
	throughDevices bool
}

// Collections served, matching the reader's collections.
var Collections = []string{
	"dcim/sites", "dcim/locations", "dcim/racks", "dcim/device-types", "dcim/devices",
	"dcim/interfaces", "dcim/power-ports", "dcim/power-outlets", "dcim/console-ports", "dcim/console-server-ports",
	"dcim/front-ports", "dcim/rear-ports", "dcim/modules", "dcim/inventory-items", "dcim/device-bays",
	"dcim/power-panels", "dcim/power-feeds", "dcim/cables", "ipam/ip-addresses", "dcim/manufacturers",
	"dcim/interface-templates", "dcim/power-port-templates", "dcim/power-outlet-templates",
	"dcim/console-port-templates", "dcim/console-server-port-templates", "dcim/front-port-templates",
	"dcim/rear-port-templates", "dcim/module-bay-templates", "dcim/device-bay-templates",
	"dcim/inventory-item-templates",
}

// siteFiltered are the collections whose records carry a site, which the
// fake filters by site_id. NetBox resolves the filter through the device or
// panel for the others; the fixtures hold only in-scope records for those.
var siteFiltered = map[string]bool{"dcim/locations": true, "dcim/racks": true, "dcim/devices": true, "dcim/power-panels": true}

// terminationCollections are the component collections a cable end names.
var terminationCollections = map[string]string{
	"dcim.interface": "dcim/interfaces", "dcim.frontport": "dcim/front-ports", "dcim.rearport": "dcim/rear-ports",
	"dcim.powerport": "dcim/power-ports", "dcim.poweroutlet": "dcim/power-outlets",
	"dcim.consoleport": "dcim/console-ports", "dcim.consoleserverport": "dcim/console-server-ports",
}

// FixtureDir is the directory of the synthetic fixture collections.
func FixtureDir() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "test", "fixtures", "netbox")
}

// LoadFixture reads the synthetic collections from FixtureDir.
func LoadFixture() (map[string][]map[string]any, error) {
	data := map[string][]map[string]any{}
	for _, collection := range Collections {
		raw, err := os.ReadFile(filepath.Join(FixtureDir(), strings.ReplaceAll(collection, "/", "_")+".json"))
		if err != nil {
			return nil, err
		}
		var records []map[string]any
		if err := json.Unmarshal(raw, &records); err != nil {
			return nil, fmt.Errorf("%s: %w", collection, err)
		}
		data[collection] = records
	}
	return data, nil
}

// New starts a server with the given collections and a small page size so
// pagination is exercised.
func New(data map[string][]map[string]any) *Server {
	s := &Server{data: data, pageSize: 2, failWith: map[string]int{}}
	s.Server = httptest.NewUnstartedServer(http.HandlerFunc(s.serve))
	s.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.StartTLS()
	return s
}

// ScopeThroughDevices makes site_id select a component by its device's site
// and a cable by the sites of the devices its ends are on, as NetBox does, so
// a read of several sites sees each component and cable once. Without it, the
// fixtures' rule applies: every component and cable is in scope.
func (s *Server) ScopeThroughDevices() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.throughDevices = true
}

// URL returns the installation root including the prefix.
func (s *Server) RootURL() string { return s.URL + Prefix }

func (s *Server) SetSchema(data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.schema = append([]byte(nil), data...)
}

// Requests returns the number of requests served.
func (s *Server) Requests() int { return int(s.requests.Load()) }

// Authorizations returns every Authorization header received.
func (s *Server) Authorizations() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.auth)
}

// AcceptOnly makes every request whose Authorization header is not
// authorization answer 401, as NetBox does for a token it rejects; "" clears
// it.
func (s *Server) AcceptOnly(authorization string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.acceptOnly = authorization
}

// Fail makes a collection answer with an HTTP status; 0 clears it.
func (s *Server) Fail(collection string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failWith[collection] = status
}

// Set changes one field of a record.
func (s *Server) Set(collection string, id int, field string, value any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.data[collection] {
		if int(r["id"].(float64)) == id {
			r[field] = value
		}
	}
}

// Add appends a record to a collection.
func (s *Server) Unset(collection string, id int, field string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.data[collection] {
		if int(row["id"].(float64)) == id {
			delete(row, field)
		}
	}
}

func (s *Server) Add(collection string, record map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[collection] = append(s.data[collection], record)
}

// Remove deletes a record from a collection.
func (s *Server) Remove(collection string, id int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[collection] = slices.DeleteFunc(s.data[collection], func(r map[string]any) bool {
		return int(r["id"].(float64)) == id
	})
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.requests.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.auth = append(s.auth, r.Header.Get("Authorization"))
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	collection := strings.Trim(strings.TrimPrefix(r.URL.Path, Prefix+"/api/"), "/")
	if collection == "schema" && s.schema != nil {
		if s.failWith[collection] != 0 {
			w.WriteHeader(s.failWith[collection])
			return
		}
		_, _ = w.Write(s.schema)
		return
	}
	records, ok := s.data[collection]
	if !ok || !strings.HasPrefix(r.URL.Path, Prefix+"/api/") {
		http.NotFound(w, r)
		return
	}
	if s.acceptOnly != "" && r.Header.Get("Authorization") != s.acceptOnly {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprint(w, "synthetic-sensitive-error-body")
		return
	}
	if status := s.failWith[collection]; status != 0 {
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, "synthetic-sensitive-error-body")
		return
	}
	query := r.URL.Query()
	filtered := filter(records, collection, query)
	if devices := query["device_id"]; collection == "ipam/ip-addresses" && len(devices) > 0 {
		filtered = s.onDevices(records, devices)
	}
	if sites := query["site_id"]; s.throughDevices && len(sites) > 0 {
		filtered = s.throughDevice(filtered, collection, sites)
	}
	offset, _ := strconv.Atoi(query.Get("offset"))
	end := min(offset+s.pageSize, len(filtered))
	if offset > len(filtered) {
		offset = len(filtered)
	}
	var next *string
	if end < len(filtered) {
		nextQuery := url.Values{}
		for key, values := range query {
			nextQuery[key] = values
		}
		nextQuery.Set("limit", strconv.Itoa(s.pageSize))
		nextQuery.Set("offset", strconv.Itoa(end))
		link := s.URL + r.URL.Path + "?" + nextQuery.Encode()
		next = &link
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"count": len(filtered), "next": next, "previous": nil, "results": filtered[offset:end]})
}

// throughDevice keeps the rows on a device in sites, and the cables with an
// end on one. Rows without a device, other than cables, are kept.
func (s *Server) throughDevice(records []map[string]any, collection string, sites []string) []map[string]any {
	deviceIn := func(device any) bool {
		ref, _ := device.(map[string]any)
		for _, d := range s.data["dcim/devices"] {
			if site, _ := d["site"].(map[string]any); ref != nil && site != nil && fmt.Sprint(d["id"]) == fmt.Sprint(ref["id"]) {
				return slices.Contains(sites, fmt.Sprint(site["id"]))
			}
		}
		return false
	}
	in := func(row map[string]any) bool {
		if collection != "dcim/cables" {
			_, onDevice := row["device"]
			return !onDevice || deviceIn(row["device"])
		}
		for _, side := range []string{"a_terminations", "b_terminations"} {
			data, _ := json.Marshal(row[side])
			var ends []map[string]any
			_ = json.Unmarshal(data, &ends)
			for _, end := range ends {
				for _, part := range s.data[terminationCollections[fmt.Sprint(end["object_type"])]] {
					if fmt.Sprint(part["id"]) == fmt.Sprint(end["object_id"]) && deviceIn(part["device"]) {
						return true
					}
				}
			}
		}
		return false
	}
	out := []map[string]any{}
	for _, row := range records {
		if in(row) {
			out = append(out, row)
		}
	}
	return out
}

// onDevices keeps the addresses assigned to an interface of one of devices,
// as NetBox's device_id filter on addresses does.
func (s *Server) onDevices(records []map[string]any, devices []string) []map[string]any {
	interfaces := map[string]bool{}
	for _, i := range s.data["dcim/interfaces"] {
		if ref, _ := i["device"].(map[string]any); ref != nil && slices.Contains(devices, fmt.Sprint(ref["id"])) {
			interfaces[fmt.Sprint(i["id"])] = true
		}
	}
	out := []map[string]any{}
	for _, record := range records {
		if record["assigned_object_type"] == "dcim.interface" && interfaces[fmt.Sprint(record["assigned_object_id"])] {
			out = append(out, record)
		}
	}
	return out
}

func filter(records []map[string]any, collection string, query url.Values) []map[string]any {
	// NetBox filters addresses by the interface they are assigned to.
	if interfaces := query["interface_id"]; collection == "ipam/ip-addresses" && len(interfaces) > 0 {
		out := []map[string]any{}
		for _, record := range records {
			if record["assigned_object_type"] == "dcim.interface" && slices.Contains(interfaces, fmt.Sprint(record["assigned_object_id"])) {
				out = append(out, record)
			}
		}
		return out
	}
	key, field := "site_id", "site"
	switch {
	case collection == "dcim/sites" || collection == "ipam/ip-addresses" || collection == "dcim/manufacturers":
		key, field = "id", ""
	case strings.HasSuffix(collection, "-templates"):
		key, field = "device_type_id", "device_type"
	}
	wanted := query[key]
	if len(wanted) == 0 || (field != "" && !siteFiltered[collection] && key != "device_type_id") {
		return records
	}
	out := []map[string]any{}
	for _, record := range records {
		id := record["id"]
		if field != "" {
			ref, _ := record[field].(map[string]any)
			if ref == nil {
				continue
			}
			id = ref["id"]
		}
		if slices.Contains(wanted, fmt.Sprint(id)) {
			out = append(out, record)
		}
	}
	return out
}
