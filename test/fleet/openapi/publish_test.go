package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"go.miloapis.com/netbox-provider/internal/fleet"
	kubeYaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"k8s.io/kube-openapi/pkg/spec3"
)

// pins lists every reviewed pin built from a manifest here, with the
// manifest and whether the Device UUID completion patch is applied.
var pins = []struct {
	pin, manifest  string
	uuidCompletion bool
}{
	{fleet.ReviewedProjectSchema, "v0.0.4", false},
	{fleet.UUIDCompletionProjectSchema, "v0.0.4", true},
	{fleet.ClaimModelProjectSchema, "claim-model", false},
	{fleet.ClaimModelUUIDCompletionProjectSchema, "claim-model", true},
	{fleet.InventorySizeProjectSchema, "inventory-size", false},
	{fleet.InventorySizeUUIDCompletionProjectSchema, "inventory-size", true},
	{fleet.ZeroUSideProjectSchema, "zero-u-side", false},
	{fleet.ZeroUSideUUIDCompletionProjectSchema, "zero-u-side", true},
	{fleet.RAIDDriveProjectSchema, "raid-drive", false},
	{fleet.RAIDDriveUUIDCompletionProjectSchema, "raid-drive", true},
	{fleet.ExternalWorkloadProjectSchema, "external-workload", false},
	{fleet.ExternalWorkloadUUIDCompletionProjectSchema, "external-workload", true},
	{fleet.HostAddressesProjectSchema, "host-addresses", false},
	{fleet.HostAddressesUUIDCompletionProjectSchema, "host-addresses", true},
	{fleet.ObservedSpecProjectSchema, "observed-spec", false},
	{fleet.ObservedSpecUUIDCompletionProjectSchema, "observed-spec", true},
}

// claimModel lists the pins whose document serves a DeviceClaim that names
// its DeviceType. A source writes nothing under the others, even where its
// pin qualifies the Device schema.
var claimModel = map[string]bool{
	fleet.ClaimModelProjectSchema: true, fleet.ClaimModelUUIDCompletionProjectSchema: true,
	fleet.InventorySizeProjectSchema: true, fleet.InventorySizeUUIDCompletionProjectSchema: true,
	fleet.ZeroUSideProjectSchema: true, fleet.ZeroUSideUUIDCompletionProjectSchema: true,
	fleet.RAIDDriveProjectSchema: true, fleet.RAIDDriveUUIDCompletionProjectSchema: true,
	fleet.ExternalWorkloadProjectSchema: true, fleet.ExternalWorkloadUUIDCompletionProjectSchema: true,
	fleet.HostAddressesProjectSchema: true, fleet.HostAddressesUUIDCompletionProjectSchema: true,
	fleet.ObservedSpecProjectSchema: true, fleet.ObservedSpecUUIDCompletionProjectSchema: true,
}

// hostAddresses lists the pins whose documents serve Device.spec.addresses.
// Addresses are planned only under these.
var hostAddresses = map[string]bool{
	fleet.HostAddressesProjectSchema: true, fleet.HostAddressesUUIDCompletionProjectSchema: true,
	fleet.ObservedSpecProjectSchema: true, fleet.ObservedSpecUUIDCompletionProjectSchema: true,
}

// Each document qualifies under its own pin and no other.
func TestQualification(t *testing.T) {
	for _, tc := range pins {
		t.Run(tc.manifest+"/"+map[bool]string{false: "release", true: "uuid-completion"}[tc.uuidCompletion], func(t *testing.T) {
			var patch jsonpatch.Patch
			if tc.uuidCompletion {
				patch = uuidCompletionPatch()
			}
			var others []string
			for _, other := range pins {
				if other.pin != tc.pin {
					others = append(others, other.pin)
				}
			}
			testQualification(t, publishedSchema(tc.manifest, patch), tc.pin, others)
		})
	}
}

// The digests a served document reports are those Qualify compares.
func TestProjectSchemaDigests(t *testing.T) {
	data, err := json.Marshal(publishedSchema("claim-model", uuidCompletionPatch()))
	if err != nil {
		t.Fatal(err)
	}
	combined, _, metadata, err := fleet.ProjectSchemaDigests(data)
	if err != nil || combined != fleet.ClaimModelUUIDCompletionProjectSchema || metadata != "af3230fdcd460d542a2a300e92e8bc110de9c7fd9f43391445007c8f8f7eef2b" {
		t.Fatalf("%s %s %v", combined, metadata, err)
	}
	if err := fleet.CheckClaimDocument(data); err != nil {
		t.Fatal(err)
	}
	if err := fleet.CheckClaimDocument([]byte(`{"openapi":"3.0.0"}`)); err == nil || errors.Is(err, fleet.ErrClaimSchemaPredatesModel) {
		t.Fatalf("a document without DeviceClaim: %v", err)
	}
	if _, _, _, err := fleet.ProjectSchemaDigests([]byte(`{"openapi":"3.0.0"}`)); err == nil {
		t.Fatal("a document without the inventory routes has digests")
	}
}

