// SPDX-License-Identifier: AGPL-3.0-only

package netbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.miloapis.com/netbox-provider/internal/netbox"
	"go.miloapis.com/netbox-provider/internal/netbox/netboxtest"
)

// newTLSServer starts a local TLS server whose connection-teardown noise is
// discarded.
func newTLSServer(handler http.Handler) *httptest.Server {
	server := httptest.NewUnstartedServer(handler)
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	return server
}

func newClient(t *testing.T, server *httptest.Server, base string, limits netbox.Limits) *netbox.Client {
	t.Helper()
	client, err := netbox.New(netbox.Config{BaseURL: base, Token: "synthetic", Scheme: "Bearer", HTTPClient: server.Client(), Limits: limits})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestPaginationPrefixAndConcurrentReads(t *testing.T) {
	for _, scheme := range []string{"Bearer", "Token"} {
		t.Run(scheme, func(t *testing.T) {
			server := newTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.Header.Get("Authorization") != scheme+" synthetic" || r.URL.Path != "/prefix/api/dcim/devices/" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				if r.URL.Query().Get("offset") == "" {
					_, _ = fmt.Fprint(w, `{"count":2,"next":"?limit=200&offset=1&ordering=id","results":[{"id":2}]}`)
				} else {
					_, _ = fmt.Fprint(w, `{"count":2,"next":null,"results":[{"id":1}]}`)
				}
			}))
			defer server.Close()
			client, err := netbox.New(netbox.Config{BaseURL: server.URL + "/prefix/", Token: "synthetic", Scheme: scheme, HTTPClient: server.Client()})
			if err != nil {
				t.Fatal(err)
			}
			var group sync.WaitGroup
			for range 8 {
				group.Go(func() {
					records, err := client.List(context.Background(), netbox.CollectionDevices, nil)
					if err != nil || len(records) != 2 || !strings.Contains(string(records[0]), `"id":1`) {
						t.Errorf("records=%s err=%v", records, err)
					}
				})
			}
			group.Wait()
		})
	}
}

func TestUnsafePaginationLinks(t *testing.T) {
	for _, next := range []string{
		"https://untrusted.invalid/api/dcim/devices/", "http://untrusted.invalid/api/dcim/devices/",
		"/api/users/tokens/", "?token=synthetic", "?limit=%zz", "?limit=200&ordering=-id",
		"/api/dcim/devices/#fragment", "?start=100", "/api/dcim/%64evices/", "?limit=200&offset=1&site_id=9",
		"?limit=200&limit=3",
	} {
		t.Run(next, func(t *testing.T) {
			var calls atomic.Int32
			server := newTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				_, _ = fmt.Fprintf(w, `{"count":2,"next":%q,"results":[{"id":1}]}`, next)
			}))
			defer server.Close()
			records, err := newClient(t, server, server.URL, netbox.Limits{}).List(context.Background(), netbox.CollectionDevices, nil)
			if err == nil || records != nil || calls.Load() != 1 {
				t.Fatalf("records=%v err=%v calls=%d", records, err, calls.Load())
			}
		})
	}
}

func TestScopeFilterMustSurvivePagination(t *testing.T) {
	for name, next := range map[string]string{
		"dropped": "?limit=200&offset=1&ordering=id",
		"changed": "?limit=200&offset=1&ordering=id&site_id=1&site_id=3",
		"kept":    "?limit=200&offset=1&ordering=id&site_id=2&site_id=1",
	} {
		t.Run(name, func(t *testing.T) {
			server := newTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.URL.Query()["site_id"]; len(got) != 2 {
					t.Errorf("filter not sent: %v", got)
				}
				if r.URL.Query().Get("offset") == "" {
					_, _ = fmt.Fprintf(w, `{"count":2,"next":%q,"results":[{"id":1}]}`, next)
				} else {
					_, _ = fmt.Fprint(w, `{"count":2,"next":null,"results":[{"id":2}]}`)
				}
			}))
			defer server.Close()
			filter := url.Values{"site_id": {"1", "2"}}
			records, err := newClient(t, server, server.URL, netbox.Limits{}).List(context.Background(), netbox.CollectionDevices, filter)
			if (name == "kept") != (err == nil) {
				t.Fatalf("records=%d err=%v", len(records), err)
			}
		})
	}
}

