// SPDX-License-Identifier: AGPL-3.0-only

package cmd

import (
	"slices"
	"strings"
	"testing"

	"go.miloapis.com/netbox-provider/internal/config"
)

func TestSharedWriteProfileIsCheckedAtStartup(t *testing.T) {
	const pin = "synthetic-schema-pin"
	valid := func() config.FleetConfig {
		return config.FleetConfig{PhysicalSchemaSHA256: pin, SharedPhysicalWrite: &config.SharedPhysicalWrite{
			Namespace: "example-sources", Name: "example-source", UID: "example-uid", Generation: 7, SourceID: "example-netbox",
			URL: "https://netbox.example.invalid", Target: "example-target", Sites: []int64{3, 1, 2},
			MappingRevision: "example-revision", MappingResourceVersion: "42",
		}}
	}
	run := func(edit func(*config.FleetConfig), election, watched string, openAPI bool) error {
		fleetConfig := valid()
		if edit != nil {
			edit(&fleetConfig)
		}
		shared, err := sharedWrite(fleetConfig, election, watched, openAPI)
		if err != nil && shared != nil {
			t.Fatal("a rejected profile must not return an authority")
		}
		return err
	}

	if shared, err := sharedWrite(config.FleetConfig{}, "", "", false); shared != nil || err != nil {
		t.Fatalf("no profile must configure nothing: %v %v", shared, err)
	}
	shared, err := sharedWrite(valid(), "example-leases", "example-sources", true)
	if err != nil {
		t.Fatal(err)
	}
	if shared.Source.Namespace != "example-sources" || shared.Source.Name != "example-source" || shared.UID != "example-uid" ||
		shared.System != "example-netbox" || shared.URL != "https://netbox.example.invalid" || shared.Target != "example-target" ||
		shared.Revision != "example-revision" || shared.Schema != pin || shared.Generation != 7 || shared.MappingRV != "42" ||
		!slices.Equal(shared.Sites, []int64{3, 1, 2}) {
		t.Fatalf("authority does not carry the reviewed pins: %+v", shared)
	}

	sixtyFour := make([]int64, 64)
	for i := range sixtyFour {
		sixtyFour[i] = int64(i + 1)
	}
	for name, sites := range map[string][]int64{"one site": {9}, "sixty-four sites": sixtyFour} {
		if err := run(func(c *config.FleetConfig) { c.SharedPhysicalWrite.Sites = sites }, "example-leases", "example-sources", true); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	for name, sites := range map[string][]int64{
		"no sites": nil, "empty sites": {}, "repeated site": {1, 2, 1}, "zero site": {1, 0}, "negative site": {1, -2},
		"sixty-five sites": append(slices.Clone(sixtyFour), 65),
	} {
		err := run(func(c *config.FleetConfig) { c.SharedPhysicalWrite.Sites = sites }, "example-leases", "example-sources", true)
		if err == nil || !strings.Contains(err.Error(), "sites must list 1 to 64 positive site IDs, each once") {
			t.Errorf("%s: %v", name, err)
		}
	}

	for name, test := range map[string]struct {
		edit              func(*config.FleetConfig)
		election, watched string
		openAPI           bool
	}{
		"no leader election":    {nil, "", "example-sources", true},
		"no watched namespace":  {nil, "example-leases", "", true},
		"another namespace":     {nil, "example-leases", "example-other", true},
		"no project OpenAPI":    {nil, "example-leases", "example-sources", false},
		"single-site profile":   {func(c *config.FleetConfig) { c.PhysicalSourceID = "example-netbox" }, "example-leases", "example-sources", true},
		"no source name":        {func(c *config.FleetConfig) { c.SharedPhysicalWrite.Name = "" }, "example-leases", "example-sources", true},
		"no source identity":    {func(c *config.FleetConfig) { c.SharedPhysicalWrite.SourceID = "" }, "example-leases", "example-sources", true},
		"no namespace anywhere": {func(c *config.FleetConfig) { c.SharedPhysicalWrite.Namespace = "" }, "example-leases", "", true},
	} {
		err := run(test.edit, test.election, test.watched, test.openAPI)
		if err == nil || !strings.Contains(err.Error(), "requires the watched source") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
