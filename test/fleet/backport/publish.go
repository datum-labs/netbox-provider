// Command publish reproduces the three Fleet OpenAPI documents without a cluster.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"

	jsonpatch "github.com/evanphx/json-patch/v5"
	extensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/controller/openapi/builder"
	kubeYaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/kube-openapi/pkg/spec3"
	"sigs.k8s.io/yaml"
)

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

func publishedSchema() *spec3.OpenAPI {
	manifest := input("fleet.datumapis.com.yaml", "1773a866539ef2f024ba194c73efb5f1728e31b8ad4fe2ff99393c1fd4c32156")
	overlay := input("device-uuid-transition.patch.yaml", "6a6edbb624e83f1fd6f961d7071dbc579e8484efa9ab6ab06a365c3e952c7dd6")
	var config struct{ Patch string }
	if err := yaml.Unmarshal(overlay, &config); err != nil {
		panic(err)
	}
	patch, err := jsonpatch.DecodePatch([]byte(config.Patch))
	if err != nil {
		panic(err)
	}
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
		switch crd.Name {
		case "devices.fleet.datumapis.com":
			patched, err := patch.Apply(raw)
			if err != nil {
				panic(err)
			}
			if err := json.Unmarshal(patched, &crd); err != nil {
				panic(err)
			}
		case "cables.fleet.datumapis.com", "powerfeeds.fleet.datumapis.com":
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

func main() {
	if err := json.NewEncoder(os.Stdout).Encode(publishedSchema()); err != nil {
		panic(err)
	}
}