func TestErrorsNeverReturnPartialRecordsOrBodies(t *testing.T) {
	for _, status := range []int{301, 302, 401, 403, 404, 429, 500, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var calls atomic.Int32
			server := newTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					_, _ = fmt.Fprint(w, `{"count":2,"next":"?offset=1","results":[{"id":1}]}`)
					return
				}
				w.Header().Set("Location", "/secret")
				w.WriteHeader(status)
				_, _ = fmt.Fprint(w, "synthetic-sensitive-response")
			}))
			defer server.Close()
			records, err := newClient(t, server, server.URL, netbox.Limits{}).List(context.Background(), netbox.CollectionDevices, nil)
			if err == nil || records != nil || calls.Load() != 2 || strings.Contains(err.Error(), "sensitive") || strings.Contains(err.Error(), "synthetic") {
				t.Fatalf("records=%v err=%v calls=%d", records, err, calls.Load())
			}
			rejected := status == http.StatusUnauthorized || status == http.StatusForbidden
			if errors.Is(err, netbox.ErrCredentialsRejected) != rejected {
				t.Fatalf("status %d: credentials rejected = %v, want %v", status, !rejected, rejected)
			}
		})
	}
}

func TestCountAndIdentityConsistency(t *testing.T) {
	for name, pages := range map[string][]string{
		"count changes":     {`{"count":2,"next":"?offset=1","results":[{"id":1}]}`, `{"count":3,"next":null,"results":[{"id":2}]}`},
		"short total":       {`{"count":3,"next":"?offset=1","results":[{"id":1}]}`, `{"count":3,"next":null,"results":[{"id":2}]}`},
		"over count":        {`{"count":1,"next":null,"results":[{"id":1},{"id":2}]}`},
		"duplicate id":      {`{"count":2,"next":"?offset=1","results":[{"id":1}]}`, `{"count":2,"next":null,"results":[{"id":1}]}`},
		"empty nonterminal": {`{"count":1,"next":"?offset=1","results":[]}`},
		"string id":         {`{"count":1,"next":null,"results":[{"id":"1"}]}`},
		"zero id":           {`{"count":1,"next":null,"results":[{"id":0}]}`},
		"missing id":        {`{"count":1,"next":null,"results":[{"name":"x"}]}`},
		"cycle":             {`{"count":3,"next":"?offset=1","results":[{"id":1}]}`, `{"count":3,"next":"?offset=1","results":[{"id":2}]}`},
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			server := newTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprint(w, pages[min(int(calls.Add(1))-1, len(pages)-1)])
			}))
			defer server.Close()
			if records, err := newClient(t, server, server.URL, netbox.Limits{}).List(context.Background(), netbox.CollectionDevices, nil); err == nil || records != nil {
				t.Fatalf("accepted inconsistent collection: %s", records)
			}
		})
	}
}

func TestDecodePageRejectsMalformedAndOversizedInput(t *testing.T) {
	for _, body := range []string{
		`{}`, `null`, `[]`, `{"count":0,"next":null,"results":null}`, `{"count":0,"next":null,"results":{}}`,
		`{"count":0,"next":"","results":[]}`, `{"count":0,"next":false,"results":[]}`, `{"count":0,"results":[]}`,
		`{"next":null,"results":[]}`, `{"count":-1,"next":null,"results":[]}`, `{"count":"1","next":null,"results":[]}`,
		`{"count":0,"next":null,"results":[]} {}`, strings.Repeat(" ", 1025),
	} {
		if _, err := netbox.DecodePage(strings.NewReader(body), 1024); err == nil {
			t.Fatalf("accepted malformed input %.40q", body)
		}
	}
}

