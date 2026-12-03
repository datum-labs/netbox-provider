package netbox

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPhysicalEndpointBackReference(t *testing.T) {
	for _, test := range []struct {
		back  string
		valid bool
	}{
		{`{"id":1,"url":"synthetic","label":""}`, true}, {`{"id":2}`, false}, {`null`, false}, {`{"id":1,"site":{}}`, false},
	} {
		raw := json.RawMessage(`[{"object_id":3,"object":{"id":3,"url":"synthetic","cable":` + test.back + `,"device":{"id":4,"description":"synthetic","site":{"id":5}}}}]`)
		got, err := physicalTerminations(raw, 1)
		if (err == nil) != test.valid {
			t.Fatalf("back %s: %v", test.back, err)
		}
		if test.valid && string(got) != `[{"object":{"device":{"id":4,"site":{"id":5}},"id":3},"object_id":3}]` {
			t.Fatalf("unexpected projection: %s", got)
		}
	}
}

func TestPhysicalSchemaFailureReturnsNoSnapshot(t *testing.T) {
	const body = `{"info":{"version":"4.4.0"},"components":{"schemas":{}}}`
	for _, test := range []struct {
		name   string
		status int
		pin    string
		want   error
	}{
		{"permission", 403, fmt.Sprintf("%x", sha256.Sum256([]byte(body))), ErrCredentialsRejected},
		{"unpinned", 200, fmt.Sprintf("%x", sha256.Sum256(nil)), errProfile},
		{"missing serializer", 200, fmt.Sprintf("%x", sha256.Sum256([]byte(body))), errProfile},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				if request.URL.Path != "/prefix/api/schema/" || request.URL.Query().Get("format") != "json" || request.Header.Get("Authorization") != "Bearer synthetic" {
					t.Error("unexpected schema request")
				}
				response.WriteHeader(test.status)
				_, _ = response.Write([]byte(body))
			}))
			defer server.Close()
			reader, err := New(Config{BaseURL: server.URL + "/prefix", Token: "synthetic", Scheme: "Bearer", HTTPClient: server.Client()})
			if err != nil {
				t.Fatal(err)
			}
			snapshot, err := reader.Snapshot(context.Background(), Scope{SiteIDs: []int64{1}, PhysicalProfile: true, SchemaSHA256: test.pin}, time.Time{})
			if snapshot != nil || !errors.Is(err, test.want) {
				t.Fatalf("partial snapshot or unexpected error: %v", err)
			}
		})
	}
}
