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

// Reviewed project OpenAPI pins. Each is the digest of the Device, Cable and
// PowerFeed components and their Kubernetes metadata components, as Fleet
// serves them for one reviewed set of inventory CRDs. test/fleet/README.md
// records the manifest each is reproduced from.
const (
	// ReviewedProjectSchema is Fleet v0.0.4, whose inventory CRDs are
	// unchanged through v0.0.16.
	ReviewedProjectSchema = "ca117940bb164de35ba63a6717c12e9830f4eb13c969913732c7d3ed1537c392"
	// UUIDCompletionProjectSchema is ReviewedProjectSchema with the reviewed
	// Device UUID completion patch.
	UUIDCompletionProjectSchema = "35f985b50498c1403d10af1b7d6b40d36d0f63188a1543d66a7711353b545da8"
	CandidateProjectSchema      = "f3d2bc440f3283934b3156fca20617886c23529271cd6dc3888a8d18ed5ba002"
	// ClaimModelProjectSchema is Fleet at datum-cloud/fleet#682's head
	// ac1ae7df, where a DeviceClaim names its DeviceType and a Device names
	// its function.
	ClaimModelProjectSchema = "a63bbcd925466429eee164e4a4a591ce9bab67669a46da4e2d5cd4fe933a27bb"
	// ClaimModelUUIDCompletionProjectSchema is ClaimModelProjectSchema with
	// the Device UUID completion patch.
	ClaimModelUUIDCompletionProjectSchema = "906ddde8d7664528531e2823e84dbf8263568f4659ee717814d313999babd02e"
	// CredentialProjectSchema is Fleet main at f8698013, which adds the last
	// BMC credential sent to Device status. A merge of #682 into that main
	// serves the same Device, Cable and PowerFeed components.
	CredentialProjectSchema = "e894c17b9ce65c87099661985fa277453432dad954f5070e7441f51aa81a38f8"
	// CredentialUUIDCompletionProjectSchema is CredentialProjectSchema with
	// the Device UUID completion patch.
	CredentialUUIDCompletionProjectSchema = "7516818ee8b018d263464559830a0090ce4f9687f4f866586549b9091470b4d8"
)

const documentPath = "openapi/v3/apis/" + Group + "/" + Version
const maxSchemaBytes = 8 << 20

const diagnostic = "project OpenAPI: "

const kubernetesMetadata = "af3230fdcd460d542a2a300e92e8bc110de9c7fd9f43391445007c8f8f7eef2b"

