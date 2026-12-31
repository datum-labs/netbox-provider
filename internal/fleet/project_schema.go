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
	// ClaimModelProjectSchema is Fleet main at the merge of
	// datum-cloud/fleet#682, 8ff96af1: a DeviceClaim names its DeviceType, a
	// Device names its function, and Device status records drives that are
	// absent and the last BMC credential sent.
	ClaimModelProjectSchema = "e894c17b9ce65c87099661985fa277453432dad954f5070e7441f51aa81a38f8"
	// ClaimModelUUIDCompletionProjectSchema is ClaimModelProjectSchema with
	// the Device UUID completion patch.
	ClaimModelUUIDCompletionProjectSchema = "7516818ee8b018d263464559830a0090ce4f9687f4f866586549b9091470b4d8"
	// InventorySizeProjectSchema is Fleet main at 4ab56c78, after
	// datum-cloud/fleet#674: Device status also records a System's
	// processors and memory.
	InventorySizeProjectSchema = "10fd4642a762ec047011ae209a5f8a2e71b17292c408fd5b82482a6dd5a4887e"
	// InventorySizeUUIDCompletionProjectSchema is InventorySizeProjectSchema
	// with the Device UUID completion patch.
	InventorySizeUUIDCompletionProjectSchema = "5141dc927f688b34a0d53a82c9905dec64a5fa2e1d7834d46c2e7d691ba3375a"
	// ZeroUSideProjectSchema is Fleet main at 7ee66c1b, the merge of
	// datum-cloud/fleet#851: a Device's reported placement names the side of
	// the rack zero-U equipment hangs on, in place of a free-text mount.
	ZeroUSideProjectSchema = "4fd2107d5fc2fe320795f5ee2d82645c62a9d585ddd9cdec4ec3d592385c8821"
	// ZeroUSideUUIDCompletionProjectSchema is ZeroUSideProjectSchema with the
	// Device UUID completion patch.
	ZeroUSideUUIDCompletionProjectSchema = "867ff396f661654aa35800e3161a730c25de7bf8fa0052e8fbcdc1f27c14741f"
	// RAIDDriveProjectSchema is Fleet v0.1.9, main at fa212a15, the merge of
	// datum-cloud/fleet#884: a drive in a Device's reported storage can be
	// marked as hidden from the host behind a RAID controller.
	RAIDDriveProjectSchema = "b7dcc6f1e0bb8688249459e5efc1b29cc25428f25cddfba1297f1de907594d42"
	// RAIDDriveUUIDCompletionProjectSchema is RAIDDriveProjectSchema with the
	// Device UUID completion patch.
	RAIDDriveUUIDCompletionProjectSchema = "d0868f9fc10e5cbb9c6062cf456b4bce4f187587a7448cc61cf6433609f3de0d"
	// ExternalWorkloadProjectSchema is datum-cloud/fleet#954 at 35589b92,
	// before its merge: a Device can record a workload Fleet did not install,
	// which Fleet then protects.
	ExternalWorkloadProjectSchema = "040918a4c91a30da727e5ff3b92ed8ba75c5fb2f7a02a438ec371545cbbb4d13"
	// ExternalWorkloadUUIDCompletionProjectSchema is
	// ExternalWorkloadProjectSchema with the Device UUID completion patch.
	ExternalWorkloadUUIDCompletionProjectSchema = "d4a0c28cd4d1ff3aad35cf2f1b8cf91a36edf9a564c0557a0e651acf3f001527"
	// HostAddressesProjectSchema is Fleet main at 014d231e, the merge of
	// datum-cloud/fleet#1114: a Device's spec lists its host addresses, which
	// this controller writes, and its status records a power-only read.
	HostAddressesProjectSchema = "1c7af6508021e69a9d341d49dd270982b587d9447a6023ec36887fd4bd42d625"
	// HostAddressesUUIDCompletionProjectSchema is HostAddressesProjectSchema
	// with the Device UUID completion patch.
	HostAddressesUUIDCompletionProjectSchema = "482fae4f349f9d95ef34b6705533bc71098ca0f0083827deb6ff349432d6a82e"
	// ObservedSpecProjectSchema is Fleet main at 888a5ee9, the merge of
	// datum-cloud/fleet#1132: Device status also records the spec its
	// conditions were computed against, which this controller does not write.
	ObservedSpecProjectSchema = "eff7134176ac884329445068c164f34c5f2a47285e078e232efcc774606ecd31"
	// ObservedSpecUUIDCompletionProjectSchema is ObservedSpecProjectSchema
	// with the Device UUID completion patch.
	ObservedSpecUUIDCompletionProjectSchema = "e0bdd2aee751e88291ebeffb45b7e8b738328e6e095c6d9cd1749ebdb6a673c6"
)