// Addresses are planned only for a Device spec whose addresses have every
// field this controller writes. The reviewed manifests are read as they are;
// the partial lists are edited in memory only.
func TestDeviceAddressesInDocument(t *testing.T) {
	reviewed, err := json.Marshal(publishedSchema("host-addresses", nil))
	if err != nil {
		t.Fatal(err)
	}
	if served, err := fleet.DeviceAddressesInDocument(reviewed); err != nil || !served {
		t.Fatalf("the reviewed Device with addresses: %v %v", served, err)
	}
	data, err := json.Marshal(publishedSchema("external-workload", nil))
	if err != nil {
		t.Fatal(err)
	}
	if served, err := fleet.DeviceAddressesInDocument(data); err != nil || served {
		t.Fatalf("a reviewed Device without addresses: %v %v", served, err)
	}
	with := func(fields ...string) []byte {
		t.Helper()
		var document map[string]any
		if err := json.Unmarshal(data, &document); err != nil {
			t.Fatal(err)
		}
		properties := map[string]any{}
		for _, field := range fields {
			properties[field] = map[string]any{"type": "string"}
		}
		at := document
		for _, key := range []string{"components", "schemas", "com.datumapis.fleet.v1alpha1.Device", "properties", "spec", "properties"} {
			at = at[key].(map[string]any)
		}
		at["addresses"] = map[string]any{"type": "array", "items": map[string]any{"type": "object", "properties": properties}}
		out, err := json.Marshal(document)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if served, err := fleet.DeviceAddressesInDocument(with("address", "family", "interface", "primary")); err != nil || !served {
		t.Fatalf("a Device with addresses: %v %v", served, err)
	}
	if served, err := fleet.DeviceAddressesInDocument(with("address", "family", "primary")); err != nil || served {
		t.Fatalf("a Device whose addresses have no interface: %v %v", served, err)
	}
	if _, err := fleet.DeviceAddressesInDocument([]byte(`{"openapi":"3.0.0"}`)); err == nil {
		t.Fatal("a document without Device reported its addresses")
	}
}

// A rendered file that already carries the Device patch digests as the pin
// built from the manifest and that patch, and a Device change moves it.
func TestRenderedSchemaDigests(t *testing.T) {
	source := manifests["inventory-size"]
	decoder := kubeYaml.NewYAMLOrJSONDecoder(bytes.NewReader(input(source[0], source[1])), 4096)
	var rendered bytes.Buffer
	for {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte(`"name":"devices.fleet.datumapis.com"`)) {
			patched, err := uuidCompletionPatch().Apply(raw)
			if err != nil {
				t.Fatal(err)
			}
			raw = patched
		}
		rendered.WriteString("---\n")
		rendered.Write(raw)
		rendered.WriteString("\n")
	}
	digest := func(manifest []byte) string {
		t.Helper()
		data, err := json.Marshal(buildSchema(manifest, nil))
		if err != nil {
			t.Fatal(err)
		}
		combined, _, _, err := fleet.ProjectSchemaDigests(data)
		if err != nil {
			t.Fatal(err)
		}
		return combined
	}
	if got := digest(rendered.Bytes()); got != fleet.InventorySizeUUIDCompletionProjectSchema {
		t.Fatalf("rendered digest %s", got)
	}
	changed := bytes.Replace(rendered.Bytes(), []byte("identity is immutable except"), []byte("identity never changes except"), 1)
	if bytes.Equal(changed, rendered.Bytes()) || digest(changed) == fleet.InventorySizeUUIDCompletionProjectSchema {
		t.Fatal("a changed Device schema kept its digest")
	}
}

func testQualification(t *testing.T, document *spec3.OpenAPI, accepted string, others []string) {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet || req.URL.Path != "/openapi/v3/apis/fleet.datumapis.com/v1alpha1" {
			t.Error("unexpected request")
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(document); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	reader, err := fleet.NewProjectSchema(&rest.Config{Host: server.URL, Transport: server.Client().Transport})
	if err != nil {
		t.Fatal(err)
	}
	check := func(pin, want string) {
		t.Helper()
		err := reader.Qualify(t.Context(), pin)
		if want == "" {
			if err != nil {
				t.Fatal(err)
			}
			return
		}
		if err == nil || err.Error() != "project OpenAPI: "+want {
			t.Fatalf("want %s, got %v", want, err)
		}
	}
	check(accepted, "")
	claimErr := reader.CheckClaimSchema(t.Context())
	if want := claimModel[accepted]; (want && claimErr != nil) || (!want && !errors.Is(claimErr, fleet.ErrClaimSchemaPredatesModel)) {
		t.Fatalf("claim schema: %v", claimErr)
	}
	if addresses, err := reader.CheckWriteSchema(t.Context()); addresses != hostAddresses[accepted] || (err == nil) != (claimErr == nil) || err != nil && err.Error() != claimErr.Error() {
		t.Fatalf("write schema: addresses %v, %v; claim schema: %v", addresses, err, claimErr)
	}
	for _, other := range others {
		check(other, "inventory pin mismatch")
	}
	check(fleet.CandidateProjectSchema, "inventory and metadata pin mismatch")
	for name, want := range map[string]string{"com.datumapis.fleet.v1alpha1.Device": "inventory pin mismatch", "io.k8s.apimachinery.pkg.apis.meta.v1.ObjectMeta": "metadata pin mismatch"} {
		component := document.Components.Schemas[name]
		description := component.Description
		component.Description += " synthetic drift"
		check(accepted, want)
		component.Description = description
	}
}