// reviewedPins maps each reviewed combined pin to the digests of its
// inventory and metadata subsets, which only name what differs on a mismatch.
var reviewedPins = map[string][2]string{
	ReviewedProjectSchema:                 {"e86fc89967569bad74abe64e2495eded308c829b5de773a8f868d3d215432948", kubernetesMetadata},
	UUIDCompletionProjectSchema:           {"6a0ef525f16ec14a5c49082bd341ea830531654889e5560f3f1912edc3fe96b1", kubernetesMetadata},
	CandidateProjectSchema:                {"a8662cd1dbfff5200a56bb0e767dbba4abc4c281d3ad4ac9efa9c52434c87f83", "d4fd2de6016efb40df449cecf179650df36bcbe42e6f958c3d05e5ea981dedea"},
	ClaimModelProjectSchema:               {"bd60485e4516841b5dd50c2d254cfd83c39274483aca17844a0efc7ed77191dd", kubernetesMetadata},
	ClaimModelUUIDCompletionProjectSchema: {"faf2d4aad3fa95f13a5c892904cf83f7ae0f546b1e29700e99ffbff3d4d714d8", kubernetesMetadata},
	CredentialProjectSchema:               {"5c7928d5386db4fa0cf4d54053c0d98f2acc3102d07245fcd43bbc26320f57eb", kubernetesMetadata},
	CredentialUUIDCompletionProjectSchema: {"2297e083cee0c6f8f34f848d84a5caf9f3e7bab6c480cbad75fc29eefcf39c5b", kubernetesMetadata},
}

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
	if _, ok := reviewedPins[pin]; !ok {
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

// ProjectSchemaDigests checks a served document as Qualify does and returns
// the digests of its combined, inventory and metadata components. It is for
// comparing a served document with a reviewed pin; an observed digest is never
// a pin by itself.
func ProjectSchemaDigests(data []byte) (combined, inventory, metadata string, err error) {
	selected, inventoryComponents, metadataComponents, err := projectComponents(data)
	if err != nil {
		return "", "", "", err
	}
	return schemaDigest(selected), schemaDigest(inventoryComponents), schemaDigest(metadataComponents), nil
}

func qualifyDocument(data []byte, pin string) error {
	selected, inventory, metadata, err := projectComponents(data)
	if err != nil {
		return err
	}
	if !matchesSchemaPin(selected, pin) {
		subsets, ok := reviewedPins[pin]
		if !ok {
			subsets = reviewedPins[ReviewedProjectSchema]
		}
		return mismatchReason(inventory, metadata, subsets[0], subsets[1])
	}
	return nil
}

func projectComponents(data []byte) (selected, inventory, metadata map[string]any, err error) {
	var document map[string]any
	problems, err := strictjson.UnmarshalStrict(data, &document)
	if err != nil || len(problems) != 0 {
		return nil, nil, nil, errors.New(diagnostic + "invalid JSON document")
	}
	if document["openapi"] != "3.0.0" {
		return nil, nil, nil, errors.New(diagnostic + "unsupported document version")
	}
	schemas := objectAt(document, "components", "schemas")
	selected, inventory, metadata = map[string]any{}, map[string]any{}, map[string]any{}
	for _, resource := range [][2]string{{"Cable", "cables"}, {"Device", "devices"}, {"PowerFeed", "powerfeeds"}} {
		kind, plural := resource[0], resource[1]
		name := "com.datumapis.fleet." + Version + "." + kind
		route := objectAt(document, "paths", "/apis/"+Group+"/"+Version+"/namespaces/{namespace}/"+plural+"/{name}", "get")
		if route == nil {
			return nil, nil, nil, errors.New(diagnostic + "missing GET route")
		}
		if !exactGVK(objectAt(route, "x-kubernetes-group-version-kind"), kind) {
			return nil, nil, nil, errors.New(diagnostic + "route GVK mismatch")
		}
		response := objectAt(route, "responses", "200", "content", "application/json", "schema")
		if len(response) != 1 || response["$ref"] != "#/components/schemas/"+name {
			return nil, nil, nil, errors.New(diagnostic + "response reference mismatch")
		}
		matches := 0
		for key, raw := range schemas {
			component, _ := raw.(map[string]any)
			gvks, _ := component["x-kubernetes-group-version-kind"].([]any)
			for _, rawGVK := range gvks {
				gvk, _ := rawGVK.(map[string]any)
				if exactGVK(gvk, kind) {
					if key != name || len(gvks) != 1 {
						return nil, nil, nil, errors.New(diagnostic + "component GVK mismatch")
					}
					matches++
				}
			}
		}
		if matches != 1 {
			return nil, nil, nil, errors.New(diagnostic + "component GVK mismatch")
		}
		selected[name] = schemas[name]
		inventory[name] = schemas[name]
	}
	for _, kind := range []string{"FieldsV1", "ManagedFieldsEntry", "ObjectMeta", "OwnerReference", "Time"} {
		name := "io.k8s.apimachinery.pkg.apis.meta.v1." + kind
		selected[name] = schemas[name]
		metadata[name] = schemas[name]
	}
	return selected, inventory, metadata, nil
}

func schemaDigest(components map[string]any) string {
	canonical, err := json.Marshal(components)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(canonical))
}

func matchesSchemaPin(components map[string]any, pin string) bool {
	digest := schemaDigest(components)
	return digest != "" && digest == pin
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
