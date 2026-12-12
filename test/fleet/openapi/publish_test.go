package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"go.miloapis.com/netbox-provider/internal/fleet"
	"k8s.io/client-go/rest"
)

func TestReleasedQualification(t *testing.T) {
	testQualification(t, nil, fleet.ReviewedProjectSchema, fleet.UUIDCompletionProjectSchema)
}

func TestUUIDCompletionQualification(t *testing.T) {
	testQualification(t, uuidCompletionPatch(), fleet.UUIDCompletionProjectSchema, fleet.ReviewedProjectSchema)
}

func testQualification(t *testing.T, patch jsonpatch.Patch, accepted, other string) {
	t.Helper()
	document := publishedSchema(patch)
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
	check(other, "inventory pin mismatch")
	check(fleet.CandidateProjectSchema, "inventory and metadata pin mismatch")
	for name, want := range map[string]string{"com.datumapis.fleet.v1alpha1.Device": "inventory pin mismatch", "io.k8s.apimachinery.pkg.apis.meta.v1.ObjectMeta": "metadata pin mismatch"} {
		component := document.Components.Schemas[name]
		description := component.Description
		component.Description += " synthetic drift"
		check(accepted, want)
		component.Description = description
	}
}
