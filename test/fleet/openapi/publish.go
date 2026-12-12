// Command publish reproduces the three Fleet OpenAPI documents without a cluster.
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
	extensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/controller/openapi/builder"
	kubeYaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/kube-openapi/pkg/spec3"
)

const manifestPath = "../crds/fleet.datumapis.com.yaml"
const manifestDigest = "e513be4600bdb69bdbcd25ed46851e1822b10278dd3de63da3e79951c5695846"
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

func publishedSchema(devicePatch jsonpatch.Patch) *spec3.OpenAPI {
	manifest := input(manifestPath, manifestDigest)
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
		case "devices.fleet.datumapis.com", "cables.fleet.datumapis.com", "powerfeeds.fleet.datumapis.com":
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
	if len(documents) != 3 {
		panic("expected three Fleet CRDs")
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
	uuidCompletion := flag.Bool("uuid-completion", false, "apply the Device UUID completion patch")
	flag.Parse()
	var patch jsonpatch.Patch
	if *uuidCompletion {
		patch = uuidCompletionPatch()
	}
	if err := json.NewEncoder(os.Stdout).Encode(publishedSchema(patch)); err != nil {
		panic(err)
	}
}
