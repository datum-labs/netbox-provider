package fleet

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/client-go/rest"
)

func TestQualificationRejectsSchemaAndRouteDrift(t *testing.T) {
	paths, schemas := map[string]any{}, map[string]any{}
	for kind, plural := range map[string]string{"Cable": "cables", "Device": "devices", "PowerFeed": "powerfeeds"} {
		name := "com.datumapis.fleet." + Version + "." + kind
		gvk := map[string]any{"group": Group, "version": Version, "kind": kind}
		schemas[name] = map[string]any{"x-kubernetes-group-version-kind": []any{gvk}, "properties": map[string]any{"spec": map[string]any{"properties": map[string]any{"items": map[string]any{"type": "array", "x-kubernetes-list-type": "map", "x-kubernetes-list-map-keys": []any{"id"}}}}}}
		paths["/apis/"+Group+"/"+Version+"/namespaces/{namespace}/"+plural+"/{name}"] = map[string]any{"get": map[string]any{"x-kubernetes-group-version-kind": gvk, "responses": map[string]any{"200": map[string]any{"content": map[string]any{"application/json": map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/" + name}}}}}}}
	}
	for _, kind := range []string{"FieldsV1", "ManagedFieldsEntry", "ObjectMeta", "OwnerReference", "Time"} {
		schemas["io.k8s.apimachinery.pkg.apis.meta.v1."+kind] = map[string]any{"type": "object"}
	}
	canonical, err := json.Marshal(schemas)
	if err != nil {
		t.Fatal(err)
	}
	pin := fmt.Sprintf("%x", sha256.Sum256(canonical))
	document := map[string]any{"openapi": "3.0.0", "paths": paths, "components": map[string]any{"schemas": schemas}}
	data, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if err := qualifyDocument(data, pin); err != nil {
		t.Fatal(err)
	}
	for _, change := range [][2]string{{`"id"`, `"name"`}, {`"map"`, `"atomic"`}, {`"spec":{`, `"spec":{"required":["other"],`}, {`"type":"object"`, `"type":"string"`}, {`"type":"array"`, `"type":"string","type":"array"`}, {`/devices/{name}`, `/other/{name}`}, {`"$ref":"#/components/schemas/com.datumapis.fleet.v1alpha1.Cable"`, `"$ref":"#/components/schemas/com.datumapis.fleet.v1alpha1.Device"`}, {`"schemas":{`, `"schemas":{"extra":{"x-kubernetes-group-version-kind":[{"group":"fleet.datumapis.com","kind":"Device","version":"v1alpha1"}]},`}} {
		mutated := strings.Replace(string(data), change[0], change[1], 1)
		if mutated == string(data) || qualifyDocument([]byte(mutated), pin) == nil {
			t.Errorf("accepted or missed mutation %q", change[0])
		}
	}
}

func TestProjectRequestFailsClosed(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusFound, http.StatusOK} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			requests := 0
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if r.URL.Path != "/example/project/"+documentPath || r.Method != "GET" || r.Header.Get("Accept") != "application/json" {
					t.Errorf("wrong schema request")
				}
				w.Header().Set("Location", "/unexpected")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(code)
				_, _ = fmt.Fprint(w, "private diagnostic")
			}))
			defer server.Close()
			reader, err := NewProjectSchema(&rest.Config{Host: server.URL + "/example/project/", Transport: server.Client().Transport})
			if err != nil {
				t.Fatal(err)
			}
			if reader.Qualify(context.Background(), "") == nil || requests != 0 {
				t.Fatal("unreviewed pin attempted")
			}
			err = reader.Qualify(context.Background(), ReviewedProjectSchema)
			if err == nil || strings.Contains(err.Error(), "private") || requests != 1 {
				t.Fatalf("unexpected result: %d %v", requests, err)
			}
		})
	}
}
