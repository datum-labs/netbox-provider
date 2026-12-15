package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"go.miloapis.com/netbox-provider/internal/fleet"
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
	{fleet.CredentialProjectSchema, "main-f8698013", false},
	{fleet.CredentialUUIDCompletionProjectSchema, "main-f8698013", true},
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
	data, err := json.Marshal(publishedSchema("main-f8698013", uuidCompletionPatch()))
	if err != nil {
		t.Fatal(err)
	}
	combined, _, metadata, err := fleet.ProjectSchemaDigests(data)
	if err != nil || combined != fleet.CredentialUUIDCompletionProjectSchema || metadata != "af3230fdcd460d542a2a300e92e8bc110de9c7fd9f43391445007c8f8f7eef2b" {
		t.Fatalf("%s %s %v", combined, metadata, err)
	}
	if _, _, _, err := fleet.ProjectSchemaDigests([]byte(`{"openapi":"3.0.0"}`)); err == nil {
		t.Fatal("a document without the inventory routes has digests")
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
