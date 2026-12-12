package fleet

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"time"

	"k8s.io/client-go/rest"
	strictjson "sigs.k8s.io/json"
)

const ProjectOpenAPIV3 = "ProjectOpenAPIV3"
const ReviewedProjectSchema = "ca117940bb164de35ba63a6717c12e9830f4eb13c969913732c7d3ed1537c392"
const UUIDCompletionProjectSchema = "35f985b50498c1403d10af1b7d6b40d36d0f63188a1543d66a7711353b545da8"
const CandidateProjectSchema = "f3d2bc440f3283934b3156fca20617886c23529271cd6dc3888a8d18ed5ba002"
const documentPath = "openapi/v3/apis/" + Group + "/" + Version
const maxSchemaBytes = 8 << 20

const diagnostic = "project OpenAPI: "

const reviewedInventory = "e86fc89967569bad74abe64e2495eded308c829b5de773a8f868d3d215432948"
const reviewedMetadata = "af3230fdcd460d542a2a300e92e8bc110de9c7fd9f43391445007c8f8f7eef2b"
const uuidCompletionInventory = "6a0ef525f16ec14a5c49082bd341ea830531654889e5560f3f1912edc3fe96b1"
const candidateInventory = "a8662cd1dbfff5200a56bb0e767dbba4abc4c281d3ad4ac9efa9c52434c87f83"
const candidateMetadata = "d4fd2de6016efb40df449cecf179650df36bcbe42e6f958c3d05e5ea981dedea"

type ProjectSchema struct {
	client   *http.Client
	endpoint string
}

func NewProjectSchema(config *rest.Config) (*ProjectSchema, error) {
	endpoint, err := url.Parse(config.Host)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || config.Insecure {
		return nil, errors.New(diagnostic + "invalid endpoint configuration")
	}
	transport, err := rest.TransportFor(config)
	if err != nil {
		return nil, errors.New(diagnostic + "TLS/transport configuration failed")
	}
	return &ProjectSchema{client: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, endpoint: endpoint.JoinPath(documentPath).String()}, nil
}

func (reader *ProjectSchema) Qualify(ctx context.Context, pin string) error {
	if reader == nil {
		return errors.New(diagnostic + "reader unavailable")
	}
	switch pin {
	case ReviewedProjectSchema, UUIDCompletionProjectSchema, CandidateProjectSchema:
	default:
		return errors.New(diagnostic + "unreviewed configured pin")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reader.endpoint, nil)
	if err != nil {
		return errors.New(diagnostic + "invalid request configuration")
	}
	req.Header.Set("Accept", "application/json")
	response, err := reader.client.Do(req)
	if err != nil {
		var certificate *tls.CertificateVerificationError
		if errors.As(err, &certificate) {
			return errors.New(diagnostic + "TLS certificate verification failed")
		}
		return errors.New(diagnostic + "TLS/transport request failed")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusForbidden {
		return errors.New("project OpenAPI GET forbidden")
	}
	if response.StatusCode == http.StatusUnauthorized {
		return errors.New("project OpenAPI GET unauthenticated")
	}
	if response.StatusCode != http.StatusOK {
		if response.StatusCode >= 100 && response.StatusCode <= 599 {
			return fmt.Errorf(diagnostic+"HTTP status %d", response.StatusCode)
		}
		return errors.New(diagnostic + "unexpected HTTP status")
	}
	media, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return errors.New(diagnostic + "unexpected media type")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxSchemaBytes+1))
	if err != nil {
		return errors.New(diagnostic + "response read failed")
	}
	if len(data) > maxSchemaBytes {
		return errors.New(diagnostic + "document too large")
	}
	return qualifyDocument(data, pin)
}

func objectAt(object map[string]any, path ...string) map[string]any {
	for _, key := range path {
		object, _ = object[key].(map[string]any)
	}
	return object
}

func qualifyDocument(data []byte, pin string) error {
	var document map[string]any
	problems, err := strictjson.UnmarshalStrict(data, &document)
	if err != nil || len(problems) != 0 {
		return errors.New(diagnostic + "invalid JSON document")
	}
	if document["openapi"] != "3.0.0" {
		return errors.New(diagnostic + "unsupported document version")
	}
	schemas := objectAt(document, "components", "schemas")
	selected := map[string]any{}
	inventory, metadata := map[string]any{}, map[string]any{}
	for _, resource := range [][2]string{{"Cable", "cables"}, {"Device", "devices"}, {"PowerFeed", "powerfeeds"}} {
		kind, plural := resource[0], resource[1]
		name := "com.datumapis.fleet." + Version + "." + kind
		route := objectAt(document, "paths", "/apis/"+Group+"/"+Version+"/namespaces/{namespace}/"+plural+"/{name}", "get")
		if route == nil {
			return errors.New(diagnostic + "missing GET route")
		}
		if !exactGVK(objectAt(route, "x-kubernetes-group-version-kind"), kind) {
			return errors.New(diagnostic + "route GVK mismatch")
		}
		response := objectAt(route, "responses", "200", "content", "application/json", "schema")
		if len(response) != 1 || response["$ref"] != "#/components/schemas/"+name {
			return errors.New(diagnostic + "response reference mismatch")
		}
		matches := 0
		for key, raw := range schemas {
			component, _ := raw.(map[string]any)
			gvks, _ := component["x-kubernetes-group-version-kind"].([]any)
			for _, rawGVK := range gvks {
				gvk, _ := rawGVK.(map[string]any)
				if exactGVK(gvk, kind) {
					if key != name || len(gvks) != 1 {
						return errors.New(diagnostic + "component GVK mismatch")
					}
					matches++
				}
			}
		}
		if matches != 1 {
			return errors.New(diagnostic + "component GVK mismatch")
		}
		selected[name] = schemas[name]
		inventory[name] = schemas[name]
	}
	for _, kind := range []string{"FieldsV1", "ManagedFieldsEntry", "ObjectMeta", "OwnerReference", "Time"} {
		name := "io.k8s.apimachinery.pkg.apis.meta.v1." + kind
		selected[name] = schemas[name]
		metadata[name] = schemas[name]
	}
	if !matchesSchemaPin(selected, pin) {
		switch pin {
		case CandidateProjectSchema:
			return mismatchReason(inventory, metadata, candidateInventory, candidateMetadata)
		case UUIDCompletionProjectSchema:
			return mismatchReason(inventory, metadata, uuidCompletionInventory, reviewedMetadata)
		default:
			return mismatchReason(inventory, metadata, reviewedInventory, reviewedMetadata)
		}
	}
	return nil
}

func matchesSchemaPin(components map[string]any, pin string) bool {
	canonical, err := json.Marshal(components)
	return err == nil && fmt.Sprintf("%x", sha256.Sum256(canonical)) == pin
}

func mismatchReason(inventory, metadata map[string]any, inventoryPin, metadataPin string) error {
	inventoryOK, metadataOK := matchesSchemaPin(inventory, inventoryPin), matchesSchemaPin(metadata, metadataPin)
	switch {
	case !inventoryOK && !metadataOK:
		return errors.New(diagnostic + "inventory and metadata pin mismatch")
	case !inventoryOK:
		return errors.New(diagnostic + "inventory pin mismatch")
	case !metadataOK:
		return errors.New(diagnostic + "metadata pin mismatch")
	default:
		return errors.New(diagnostic + "combined pin mismatch")
	}
}

func exactGVK(value map[string]any, kind string) bool {
	return value["group"] == Group && value["version"] == Version && value["kind"] == kind
}