const documentPath = "openapi/v3/apis/" + Group + "/" + Version
const maxSchemaBytes = 8 << 20

const diagnostic = "project OpenAPI: "

const kubernetesMetadata = "af3230fdcd460d542a2a300e92e8bc110de9c7fd9f43391445007c8f8f7eef2b"

// reviewedPins maps each reviewed combined pin to the digests of its
// inventory and metadata subsets, which only name what differs on a mismatch.
var reviewedPins = map[string][2]string{
	ReviewedProjectSchema:                       {"e86fc89967569bad74abe64e2495eded308c829b5de773a8f868d3d215432948", kubernetesMetadata},
	UUIDCompletionProjectSchema:                 {"6a0ef525f16ec14a5c49082bd341ea830531654889e5560f3f1912edc3fe96b1", kubernetesMetadata},
	CandidateProjectSchema:                      {"a8662cd1dbfff5200a56bb0e767dbba4abc4c281d3ad4ac9efa9c52434c87f83", "d4fd2de6016efb40df449cecf179650df36bcbe42e6f958c3d05e5ea981dedea"},
	ClaimModelProjectSchema:                     {"5c7928d5386db4fa0cf4d54053c0d98f2acc3102d07245fcd43bbc26320f57eb", kubernetesMetadata},
	ClaimModelUUIDCompletionProjectSchema:       {"2297e083cee0c6f8f34f848d84a5caf9f3e7bab6c480cbad75fc29eefcf39c5b", kubernetesMetadata},
	InventorySizeProjectSchema:                  {"044249b5fa263d5c77fbe2562543888ce19682cd536abd0b1472692dab70a67f", kubernetesMetadata},
	InventorySizeUUIDCompletionProjectSchema:    {"b7603e1c7573248eb92e540a8fe8556f49530172080619008c58062a7fb00d54", kubernetesMetadata},
	ZeroUSideProjectSchema:                      {"43d5d5926b0105d19ec0124049e8871659895f31ac727cceb9b2e6eb51f24d58", kubernetesMetadata},
	ZeroUSideUUIDCompletionProjectSchema:        {"ae7392afa0620947b1c047e7414d534a2a7d2b60d82aebfc52ff5218409884a6", kubernetesMetadata},
	RAIDDriveProjectSchema:                      {"a5caccc0a64a2483d1ea7e6d09442317b271091c64aa760453b451c73a36da90", kubernetesMetadata},
	RAIDDriveUUIDCompletionProjectSchema:        {"50d5e79dcea4634fe2b3ef735ad42e9958a75d415225cac1162bbdd634a28171", kubernetesMetadata},
	ExternalWorkloadProjectSchema:               {"f2c95b78fe10665138540536fdeb4747c8fb72e041347fb59b6e712f918eba23", kubernetesMetadata},
	ExternalWorkloadUUIDCompletionProjectSchema: {"91e6573f442e88992010676d624849c406fd1e1de6115299ee8c816e927228fd", kubernetesMetadata},
	HostAddressesProjectSchema:                  {"858931e37fc0ad7591a0ff1b2a6645f7a8a6ad9cb91f058efe1c163a11d5281d", kubernetesMetadata},
	HostAddressesUUIDCompletionProjectSchema:    {"c0156051be66ebe811f27254f2c380b943ba3e24ca6003b6a2138abcff38e9dd", kubernetesMetadata},
	ObservedSpecProjectSchema:                   {"55f009e63e8b6b7c699f647cea4f0ada9823863a4c7c90a6b1f76376695ccbfa", kubernetesMetadata},
	ObservedSpecUUIDCompletionProjectSchema:     {"5a445d868b0b8ea792b76f2183a66954f9f755f7b8ff6dcf8f59758353085441", kubernetesMetadata},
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
	data, err := reader.document(ctx)
	if err != nil {
		return err
	}
	return qualifyDocument(data, pin)
}

// ErrClaimSchemaPredatesModel is returned when Fleet serves a DeviceClaim
// that does not name its DeviceType, as before datum-cloud/fleet#682. Every
// claim this controller writes would be refused there.
var ErrClaimSchemaPredatesModel = errors.New("physical Fleet claim schema predates deviceTypeRef; deploy Fleet with fleet#682 first")