func TestConfiguration(t *testing.T) {
	for _, base := range []string{
		"", "http://example.invalid", "https://user:secret@example.invalid", "https://example.invalid?token=secret",
		"https://example.invalid#fragment", "https://example.invalid/%2e", "https://example.invalid/../", "https://example.invalid/api",
		"https://example.invalid/prefix/api/", "https://", "ftp://example.invalid",
	} {
		if _, err := netbox.New(netbox.Config{BaseURL: base, Token: "synthetic", Scheme: "Bearer"}); err == nil {
			t.Fatalf("accepted unsafe URL %q", base)
		}
	}
	for _, token := range []string{"", "secret\n", "secret token", "\t"} {
		if _, err := netbox.New(netbox.Config{BaseURL: "https://example.invalid", Token: token, Scheme: "Bearer"}); err == nil {
			t.Fatal("accepted invalid token")
		}
	}
	if _, err := netbox.New(netbox.Config{BaseURL: "https://example.invalid", Token: "synthetic", Scheme: "Basic"}); err == nil {
		t.Fatal("accepted unsupported auth")
	}
	client, err := netbox.New(netbox.Config{BaseURL: "https://example.invalid", Token: "synthetic", Scheme: "Bearer"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.List(context.Background(), "users/tokens", nil); err == nil {
		t.Fatal("read an unsupported collection")
	}
	if _, err := client.List(context.Background(), netbox.CollectionDevices, url.Values{"offset": {"9"}}); err == nil {
		t.Fatal("accepted a filter that overrides pagination")
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	var followed atomic.Bool
	server := newTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			followed.Store(true)
		}
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	defer server.Close()
	if _, err := newClient(t, server, server.URL, netbox.Limits{}).List(context.Background(), netbox.CollectionSites, nil); err == nil || followed.Load() {
		t.Fatalf("redirect followed=%v err=%v", followed.Load(), err)
	}
}

func TestCancellation(t *testing.T) {
	server := newTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if records, err := newClient(t, server, server.URL, netbox.Limits{}).List(ctx, netbox.CollectionDevices, nil); err == nil || records != nil {
		t.Fatal("cancelled collection returned records")
	}
}

func TestPageAndRecordBounds(t *testing.T) {
	var calls atomic.Int32
	server := newTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		_, _ = fmt.Fprintf(w, `{"count":100000,"next":"?offset=%d","results":[{"id":%d},{"id":%d}]}`, n, 2*n, 2*n+1)
	}))
	defer server.Close()
	limits := netbox.Limits{PageBytes: 1 << 20, CollectionBytes: 64 << 20, Pages: 5, Records: 1000}
	if _, err := newClient(t, server, server.URL, limits).List(context.Background(), netbox.CollectionDevices, nil); err == nil || calls.Load() != 5 {
		t.Fatalf("page limit not enforced: calls=%d err=%v", calls.Load(), err)
	}
	calls.Store(0)
	limits = netbox.Limits{PageBytes: 1 << 20, CollectionBytes: 64 << 20, Pages: 100, Records: 5}
	if _, err := newClient(t, server, server.URL, limits).List(context.Background(), netbox.CollectionDevices, nil); err == nil || !strings.Contains(err.Error(), "record limit") {
		t.Fatalf("record limit not enforced: %v", err)
	}
}

func TestByteBudgets(t *testing.T) {
	server := newTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := len(r.URL.Query().Get("offset"))
		_, _ = fmt.Fprintf(w, `{"count":3,"next":"?offset=1%s","results":[{"id":%d,"pad":%q}]}`, strings.Repeat("1", n), n+1, strings.Repeat("x", 300))
	}))
	defer server.Close()
	limits := netbox.Limits{PageBytes: 200, CollectionBytes: 1 << 20, Pages: 10, Records: 10}
	if _, err := newClient(t, server, server.URL, limits).List(context.Background(), netbox.CollectionDevices, nil); err == nil || !strings.Contains(err.Error(), "page exceeds") {
		t.Fatalf("page byte limit not enforced: %v", err)
	}
	limits = netbox.Limits{PageBytes: 1 << 20, CollectionBytes: 700, Pages: 10, Records: 10}
	if _, err := newClient(t, server, server.URL, limits).List(context.Background(), netbox.CollectionDevices, nil); err == nil || !strings.Contains(err.Error(), "collection byte limit") {
		t.Fatalf("collection byte limit not enforced: %v", err)
	}
}

