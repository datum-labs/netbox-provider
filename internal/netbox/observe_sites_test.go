// SPDX-License-Identifier: AGPL-3.0-only

package netbox_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.miloapis.com/netbox-provider/internal/netbox"
	"go.miloapis.com/netbox-provider/internal/netbox/netboxtest"
)

// siteRequests counts the requests for one collection and can fail every
// request that filters on one site.
type siteRequests struct {
	next       http.RoundTripper
	mu         sync.Mutex
	collection string
	count      int
	failSite   string
}

func (s *siteRequests) RoundTrip(request *http.Request) (*http.Response, error) {
	s.mu.Lock()
	if strings.Contains(request.URL.Path, "/api/"+s.collection+"/") && request.URL.Query().Get("offset") == "" {
		s.count++
	}
	fail := s.failSite != "" && slices.Contains(request.URL.Query()["site_id"], s.failSite)
	s.mu.Unlock()
	if fail {
		return &http.Response{StatusCode: http.StatusBadGateway, Body: http.NoBody, Header: http.Header{}, Request: request}, nil
	}
	return s.next.RoundTrip(request)
}

// threeSites serves three sites with one rack and one device each. The
// devices of sites 1 and 3 share device type 500.
func threeSites(t *testing.T) (*netboxtest.Server, string) {
	t.Helper()
	data, err := netboxtest.LoadFixture()
	if err != nil {
		t.Fatal(err)
	}
	for collection := range data {
		switch collection {
		case netbox.CollectionSites, netbox.CollectionRacks, netbox.CollectionDeviceTypes, netbox.CollectionManufacturers:
		default:
			data[collection] = []map[string]any{}
		}
	}
	data[netbox.CollectionRacks][0]["location"] = nil
	data[netbox.CollectionSites] = append(data[netbox.CollectionSites], map[string]any{"id": float64(3), "name": "Example Site Three", "slug": "example-three"})
	data[netbox.CollectionRacks] = append(data[netbox.CollectionRacks], map[string]any{"id": float64(103), "name": "Example Rack 03", "site": map[string]any{"id": 3}, "location": nil})
	for site, deviceType := range map[int]int{1: 500, 2: 503, 3: 500} {
		data[netbox.CollectionDevices] = append(data[netbox.CollectionDevices], map[string]any{"id": float64(1000 + site), "name": fmt.Sprintf("example-device-%d", site), "site": map[string]any{"id": site}, "location": nil, "rack": nil, "device_type": map[string]any{"id": deviceType}, "status": map[string]any{"value": "active"}})
	}
	schemas := map[string]any{}
	for name, keys := range map[string]string{"Device": "site location rack status", "Location": "site parent", "Rack": "site location", "Cable": "length length_unit color a_terminations b_terminations status", "FrontPort": "label device", "RearPort": "label device", "PowerPort": "device maximum_draw allocated_draw", "PowerOutlet": "device power_port feed_leg", "PowerFeed": "rack power_panel type phase max_utilization status", "PowerPanel": "site name location"} {
		props := map[string]any{}
		for _, key := range strings.Fields(keys) {
			props[key] = map[string]any{"type": "string"}
		}
		if name == "Cable" {
			props["length_unit"] = map[string]any{"properties": map[string]any{"value": map[string]any{"enum": []string{"m"}}}}
		}
		schemas[name] = map[string]any{"properties": props}
	}
	schema, err := json.Marshal(map[string]any{"info": map[string]any{"version": "4.6.8-example (4.6)"}, "components": map[string]any{"schemas": schemas}})
	if err != nil {
		t.Fatal(err)
	}
	server := netboxtest.New(data)
	t.Cleanup(server.Close)
	server.SetSchema(schema)
	return server, fmt.Sprintf("%x", sha256.Sum256(schema))
}

