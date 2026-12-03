package fleet

import (
	"context"
	"crypto/sha256"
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
const ReviewedProjectSchema = "f3d2bc440f3283934b3156fca20617886c23529271cd6dc3888a8d18ed5ba002"
const documentPath = "openapi/v3/apis/" + Group + "/" + Version
const maxSchemaBytes = 8 << 20

var errUnqualified = errors.New("project OpenAPI schema unavailable or unqualified for Fleet")

type ProjectSchema struct {
	client   *http.Client
	endpoint string
}

func NewProjectSchema(config *rest.Config) (*ProjectSchema, error) {
	endpoint, err := url.Parse(config.Host)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || config.Insecure {
		return nil, errUnqualified
	}
	transport, err := rest.TransportFor(config)
	if err != nil {
		return nil, errUnqualified
	}
	return &ProjectSchema{client: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, endpoint: endpoint.JoinPath(documentPath).String()}, nil
}

func (reader *ProjectSchema) Qualify(ctx context.Context, pin string) error {
	if reader == nil || pin != ReviewedProjectSchema {
		return errUnqualified
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reader.endpoint, nil)
	if err != nil {
		return errUnqualified
	}
	req.Header.Set("Accept", "application/json")
	response, err := reader.client.Do(req)
	if err != nil {
		return errUnqualified
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusForbidden {
		return errors.New("project OpenAPI GET forbidden")
	}
	if response.StatusCode == http.StatusUnauthorized {
		return errors.New("project OpenAPI GET unauthenticated")
	}
	media, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if response.StatusCode != http.StatusOK || err != nil || media != "application/json" {
		return errUnqualified
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxSchemaBytes+1))
	if err != nil || len(data) > maxSchemaBytes {
		return errUnqualified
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
	if err != nil || len(problems) != 0 || document["openapi"] != "3.0.0" {
		return errUnqualified
	}
	schemas := objectAt(document, "components", "schemas")
	selected := map[string]any{}
	for kind, plural := range map[string]string{"Cable": "cables", "Device": "devices", "PowerFeed": "powerfeeds"} {
		name := "com.datumapis.fleet." + Version + "." + kind
		route := objectAt(document, "paths", "/apis/"+Group+"/"+Version+"/namespaces/{namespace}/"+plural+"/{name}", "get")
		if !exactGVK(objectAt(route, "x-kubernetes-group-version-kind"), kind) {
			return errUnqualified
		}
		response := objectAt(route, "responses", "200", "content", "application/json", "schema")
		if len(response) != 1 || response["$ref"] != "#/components/schemas/"+name {
			return errUnqualified
		}
		matches := 0
		for key, raw := range schemas {
			component, _ := raw.(map[string]any)
			gvks, _ := component["x-kubernetes-group-version-kind"].([]any)
			for _, rawGVK := range gvks {
				gvk, _ := rawGVK.(map[string]any)
				if exactGVK(gvk, kind) {
					if key != name || len(gvks) != 1 {
						return errUnqualified
					}
					matches++
				}
			}
		}
		if matches != 1 {
			return errUnqualified
		}
		selected[name] = schemas[name]
	}
	for _, kind := range []string{"FieldsV1", "ManagedFieldsEntry", "ObjectMeta", "OwnerReference", "Time"} {
		name := "io.k8s.apimachinery.pkg.apis.meta.v1." + kind
		selected[name] = schemas[name]
	}
	canonical, err := json.Marshal(selected)
	if err != nil || fmt.Sprintf("%x", sha256.Sum256(canonical)) != pin {
		return errUnqualified
	}
	return nil
}

func exactGVK(value map[string]any, kind string) bool {
	return value["group"] == Group && value["version"] == Version && value["kind"] == kind
}