func TestSnapshotAllowlistsFieldsAndIsStable(t *testing.T) {
	data, err := netboxtest.LoadFixture()
	if err != nil {
		t.Fatal(err)
	}
	server := netboxtest.New(data)
	defer server.Close()
	client := newClient(t, server.Server, server.RootURL(), netbox.Limits{})
	now := time.Date(2026, 1, 2, 3, 4, 5, 600, time.UTC)
	first, err := client.Snapshot(context.Background(), netbox.Scope{}, now)
	if err != nil {
		t.Fatal(err)
	}
	second, err := client.Snapshot(context.Background(), netbox.Scope{}, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if first.Digest() != second.Digest() || !strings.HasPrefix(first.Digest(), "sha256:") || len(first.Digest()) != 71 {
		t.Fatalf("digest unstable or malformed: %s %s", first.Digest(), second.Digest())
	}
	if !first.ObservedAt.Equal(now.Truncate(time.Second)) {
		t.Fatalf("observedAt %v", first.ObservedAt)
	}
	encoded, _ := json.Marshal(first)
	for _, forbidden := range []string{"must-not-be-retained", "synthetic-oob-secret-7f3a", "oob_password", "custom_fields", "synthetic comment", "https://", "1000BASE-T", "\"Front\"", "mac_address", "comments"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Errorf("snapshot retained non-allowlisted content %q", forbidden)
		}
	}
	counts := first.Counts()
	if counts[netbox.CollectionDevices] != 9 || counts[netbox.CollectionRacks] != 2 || counts[netbox.CollectionDeviceTypes] != 5 ||
		counts[netbox.CollectionInterfaces] != 11 || counts[netbox.CollectionPowerOutlets] != 2 || counts[netbox.CollectionCables] != 9 ||
		counts[netbox.CollectionPowerFeeds] != 3 || counts[netbox.CollectionPowerPanels] != 1 || counts[netbox.CollectionRearPorts] != 1 || counts[netbox.CollectionFrontPorts] != 1 {
		t.Fatalf("counts %v", counts)
	}
	outlet := first.Components[netbox.CollectionPowerOutlets][0]
	if outlet.Device == nil || outlet.Device.ID != 1008 || outlet.PowerPort == nil || outlet.PowerPort.ID != 3010 || netbox.ChoiceValue(outlet.Type) != "iec-60320-c13" {
		t.Errorf("power outlet decoded as %+v", outlet)
	}
	front := first.Components[netbox.CollectionFrontPorts][0]
	if len(front.RearPorts) != 2 || front.RearPorts[0].RearPort == nil || *front.RearPorts[0].RearPort != 2100 ||
		front.RearPorts[1].RearPort == nil || *front.RearPorts[1].RearPort != 2100 || *front.RearPorts[1].Position != 2 {
		t.Errorf("front port rear mappings decoded as %+v", front.RearPorts)
	}
	if counts[netbox.CollectionIPAddresses] != 3 || first.IPAddresses[0].ID != 9000 || first.IPAddresses[0].VRF != nil {
		t.Errorf("out-of-band IP records %+v", first.IPAddresses)
	}
	cable := first.Cables[0]
	if cable.Type != "dac-passive" || netbox.ChoiceValue(cable.Status) != "connected" || len(cable.ATerminations) != 1 ||
		cable.ATerminations[0] != (netbox.Termination{ObjectType: "dcim.interface", ObjectID: 2001}) {
		t.Errorf("cable decoded as %+v", cable)
	}
	if first.Cables[1].Type != "" {
		t.Error("a null cable type was not decoded as empty")
	}
	feed := first.PowerFeeds[0]
	if feed.PowerPanel == nil || feed.PowerPanel.ID != 7000 || netbox.ChoiceValue(feed.Supply) != "ac" || feed.Voltage == nil || *feed.Voltage != 208 {
		t.Errorf("power feed decoded as %+v", feed)
	}
	byID := map[int64]netbox.Device{}
	for _, d := range first.Devices {
		byID[d.ID] = d
	}
	if byID[1002].Role == nil || byID[1002].Role.Slug != "server" {
		t.Error("NetBox 3 device_role was not decoded as the role")
	}
	// Only a status that says the device is not installed is retained, so
	// installed devices keep the digest they had before status was read.
	if netbox.ChoiceValue(byID[1001].Status) != "planned" || byID[1000].Status != nil || byID[1002].Status != nil {
		t.Errorf("status retained as %+v %+v %+v", byID[1001].Status, byID[1000].Status, byID[1002].Status)
	}
	withStatus := func(status string) string {
		var device netbox.Device
		if err := json.Unmarshal([]byte(`{"id": 1, "status": {"value": "`+status+`", "label": "synthetic"}}`), &device); err != nil {
			t.Fatal(err)
		}
		return (&netbox.Snapshot{Devices: []netbox.Device{device}}).Digest()
	}
	without := (&netbox.Snapshot{Devices: []netbox.Device{{ID: 1}}}).Digest()
	for status, moves := range map[string]bool{"active": false, "offline": false, "failed": false, "inventory": false, "decommissioning": false, "planned": true, "staged": true} {
		if (withStatus(status) != without) != moves {
			t.Errorf("status %s: digest moved = %v, want %v", status, !moves, moves)
		}
	}
	if withStatus("planned") == withStatus("staged") {
		t.Error("a planned and a staged device share a digest")
	}
	if byID[1001].AssetTag != "" || byID[1000].AssetTag != "SYNTH-ASSET-0001" {
		t.Error("asset tags decoded incorrectly")
	}
	for _, dt := range first.DeviceTypes {
		if dt.ID == 501 && (dt.UHeight == nil || *dt.UHeight != 2) {
			t.Error("string decimal was not decoded")
		}
	}

	scoped, err := client.Snapshot(context.Background(), netbox.Scope{SiteIDs: []int64{2}}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(scoped.Sites) != 1 || len(scoped.Devices) != 1 || len(scoped.Racks) != 1 || len(scoped.DeviceTypes) != 5 {
		t.Fatalf("scope not applied: sites=%d devices=%d racks=%d", len(scoped.Sites), len(scoped.Devices), len(scoped.Racks))
	}
	for _, auth := range server.Authorizations() {
		if auth != "Bearer synthetic" {
			t.Fatalf("unexpected authorization %q", auth)
		}
	}
}

func TestSnapshotFailsWhollyOnAnyCollectionError(t *testing.T) {
	data, err := netboxtest.LoadFixture()
	if err != nil {
		t.Fatal(err)
	}
	server := netboxtest.New(data)
	defer server.Close()
	server.Fail(netbox.CollectionDevices, http.StatusBadGateway)
	snapshot, err := newClient(t, server.Server, server.RootURL(), netbox.Limits{}).Snapshot(context.Background(), netbox.Scope{}, time.Now())
	if err == nil || snapshot != nil || strings.Contains(err.Error(), "sensitive") {
		t.Fatalf("snapshot=%v err=%v", snapshot, err)
	}
}

func TestCollectionTimeoutBoundsEachCollection(t *testing.T) {
	server := newTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		_, _ = fmt.Fprint(w, `{"count":1,"next":null,"results":[{"id":1}]}`)
	}))
	defer server.Close()
	limits := netbox.DefaultLimits
	limits.CollectionTimeout = 100 * time.Millisecond
	if _, err := newClient(t, server, server.URL, limits).List(context.Background(), netbox.CollectionDevices, nil); err == nil {
		t.Fatal("a collection read outlived its timeout")
	}
	limits.CollectionTimeout = 5 * time.Second
	if records, err := newClient(t, server, server.URL, limits).List(context.Background(), netbox.CollectionDevices, nil); err != nil || len(records) != 1 {
		t.Fatalf("records %d err %v", len(records), err)
	}
	if netbox.PagesFor(20000) != netbox.DefaultLimits.Pages || netbox.PagesFor(1000000) != 5001 {
		t.Fatalf("pages %d %d", netbox.PagesFor(20000), netbox.PagesFor(1000000))
	}
}

