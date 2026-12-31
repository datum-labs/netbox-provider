package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"go.miloapis.com/netbox-provider/internal/fleet"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ClaimSchemaChecker reports whether Fleet serves the DeviceClaim shape this
// controller writes, and whether its Device has spec.addresses, from one read
// of the schema Fleet serves. fleet.ProjectSchema implements it.
type ClaimSchemaChecker interface {
	CheckWriteSchema(ctx context.Context) (bool, error)
}

// checkClaimSchema returns nil when Fleet serves the DeviceClaim this release
// writes, and whether Fleet serves Device.spec.addresses. Addresses are
// planned only when it does; see plan.Input.DeviceAddresses.
func (r *NetBoxSourceReconciler) checkClaimSchema(ctx context.Context) (bool, error) {
	return checkWriteSchema(ctx, r.ClaimSchema)
}

// checkWriteSchema is the one read of the served schema that every plan of a
// Create source uses: the reconcile, the shared write and the shared
// observation, so each plans addresses exactly when Fleet serves them.
func checkWriteSchema(ctx context.Context, schema ClaimSchemaChecker) (bool, error) {
	if schema == nil {
		return false, errors.New("physical Fleet claim schema reader unavailable")
	}
	return schema.CheckWriteSchema(ctx)
}

// holdForClaimSchema records that a source writes nothing because Fleet does
// not serve the DeviceClaim this release writes. The ordinary and shared
// paths report it alike.
func holdForClaimSchema(set func(kind string, state metav1.ConditionStatus, reason, message string), err error) {
	message := "no Fleet writes until Fleet serves the DeviceClaim this release writes: " + err.Error()
	set(ConditionApplied, metav1.ConditionUnknown, ReasonClaimSchemaUnqualified, message)
	set(ConditionCableReferencesDelivered, metav1.ConditionUnknown, ReasonNotAttempted, message)
	set(ConditionReady, metav1.ConditionFalse, ReasonClaimSchemaUnqualified, message)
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