func TestObserveSitesReadsEveryPinnedSiteAndTheCatalogOnce(t *testing.T) {
	server, pin := threeSites(t)
	transport := server.Client()
	requests := &siteRequests{next: transport.Transport, collection: netbox.CollectionDeviceTypes}
	transport.Transport = requests
	client, err := netbox.New(netbox.Config{BaseURL: server.RootURL(), Token: "synthetic", Scheme: "Bearer", HTTPClient: transport})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	ids := func(snapshot *netbox.Snapshot) (sites, racks, devices, types []int64) {
		for _, row := range snapshot.Sites {
			sites = append(sites, row.ID)
		}
		for _, row := range snapshot.Racks {
			racks = append(racks, row.ID)
		}
		for _, row := range snapshot.Devices {
			devices = append(devices, row.ID)
		}
		for _, row := range snapshot.DeviceTypes {
			types = append(types, row.ID)
		}
		slices.Sort(types)
		return
	}

	snapshot, err := client.ObserveSites(context.Background(), []int64{3, 1, 2}, pin, netbox.Addresses{}, now)
	if err != nil {
		t.Fatal(err)
	}
	sites, racks, devices, types := ids(snapshot)
	if !slices.Equal(sites, []int64{3, 1, 2}) || !slices.Equal(racks, []int64{103, 100, 101}) || !slices.Equal(devices, []int64{1003, 1001, 1002}) {
		t.Fatalf("each pinned site is read once, in the pinned order: sites %v racks %v devices %v", sites, racks, devices)
	}
	if !slices.Equal(types, []int64{500, 501, 502, 503, 504}) || requests.count != 1 {
		t.Fatalf("device types are listed once for every site: %v in %d requests", types, requests.count)
	}
	if snapshot.Physical == nil || snapshot.Physical.Site != 0 {
		t.Fatalf("a read of several sites names no one site: %+v", snapshot.Physical)
	}

	one, err := client.ObserveSites(context.Background(), []int64{3}, pin, netbox.Addresses{}, now)
	if err != nil {
		t.Fatal(err)
	}
	if sites, racks, devices, _ := ids(one); !slices.Equal(sites, []int64{3}) || !slices.Equal(racks, []int64{103}) || !slices.Equal(devices, []int64{1003}) {
		t.Fatalf("one pinned site reads only that site: sites %v racks %v devices %v", sites, racks, devices)
	}

	requests.mu.Lock()
	requests.failSite = "3"
	requests.mu.Unlock()
	if partial, err := client.ObserveSites(context.Background(), []int64{1, 2, 3}, pin, netbox.Addresses{}, now); partial != nil || err == nil {
		t.Fatalf("a failed third partition must fail the whole read: %v %v", partial, err)
	}
	if two, err := client.ObserveSites(context.Background(), []int64{1, 2}, pin, netbox.Addresses{}, now); err != nil || len(two.Sites) != 2 {
		t.Fatalf("the two sites that still answer must read on their own: %v", err)
	}
	requests.mu.Lock()
	requests.failSite = ""
	requests.mu.Unlock()

	// A local ID two partitions both return is one record claimed by two
	// sites; the read fails rather than keep either.
	server.Add(netbox.CollectionRacks, map[string]any{"id": float64(101), "name": "Example Rack 02 again", "site": map[string]any{"id": 3}, "location": nil})
	if partial, err := client.ObserveSites(context.Background(), []int64{1, 2, 3}, pin, netbox.Addresses{}, now); partial != nil || err == nil {
		t.Fatalf("an ID shared by the second and third partitions must fail the read: %v %v", partial, err)
	}
}

func TestObserveSitesRejectsAnInvalidSiteList(t *testing.T) {
	sixtyFour := make([]int64, netbox.MaxPinnedSites)
	for i := range sixtyFour {
		sixtyFour[i] = int64(i + 1)
	}
	for name, test := range map[string]struct {
		sites []int64
		valid bool
	}{
		"one":        {[]int64{7}, true},
		"three":      {[]int64{3, 1, 2}, true},
		"sixty-four": {sixtyFour, true},
		"none":       {nil, false},
		"empty":      {[]int64{}, false},
		"sixty-five": {append(slices.Clone(sixtyFour), 65), false},
		"repeated":   {[]int64{1, 2, 1}, false},
		"adjacent":   {[]int64{2, 2}, false},
		"zero":       {[]int64{1, 0, 2}, false},
		"negative":   {[]int64{-1}, false},
	} {
		if got := netbox.ValidPinnedSites(test.sites); got != test.valid {
			t.Errorf("%s: ValidPinnedSites = %v", name, got)
		}
	}

	server, pin := threeSites(t)
	client := newClient(t, server.Server, server.RootURL(), netbox.Limits{})
	for _, sites := range [][]int64{nil, {1, 1}, {1, 0}} {
		before := server.Requests()
		if snapshot, err := client.ObserveSites(context.Background(), sites, pin, netbox.Addresses{}, time.Time{}); snapshot != nil || err == nil {
			t.Fatalf("%v: an invalid site list must not be read: %v", sites, err)
		}
		if server.Requests() != before {
			t.Fatalf("%v: an invalid site list must send no request", sites)
		}
	}
}