func TestInterfaceMACPrefersThePrimaryMACAddress(t *testing.T) {
	for _, tt := range []struct {
		name, record, want string
	}{
		{"primary only", `{"id": 1, "primary_mac_address": {"id": 7, "url": "https://netbox.example.invalid/api/dcim/mac-addresses/7/", "mac_address": "02:00:00:00:00:07", "description": "dropped"}}`, "02:00:00:00:00:07"},
		{"primary over legacy", `{"id": 1, "primary_mac_address": {"id": 7, "mac_address": "02:00:00:00:00:07"}, "mac_address": "02:00:00:00:00:08"}`, "02:00:00:00:00:07"},
		{"legacy only", `{"id": 1, "mac_address": "02-00-00-00-00-08"}`, "02-00-00-00-00-08"},
		{"null primary", `{"id": 1, "primary_mac_address": null, "mac_address": "02:00:00:00:00:08"}`, "02:00:00:00:00:08"},
		{"primary without a value", `{"id": 1, "primary_mac_address": {"id": 7, "mac_address": null}, "mac_address": "02:00:00:00:00:08"}`, "02:00:00:00:00:08"},
		{"none", `{"id": 1, "mac_address": null}`, ""},
		{"camel-case field is not NetBox's", `{"id": 1, "macAddress": "02:00:00:00:00:09"}`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var c netbox.Component
			if err := json.Unmarshal([]byte(tt.record), &c); err != nil {
				t.Fatal(err)
			}
			if c.MACAddress != tt.want || c.ID != 1 {
				t.Errorf("decoded %+v, want MAC %q", c, tt.want)
			}
			encoded, _ := json.Marshal(c)
			for _, forbidden := range []string{"https://", "dropped", "primary_mac_address"} {
				if strings.Contains(string(encoded), forbidden) {
					t.Errorf("retained %q: %s", forbidden, encoded)
				}
			}
		})
	}
}