// CheckClaimSchema reads the document Fleet serves and checks its DeviceClaim
// spec has deviceTypeRef and no expectedIdentity, the shape this controller
// writes. It is separate from Qualify: no pin covers DeviceClaim.
func (reader *ProjectSchema) CheckClaimSchema(ctx context.Context) error {
	if reader == nil {
		return errors.New(diagnostic + "reader unavailable")
	}
	data, err := reader.document(ctx)
	if err != nil {
		return err
	}
	return CheckClaimDocument(data)
}

// CheckClaimDocument is CheckClaimSchema for a document already read.
func CheckClaimDocument(data []byte) error {
	spec, err := servedSpec(data, KindDeviceClaim)
	if err != nil {
		return err
	}
	if spec["deviceTypeRef"] == nil || spec["expectedIdentity"] != nil {
		return ErrClaimSchemaPredatesModel
	}
	return nil
}

// CheckWriteSchema reads the document Fleet serves once. It checks the
// DeviceClaim as CheckClaimSchema does, and reports whether the Device spec
// has the addresses this controller writes, as DeviceAddressesInDocument
// does. The report holds whenever the document was read and its Device found,
// even when the claim check fails.
func (reader *ProjectSchema) CheckWriteSchema(ctx context.Context) (bool, error) {
	if reader == nil {
		return false, errors.New(diagnostic + "reader unavailable")
	}
	data, err := reader.document(ctx)
	if err != nil {
		return false, err
	}
	addresses, err := DeviceAddressesInDocument(data)
	if err != nil {
		return false, err
	}
	return addresses, CheckClaimDocument(data)
}

// DeviceAddressesInDocument reports whether the Device spec a served document
// describes has addresses, each with the address, family, interface and
// primary fields this controller writes. A Fleet without them refuses an
// apply that sets the field.
func DeviceAddressesInDocument(data []byte) (bool, error) {
	spec, err := servedSpec(data, KindDevice)
	if err != nil {
		return false, err
	}
	addresses := objectAt(spec, "addresses")
	if addresses == nil {
		return false, nil
	}
	item := objectAt(addresses, "items", "properties")
	for _, field := range []string{"address", "family", "interface", "primary"} {
		if item[field] == nil {
			return false, nil
		}
	}
	return addresses["type"] == "array", nil
}

// servedSpec returns the spec properties of the one component of a served
// document whose GVK is kind's.
func servedSpec(data []byte, kind string) (map[string]any, error) {
	var document map[string]any
	problems, err := strictjson.UnmarshalStrict(data, &document)
	if err != nil || len(problems) != 0 {
		return nil, errors.New(diagnostic + "invalid JSON document")
	}
	var spec map[string]any
	found := 0
	for _, raw := range objectAt(document, "components", "schemas") {
		component, _ := raw.(map[string]any)
		gvks, _ := component["x-kubernetes-group-version-kind"].([]any)
		for _, rawGVK := range gvks {
			if gvk, _ := rawGVK.(map[string]any); exactGVK(gvk, kind) {
				spec = objectAt(component, "properties", "spec", "properties")
				found++
			}
		}
	}
	if found != 1 || spec == nil {
		return nil, errors.New(diagnostic + kind + " schema not found")
	}
	return spec, nil
}

func (reader *ProjectSchema) document(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reader.endpoint, nil)
	if err != nil {
		return nil, errors.New(diagnostic + "invalid request configuration")
	}
	req.Header.Set("Accept", "application/json")
	response, err := reader.client.Do(req)
	if err != nil {
		var certificate *tls.CertificateVerificationError
		if errors.As(err, &certificate) {
			return nil, errors.New(diagnostic + "TLS certificate verification failed")
		}
		return nil, errors.New(diagnostic + "TLS/transport request failed")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusForbidden {
		return nil, errors.New("project OpenAPI GET forbidden")
	}
	if response.StatusCode == http.StatusUnauthorized {
		return nil, errors.New("project OpenAPI GET unauthenticated")
	}
	if response.StatusCode != http.StatusOK {
		if response.StatusCode >= 100 && response.StatusCode <= 599 {
			return nil, fmt.Errorf(diagnostic+"HTTP status %d", response.StatusCode)
		}
		return nil, errors.New(diagnostic + "unexpected HTTP status")
	}
	media, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return nil, errors.New(diagnostic + "unexpected media type")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxSchemaBytes+1))
	if err != nil {
		return nil, errors.New(diagnostic + "response read failed")
	}
	if len(data) > maxSchemaBytes {
		return nil, errors.New(diagnostic + "document too large")
	}
	return data, nil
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
