package fleet

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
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
	for _, test := range []struct{ old, new, reason string }{
		{`"3.0.0"`, `"other"`, "unsupported document version"},
		{`"openapi":`, `"openapi":"other","openapi":`, "invalid JSON document"},
		{`/devices/{name}`, `/other/{name}`, "missing GET route"},
		{`"get":{`, `"get":{"unrelated":{},"removed":true,`, ""},
		{`"$ref":`, `"removed":`, "response reference mismatch"},
		{`"x-kubernetes-group-version-kind":[`, `"removed":[`, "component GVK mismatch"},
		{`"x-kubernetes-group-version-kind":{`, `"removed":{`, "route GVK mismatch"},
	} {
		mutated := strings.Replace(string(data), test.old, test.new, 1)
		err := qualifyDocument([]byte(mutated), pin)
		if mutated == string(data) || (test.reason == "" && err != nil) || (test.reason != "" && (err == nil || err.Error() != diagnostic+test.reason)) {
			t.Errorf("unexpected qualification result for %q: %v", test.reason, err)
		}
	}
}

func TestMismatchReasonsNeverQualify(t *testing.T) {
	components := map[string]any{"example": 1}
	data, err := json.Marshal(components)
	if err != nil {
		t.Fatal(err)
	}
	pin := fmt.Sprintf("%x", sha256.Sum256(data))
	for _, test := range []struct{ inventory, metadata, want string }{
		{"other", pin, "inventory pin mismatch"}, {pin, "other", "metadata pin mismatch"},
		{"other", "other", "inventory and metadata pin mismatch"}, {pin, pin, "combined pin mismatch"},
	} {
		if err := mismatchReason(components, components, test.inventory, test.metadata); err == nil || err.Error() != diagnostic+test.want {
			t.Errorf("unexpected reason: %v", err)
		}
	}
}

func TestProjectRequestFailsClosed(t *testing.T) {
	for code, want := range map[int]string{401: "project OpenAPI GET unauthenticated", 403: "project OpenAPI GET forbidden", 404: diagnostic + "HTTP status 404", 302: diagnostic + "HTTP status 302", 200: diagnostic + "invalid JSON document"} {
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
			if err == nil || err.Error() != want || requests != 1 {
				t.Fatalf("unexpected result: %d %v", requests, err)
			}
		})
	}
}

func TestProjectTransportAndBodyReasons(t *testing.T) {
	for _, test := range []struct{ name, media, body, reason string }{
		{"untrusted", "", "", "TLS certificate verification failed"},
		{"offline", "", "", "TLS/transport request failed"},
		{"media", "text/html", "private diagnostic", "unexpected media type"},
		{"size", "application/json", strings.Repeat("x", maxSchemaBytes+1), "document too large"},
		{"truncated", "application/json", "short", "response read failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", test.media)
				if test.name == "truncated" {
					w.Header().Set("Content-Length", "100")
				}
				_, _ = fmt.Fprint(w, test.body)
			}))
			defer server.Close()
			cfg := &rest.Config{Host: server.URL, Transport: server.Client().Transport}
			if test.name == "untrusted" {
				cfg.Transport = nil
			}
			if test.name == "offline" {
				server.Close()
			}
			reader, err := NewProjectSchema(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := reader.Qualify(context.Background(), ReviewedProjectSchema); err == nil || err.Error() != diagnostic+test.reason {
				t.Fatalf("unexpected reason: %v", err)
			}
		})
	}
}

// acceptedPins is every reviewed pin as a literal, so a changed constant fails
// here as a removed one does. A deployment names its pin in its own
// configuration, which this repository cannot see, and writes nothing once the
// pin is gone. Remove a line only after every deployment has moved off it.
var acceptedPins = []string{
	"ca117940bb164de35ba63a6717c12e9830f4eb13c969913732c7d3ed1537c392",
	"35f985b50498c1403d10af1b7d6b40d36d0f63188a1543d66a7711353b545da8",
	"f3d2bc440f3283934b3156fca20617886c23529271cd6dc3888a8d18ed5ba002",
	"e894c17b9ce65c87099661985fa277453432dad954f5070e7441f51aa81a38f8",
	"7516818ee8b018d263464559830a0090ce4f9687f4f866586549b9091470b4d8",
	"10fd4642a762ec047011ae209a5f8a2e71b17292c408fd5b82482a6dd5a4887e",
	"5141dc927f688b34a0d53a82c9905dec64a5fa2e1d7834d46c2e7d691ba3375a",
	"4fd2107d5fc2fe320795f5ee2d82645c62a9d585ddd9cdec4ec3d592385c8821",
	"867ff396f661654aa35800e3161a730c25de7bf8fa0052e8fbcdc1f27c14741f",
	"b7dcc6f1e0bb8688249459e5efc1b29cc25428f25cddfba1297f1de907594d42",
	"d0868f9fc10e5cbb9c6062cf456b4bce4f187587a7448cc61cf6433609f3de0d",
	"040918a4c91a30da727e5ff3b92ed8ba75c5fb2f7a02a438ec371545cbbb4d13",
	"d4a0c28cd4d1ff3aad35cf2f1b8cf91a36edf9a564c0557a0e651acf3f001527",
	"1c7af6508021e69a9d341d49dd270982b587d9447a6023ec36887fd4bd42d625",
	"482fae4f349f9d95ef34b6705533bc71098ca0f0083827deb6ff349432d6a82e",
	"eff7134176ac884329445068c164f34c5f2a47285e078e232efcc774606ecd31",
	"e0bdd2aee751e88291ebeffb45b7e8b738328e6e095c6d9cd1749ebdb6a673c6",
}

func TestReviewedPinsStayAccepted(t *testing.T) {
	for _, pin := range acceptedPins {
		if _, ok := reviewedPins[pin]; !ok {
			t.Errorf("pin %s is no longer reviewed: a deployment that names it writes nothing. Keep it until every deployment has moved off it", pin)
		}
	}
	for _, pin := range slices.Sorted(maps.Keys(reviewedPins)) {
		if !slices.Contains(acceptedPins, pin) {
			t.Errorf("pin %s is reviewed but not in acceptedPins: add it, so that dropping it later fails", pin)
		}
	}
}