func TestSnapshotReadsAddressesOnlyOnNamedBMCInterfaces(t *testing.T) {
	data, err := netboxtest.LoadFixture()
	if err != nil {
		t.Fatal(err)
	}
	server := netboxtest.New(data)
	defer server.Close()
	// A BMC port on the device whose out-of-band IP is 9000, carrying that
	// address and one more; an address on an interface nobody names; and a
	// virtual machine interface's address whose interface ID is the same.
	server.Add(netbox.CollectionInterfaces, map[string]any{"id": float64(2090), "device": map[string]any{"id": float64(1000)}, "name": "bmc0", "type": map[string]any{"value": "1000base-t"}})
	server.Set(netbox.CollectionIPAddresses, 9000, "assigned_object_type", netbox.ObjectTypeInterface)
	server.Set(netbox.CollectionIPAddresses, 9000, "assigned_object_id", float64(2090))
	server.Add(netbox.CollectionIPAddresses, map[string]any{"id": float64(9100), "address": "192.0.2.50/24", "status": map[string]any{"value": "deprecated", "label": "Deprecated"}, "assigned_object_type": netbox.ObjectTypeInterface, "assigned_object_id": float64(2090), "dns_name": "must-not-be-retained.example.invalid"})
	server.Add(netbox.CollectionIPAddresses, map[string]any{"id": float64(9101), "address": "192.0.2.60/24", "assigned_object_type": netbox.ObjectTypeInterface, "assigned_object_id": float64(2000)})
	server.Add(netbox.CollectionIPAddresses, map[string]any{"id": float64(9102), "address": "192.0.2.70/24", "assigned_object_type": "virtualization.vminterface", "assigned_object_id": float64(2090)})
	client := newClient(t, server.Server, server.RootURL(), netbox.Limits{})
	read := func(scope netbox.Scope) *netbox.Snapshot {
		snapshot, err := client.Snapshot(context.Background(), scope, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
		if err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(snapshot)
		for _, forbidden := range []string{"must-not-be-retained", "Deprecated"} {
			if strings.Contains(string(encoded), forbidden) {
				t.Errorf("snapshot retained non-allowlisted content %q of an interface address", forbidden)
			}
		}
		return snapshot
	}

	// With no BMC interface named, the out-of-band records are retained
	// exactly as before: no interface, no status, and the same digest as a
	// NetBox that assigns the address to nothing.
	unnamed := read(netbox.Scope{})
	want := []netbox.IPAddress{{ID: 9000, Address: "192.0.2.10/24"}, {ID: 9002, Address: "192.0.2.12/24"}, {ID: 9007, Address: "2001:db8::7/64"}}
	if !reflect.DeepEqual(unnamed.IPAddresses, want) {
		t.Errorf("with no BMC interface named, addresses %+v", unnamed.IPAddresses)
	}
	server.Unset(netbox.CollectionIPAddresses, 9000, "assigned_object_type")
	server.Unset(netbox.CollectionIPAddresses, 9000, "assigned_object_id")
	if unassigned := read(netbox.Scope{}); unassigned.Digest() != unnamed.Digest() {
		t.Error("an out-of-band IP's interface changed the digest of a source that names no BMC interface")
	}
	server.Set(netbox.CollectionIPAddresses, 9000, "assigned_object_type", netbox.ObjectTypeInterface)
	server.Set(netbox.CollectionIPAddresses, 9000, "assigned_object_id", float64(2090))

	// With it named: the shared record is kept once, with its interface;
	// the other interface's and the virtual machine's are not read.
	named := read(netbox.Scope{BMCInterfaceNames: []string{"bmc0"}})
	want = []netbox.IPAddress{
		{ID: 9000, Address: "192.0.2.10/24", AssignedObjectType: netbox.ObjectTypeInterface, AssignedObjectID: 2090, Status: &netbox.Choice{Value: "active"}},
		{ID: 9002, Address: "192.0.2.12/24"}, {ID: 9007, Address: "2001:db8::7/64"},
		{ID: 9100, Address: "192.0.2.50/24", AssignedObjectType: netbox.ObjectTypeInterface, AssignedObjectID: 2090, Status: &netbox.Choice{Value: "deprecated"}},
	}
	if !reflect.DeepEqual(named.IPAddresses, want) {
		t.Errorf("with the BMC interface named, addresses %+v", named.IPAddresses)
	}
}

func TestSnapshotKeepsOnlyARetiredOutOfBandIPStatus(t *testing.T) {
	data, err := netboxtest.LoadFixture()
	if err != nil {
		t.Fatal(err)
	}
	server := netboxtest.New(data)
	defer server.Close()
	client := newClient(t, server.Server, server.RootURL(), netbox.Limits{})
	read := func() *netbox.Snapshot {
		snapshot, err := client.Snapshot(context.Background(), netbox.Scope{}, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
		if err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	status := func(s *netbox.Snapshot) *netbox.Choice {
		for _, ip := range s.IPAddresses {
			if ip.ID == 9000 {
				return ip.Status
			}
		}
		t.Fatal("out-of-band IP 9000 not read")
		return nil
	}

	active := read()
	if got := status(active); got != nil {
		t.Errorf("an active out-of-band IP kept status %+v", got)
	}
	server.Set(netbox.CollectionIPAddresses, 9000, "status", map[string]any{"value": "dhcp", "label": "DHCP"})
	if got := read(); status(got) != nil || got.Digest() != active.Digest() {
		t.Errorf("a dhcp out-of-band IP kept status %+v", status(got))
	}
	for _, retired := range []string{"deprecated", "reserved"} {
		server.Set(netbox.CollectionIPAddresses, 9000, "status", map[string]any{"value": retired, "label": "Retired"})
		got := read()
		if s := status(got); s == nil || s.Value != retired {
			t.Errorf("a %s out-of-band IP kept status %+v", retired, s)
		}
		if got.Digest() == active.Digest() {
			t.Errorf("a %s out-of-band IP left the snapshot digest unchanged", retired)
		}
	}
}

func TestSnapshotReadsActiveHostAddressesOfNamedRoles(t *testing.T) {
	data, err := netboxtest.LoadFixture()
	if err != nil {
		t.Fatal(err)
	}
	server := netboxtest.New(data)
	defer server.Close()
	client := newClient(t, server.Server, server.RootURL(), netbox.Limits{})
	read := func(scope netbox.Scope) *netbox.Snapshot {
		snapshot, err := client.Snapshot(context.Background(), scope, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
		if err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(snapshot)
		for _, forbidden := range []string{"must-not-be-retained", "Active", "family"} {
			if strings.Contains(string(encoded), forbidden) {
				t.Errorf("snapshot retained non-allowlisted content %q of a host address", forbidden)
			}
		}
		return snapshot
	}
	before := read(netbox.Scope{})

	// The fixture server (1000) has eth0 (2000) and the LAG bond0 (2002),
	// and the switch (1007) has swp1 (2010). Its out-of-band IP 9000 is also
	// assigned to eth0. NetBox's nested primary IP carries more than its ID.
	primary := func(id float64, address string) map[string]any {
		return map[string]any{"id": id, "address": address, "family": map[string]any{"value": float64(4), "label": "IPv4"}, "dns_name": "must-not-be-retained.example.invalid"}
	}
	server.Set(netbox.CollectionDevices, 1000, "primary_ip4", primary(9200, "203.0.113.10/24"))
	server.Set(netbox.CollectionDevices, 1000, "primary_ip6", map[string]any{"id": float64(9201), "address": "2001:db8:10::10/64"})
	server.Set(netbox.CollectionDevices, 1007, "primary_ip4", primary(9202, "203.0.113.30/24"))
	server.Set(netbox.CollectionIPAddresses, 9000, "assigned_object_type", netbox.ObjectTypeInterface)
	server.Set(netbox.CollectionIPAddresses, 9000, "assigned_object_id", float64(2000))
	active := map[string]any{"value": "active", "label": "Active"}
	server.Add(netbox.CollectionIPAddresses, map[string]any{"id": float64(9200), "address": "203.0.113.10/24", "status": active, "assigned_object_type": netbox.ObjectTypeInterface, "assigned_object_id": float64(2002), "dns_name": "must-not-be-retained.example.invalid"})
	server.Add(netbox.CollectionIPAddresses, map[string]any{"id": float64(9201), "address": "2001:db8:10::10/64", "status": active, "assigned_object_type": netbox.ObjectTypeInterface, "assigned_object_id": float64(2002)})
	server.Add(netbox.CollectionIPAddresses, map[string]any{"id": float64(9202), "address": "203.0.113.30/24", "status": active, "assigned_object_type": netbox.ObjectTypeInterface, "assigned_object_id": float64(2010)})
	server.Add(netbox.CollectionIPAddresses, map[string]any{"id": float64(9203), "address": "203.0.113.11/24", "status": map[string]any{"value": "deprecated"}, "assigned_object_type": netbox.ObjectTypeInterface, "assigned_object_id": float64(2000)})
	server.Add(netbox.CollectionIPAddresses, map[string]any{"id": float64(9204), "address": "203.0.113.12/24", "status": active, "assigned_object_type": "virtualization.vminterface", "assigned_object_id": float64(2002)})

	// A source that names no server role reads no host address and keeps
	// no primary IP, so its digest does not move.
	unnamed := read(netbox.Scope{})
	if unnamed.Digest() != before.Digest() {
		t.Error("host addresses moved the digest of a source that names no server role")
	}

	start := server.Requests()
	read(netbox.Scope{})
	without := server.Requests() - start
	start = server.Requests()
	named := read(netbox.Scope{HostAddressRoles: []string{"server"}})
	// One read covers every server: the four addresses on their interfaces,
	// in two of the fake's two-record pages, not a request per device.
	if with := server.Requests() - start; with != without+2 {
		t.Errorf("%d requests with host addresses, want two more than %d", with, without)
	}
	want := []netbox.IPAddress{
		{ID: 9000, Address: "192.0.2.10/24", AssignedObjectType: netbox.ObjectTypeInterface, AssignedObjectID: 2000, Status: &netbox.Choice{Value: "active"}},
		{ID: 9002, Address: "192.0.2.12/24"}, {ID: 9007, Address: "2001:db8::7/64"},
		{ID: 9200, Address: "203.0.113.10/24", AssignedObjectType: netbox.ObjectTypeInterface, AssignedObjectID: 2002, Status: &netbox.Choice{Value: "active"}},
		{ID: 9201, Address: "2001:db8:10::10/64", AssignedObjectType: netbox.ObjectTypeInterface, AssignedObjectID: 2002, Status: &netbox.Choice{Value: "active"}},
	}
	if !reflect.DeepEqual(named.IPAddresses, want) {
		t.Errorf("host addresses %+v", named.IPAddresses)
	}
	for _, d := range named.Devices {
		switch {
		case d.ID == 1000 && (d.PrimaryIP4 == nil || *d.PrimaryIP4 != netbox.Ref{ID: 9200} || d.PrimaryIP6 == nil || *d.PrimaryIP6 != netbox.Ref{ID: 9201}):
			t.Errorf("server primary IPs %+v %+v", d.PrimaryIP4, d.PrimaryIP6)
		case d.ID != 1000 && (d.PrimaryIP4 != nil || d.PrimaryIP6 != nil):
			t.Errorf("device %d is not a server and kept primary IPs %+v %+v", d.ID, d.PrimaryIP4, d.PrimaryIP6)
		}
	}
	if again := read(netbox.Scope{HostAddressRoles: []string{"server"}}); again.Digest() != named.Digest() {
		t.Error("a re-read of unchanged host addresses moved the digest")
	}

	// A status change among addresses that are not active does not move the
	// digest; one to or from active does.
	server.Set(netbox.CollectionIPAddresses, 9203, "status", map[string]any{"value": "reserved"})
	if read(netbox.Scope{HostAddressRoles: []string{"server"}}).Digest() != named.Digest() {
		t.Error("a status change between inactive host address statuses moved the digest")
	}
	server.Set(netbox.CollectionIPAddresses, 9203, "status", active)
	if read(netbox.Scope{HostAddressRoles: []string{"server"}}).Digest() == named.Digest() {
		t.Error("an address becoming active left the digest unchanged")
	}

	// An interface keeps NetBox's mgmt_only flag only on a server, so the
	// flag on any other interface, or on any interface of a source that
	// reads no host addresses, does not move the digest.
	plain, servers := read(netbox.Scope{}).Digest(), read(netbox.Scope{HostAddressRoles: []string{"server"}}).Digest()
	server.Set(netbox.CollectionInterfaces, 2013, "mgmt_only", true)
	server.Set(netbox.CollectionInterfaces, 2001, "mgmt_only", false)
	if read(netbox.Scope{}).Digest() != plain || read(netbox.Scope{HostAddressRoles: []string{"server"}}).Digest() != servers {
		t.Error("a switch's mgmt_only interface, or a server's interface that is not mgmt_only, moved the digest")
	}
	server.Set(netbox.CollectionInterfaces, 2000, "mgmt_only", true)
	if read(netbox.Scope{}).Digest() != plain {
		t.Error("a server's mgmt_only interface moved the digest of a source that names no server role")
	}
	flagged := read(netbox.Scope{HostAddressRoles: []string{"server"}})
	if flagged.Digest() == servers {
		t.Error("a server's interface becoming mgmt_only left the digest unchanged")
	}
	for _, i := range flagged.Components[netbox.CollectionInterfaces] {
		if i.MgmtOnly != (i.ID == 2000) {
			t.Errorf("interface %d mgmt_only %v", i.ID, i.MgmtOnly)
		}
	}
}
