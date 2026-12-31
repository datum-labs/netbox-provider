// Command publish reproduces Fleet's published OpenAPI document for Device,
// Cable, PowerFeed and DeviceClaim from a reviewed inventory manifest, without
// a cluster.
// With -crds it instead builds from CustomResourceDefinitions a deployment
// rendered, and prints the digests Fleet will serve for them. With -served it
// prints the digests of a document a server returned. Both also say whether
// the DeviceClaim is the shape this controller writes.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"go.miloapis.com/netbox-provider/internal/fleet"
	extensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/controller/openapi/builder"
	kubeYaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/kube-openapi/pkg/spec3"
)

// manifests are the reviewed Fleet inventory manifests, by name, with their
// SHA-256. test/fleet/README.md records where each came from.
var manifests = map[string][2]string{
	"v0.0.4":            {"fleet-v0.0.4.yaml", "e513be4600bdb69bdbcd25ed46851e1822b10278dd3de63da3e79951c5695846"},
	"claim-model":       {"fleet-main-8ff96af1.yaml", "559bc0f7d5841f83f79fa7aedf28db68990f44170c6f62a1735128a743297414"},
	"inventory-size":    {"fleet-main-4ab56c78.yaml", "58e247d3f12b97fcdcd2f79463ce8fa8bb359ef8756fbbbae307ddb82e5bfd12"},
	"zero-u-side":       {"fleet-main-7ee66c1b.yaml", "bf0cd1b23a3ea8884f7ed785ee8e4fb9abc4b271be52ea90c223bf4c5828bfe0"},
	"raid-drive":        {"fleet-main-fa212a15.yaml", "77f485d4b29caeaef10b5048bde4493254d75dc0e62045e48de41524f3cb8404"},
	"external-workload": {"fleet-pr-954-35589b92.yaml", "d03794eed41639aaf4740420f94a9320b383a5f06fad30ee0940c4fb4609b04e"},
	"host-addresses":    {"fleet-main-014d231e.yaml", "a9124251bb3ccd6bdf0ae964308247daf6fcaa73e3c80f2c989d5e82e078d377"},
	"observed-spec":     {"fleet-main-888a5ee9.yaml", "a284fd8720f515e95f5fc278fb700581da9ff575ecb0d1e46a045f7b500535e7"},
}

const uuidCompletionPath = "device-uuid-completion.patch.json"
const uuidCompletionDigest = "225e66c230c7c875757892da4823b88d0d59f5078de2bba7c1a2a4814993844c"

func input(name, digest string) []byte {
	data, err := os.ReadFile(name)
	if err != nil {
		panic(err)
	}
	if fmt.Sprintf("%x", sha256.Sum256(data)) != digest {
		panic("fixture digest mismatch: " + name)
	}
	return data
}

func publishedSchema(release string, devicePatch jsonpatch.Patch) *spec3.OpenAPI {
	source, ok := manifests[release]
	if !ok {
		panic("unknown manifest: " + release)
	}
	return buildSchema(input(source[0], source[1]), devicePatch)
}

func buildSchema(manifest []byte, devicePatch jsonpatch.Patch) *spec3.OpenAPI {
	decoder := kubeYaml.NewYAMLOrJSONDecoder(bytes.NewReader(manifest), 4096)
	var documents []*spec3.OpenAPI
	for {
		var raw json.RawMessage
		err := decoder.Decode(&raw)
		if err == io.EOF {
			break
		}
		if err != nil {
			panic(err)
		}
		var crd extensions.CustomResourceDefinition
		if err := json.Unmarshal(raw, &crd); err != nil {
			panic(err)
		}
		if devicePatch != nil && crd.Name == "devices.fleet.datumapis.com" {
			patched, err := devicePatch.Apply(raw)
			if err != nil {
				panic(err)
			}
			crd = extensions.CustomResourceDefinition{}
			if err := json.Unmarshal(patched, &crd); err != nil {
				panic(err)
			}
		}
		switch crd.Name {
		case "devices.fleet.datumapis.com", "cables.fleet.datumapis.com", "powerfeeds.fleet.datumapis.com", "deviceclaims.fleet.datumapis.com":
		default:
			continue
		}
		extensions.SetObjectDefaults_CustomResourceDefinition(&crd)
		doc, err := builder.BuildOpenAPIV3(&crd, "v1alpha1", builder.Options{IncludeSelectableFields: true})
		if err != nil {
			panic(err)
		}
		documents = append(documents, doc)
	}
	if len(documents) != 4 {
		panic("expected four Fleet CRDs")
	}
	merged, err := builder.MergeSpecsV3(documents...)
	if err != nil {
		panic(err)
	}
	return merged
}

func uuidCompletionPatch() jsonpatch.Patch {
	patch, err := jsonpatch.DecodePatch(input(uuidCompletionPath, uuidCompletionDigest))
	if err != nil {
		panic(err)
	}
	return patch
}

func main() {
	release := flag.String("manifest", "v0.0.4", "the reviewed manifest to build from: v0.0.4, claim-model, inventory-size, zero-u-side, raid-drive, external-workload, host-addresses or observed-spec")
	uuidCompletion := flag.Bool("uuid-completion", false, "apply the Device UUID completion patch")
	digests := flag.Bool("digests", false, "print the document's combined, inventory and metadata digests instead of the document")
	crds := flag.String("crds", "", "print the digests of the document Fleet serves for this file of CustomResourceDefinitions, patches already applied")
	served := flag.String("served", "", "print the digests of this file, a document a server returned, and build nothing")
	flag.Parse()
	if *crds != "" && (*served != "" || *uuidCompletion) {
		panic("-crds takes neither -served nor -uuid-completion")
	}
	var data []byte
	if *served != "" {
		var err error
		if data, err = os.ReadFile(*served); err != nil {
			panic(err)
		}
	} else if *crds != "" {
		manifest, err := os.ReadFile(*crds)
		if err != nil {
			panic(err)
		}
		if data, err = json.Marshal(buildSchema(manifest, nil)); err != nil {
			panic(err)
		}
	} else {
		var patch jsonpatch.Patch
		if *uuidCompletion {
			patch = uuidCompletionPatch()
		}
		var err error
		if data, err = json.Marshal(publishedSchema(*release, patch)); err != nil {
			panic(err)
		}
		if !*digests {
			_, _ = os.Stdout.Write(append(data, '\n'))
			return
		}
	}
	combined, inventory, metadata, err := fleet.ProjectSchemaDigests(data)
	if err != nil {
		panic(err)
	}
	fmt.Printf("combined %s\ninventory %s\nmetadata %s\n", combined, inventory, metadata)
	claim := "qualified"
	if err := fleet.CheckClaimDocument(data); err != nil {
		claim = err.Error()
	}
	fmt.Printf("claim %s\n", claim)
}
