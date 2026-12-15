package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"go.miloapis.com/netbox-provider/internal/fleet"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ClaimSchemaChecker reports whether Fleet serves the DeviceClaim shape this
// controller writes. fleet.ProjectSchema implements it.
type ClaimSchemaChecker interface {
	CheckClaimSchema(ctx context.Context) error
}

func (r *NetBoxSourceReconciler) checkClaimSchema(ctx context.Context) error {
	if r.ClaimSchema == nil {
		return errors.New("physical Fleet claim schema reader unavailable")
	}
	return r.ClaimSchema.CheckClaimSchema(ctx)
}

func (r *NetBoxSourceReconciler) checkPhysicalSchema(ctx context.Context) error {
	unqualified := errors.New("physical inventory schema is unavailable or unqualified for Fleet")
	switch r.PhysicalFleetSchemaMode {
	case fleet.ProjectOpenAPIV3:
		return r.ProjectSchema.Qualify(ctx, r.PhysicalFleetSchemaSHA256)
	case "", "CRD":
	default:
		return unqualified
	}
	schemas := map[string]any{}
	for _, plural := range []string{"devices", "cables", "powerfeeds"} {
		crd := &unstructured.Unstructured{}
		crd.SetGroupVersionKind(schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"})
		if err := r.Fleet.Get(ctx, client.ObjectKey{Name: plural + "." + fleet.Group}, crd); err != nil {
			return unqualified
		}
		versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
		for _, item := range versions {
			version, _ := item.(map[string]any)
			if version["name"] != fleet.Version || version["served"] != true {
				continue
			}
			spec, ok, _ := unstructured.NestedMap(version, "schema", "openAPIV3Schema", "properties", "spec")
			if !ok {
				return unqualified
			}
			schemas[plural] = spec
			props, _, _ := unstructured.NestedMap(spec, "properties")
			var fields []string
			switch plural {
			case "devices":
				list, _, _ := unstructured.NestedString(props, "components", "x-kubernetes-list-type")
				keys, _, _ := unstructured.NestedStringSlice(props, "components", "x-kubernetes-list-map-keys")
				if list != "map" || len(keys) != 1 || keys[0] != "id" {
					return unqualified
				}
				props, _, _ = unstructured.NestedMap(props, "components", "items", "properties")
				fields = []string{"label", "maximumDrawW", "allocatedDrawW", "feedLeg"}
			case "cables":
				fields = []string{"color", "length"}
			case "powerfeeds":
				fields = []string{"maxUtilizationPercent", "designation"}
			}
			for _, field := range fields {
				if props[field] == nil {
					return unqualified
				}
			}
		}
		if schemas[plural] == nil {
			return unqualified
		}
	}
	data, err := json.Marshal(schemas)
	if err != nil || fmt.Sprintf("%x", sha256.Sum256(data)) != r.PhysicalFleetSchemaSHA256 {
		return unqualified
	}
	return nil
}
