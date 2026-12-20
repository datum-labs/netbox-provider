// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"path/filepath"
	"slices"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	netboxv1alpha1 "go.miloapis.com/netbox-provider/api/v1alpha1"
	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/netbox"
	"go.miloapis.com/netbox-provider/internal/plan"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// legacyFleetCRD is the released Fleet manifest whose DeviceClaim still
// declares expectedIdentity and no deviceTypeRef.
var legacyFleetCRD = filepath.Join("..", "..", "test", "fleet", "openapi", "fleet-v0.0.4.yaml")

// startLegacyClaimEnvironment starts a disposable API server with the legacy
// Fleet CRDs. The returned function moves its DeviceClaim CRD to the vendored
// schema, as a Fleet upgrade does to claims already stored.
func startLegacyClaimEnvironment() func() {
	server := &envtest.Environment{UseExistingCluster: new(false), CRDDirectoryPaths: []string{legacyFleetCRD, filepath.Join("..", "..", "config", "base", "crd")}, ErrorIfCRDPathMissing: true}
	previousConfig, previousClient := cfg, k8sClient
	var err error
	cfg, err = server.Start()
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { cfg, k8sClient = previousConfig, previousClient; Expect(server.Stop()).To(Succeed()) })
	k8sClient, err = client.New(cfg, client.Options{Scheme: testScheme})
	Expect(err).NotTo(HaveOccurred())
	awaitServedClaims(MatchError(fleet.ErrClaimSchemaPredatesModel))
	return func() {
		options := envtest.CRDInstallOptions{Paths: []string{filepath.Join("..", "..", "test", "fleet", "crds", "fleet.datumapis.com.yaml")}, ErrorIfPathMissing: true}
		Expect(envtest.ReadCRDFiles(&options)).To(Succeed())
		var current *apiextensionsv1.CustomResourceDefinition
		for _, crd := range options.CRDs {
			if crd.Spec.Names.Kind == fleet.KindDeviceClaim {
				current = crd
			}
		}
		Expect(current).NotTo(BeNil())
		versions, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&current.Spec)
		Expect(err).NotTo(HaveOccurred())
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"})
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: current.Name}, live)).To(Succeed())
		Expect(unstructured.SetNestedField(live.Object, versions["versions"], "spec", "versions")).To(Succeed())
		Expect(k8sClient.Update(ctx, live)).To(Succeed())
		awaitServedClaims(Succeed())
	}
}

// writeLegacyRecords applies every record the plan creates as an earlier
// release did, before Fleet required a claim to name its DeviceType: claims
// carry expectedIdentity and no deviceTypeRef, and the Devices of the given
// sources were written before their type.
func writeLegacyRecords(p *plan.Plan, untyped ...string) {
	for _, kind := range fleet.WriteKinds {
		for _, c := range p.Candidates {
			if c.Kind != kind || c.Action != plan.ActionCreate {
				continue
			}
			obj := c.Object.DeepCopy()
			spec := obj.Object["spec"].(map[string]any)
			switch {
			case kind == fleet.KindDeviceClaim:
				expected := map[string]any{"manufacturer": "Example Vendor", "model": "Example legacy model"}
				if serial, ok := spec["expectedSerial"]; ok {
					expected["serial"] = serial
				}
				delete(spec, "deviceTypeRef")
				delete(spec, "expectedSerial")
				spec["expectedIdentity"] = expected
			case kind == fleet.KindDevice && slices.Contains(untyped, c.Source):
				delete(spec, "deviceTypeRef")
			}
			annotations := obj.GetAnnotations()
			annotations[plan.AnnotationAppliedDigest] = plan.AppliedDigest(obj)
			obj.SetAnnotations(annotations)
			Expect(k8sClient.Apply(ctx, client.ApplyConfigurationFromUnstructured(obj), client.FieldOwner(plan.FieldManager))).To(Succeed(), c.Key())
		}
	}
}

// expectClaimSchemaHold asserts the last reconcile wrote nothing and says why.
func expectClaimSchemaHold(h *harness, result ctrl.Result) {
	Expect(h.recorder.Applies()).To(BeEmpty())
	Expect(result.RequeueAfter).To(Equal(pollInterval))
	s := h.source()
	for _, kind := range []string{ConditionApplied, ConditionReady} {
		Expect(condition(s, kind).Reason).To(Equal(ReasonClaimSchemaUnqualified), kind)
		Expect(condition(s, kind).Message).To(ContainSubstring("physical Fleet claim schema predates deviceTypeRef; deploy Fleet with fleet#682 first"), kind)
	}
	Expect(condition(s, ConditionReady).Status).To(Equal(metav1.ConditionFalse))
}

func claims(h *harness) map[string]unstructured.Unstructured {
	out := map[string]unstructured.Unstructured{}
	for _, claim := range h.list(fleet.KindDeviceClaim) {
		out[claim.GetName()] = claim
	}
	return out
}

var _ = Describe("DeviceClaim hardware model", func() {
	typeName := func(id string) string {
		return testName(fleet.KindDeviceType, plan.SourceKey{Source: testSystem, Type: plan.TypeDeviceType, ID: id})
	}
	claimName := func(id string) string {
		return testName(fleet.KindDeviceClaim, plan.SourceKey{Source: testSystem, Type: plan.TypeDevice, ID: id})
	}

	It("names the DeviceType its Device names, and is applied after that DeviceType", func() {
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		applies := h.recorder.Applies()
		for _, tc := range []struct{ device, deviceType, serial string }{
			{"1000", "500", "SYNTH-CHASSIS-0001"}, {"1001", "500", ""}, {"1002", "500", ""}, {"1007", "503", "SYNTH-CHASSIS-0007"}, {"1008", "504", "SYNTH-CHASSIS-0008"},
		} {
			claim := claims(h)[claimName(tc.device)]
			ref, _, _ := unstructured.NestedString(claim.Object, "spec", "deviceTypeRef", "name")
			serial, _, _ := unstructured.NestedString(claim.Object, "spec", "expectedSerial")
			Expect(ref).To(Equal(typeName(tc.deviceType)), tc.device)
			Expect(serial).To(Equal(tc.serial), tc.device)
			Expect(claim.Object["spec"]).NotTo(HaveKey("expectedIdentity"))
			first := slices.Index(applies, fleet.KindDeviceType+"/"+typeName(tc.deviceType))
			Expect(first).To(BeNumerically(">=", 0))
			Expect(first).To(BeNumerically("<", slices.Index(applies, fleet.KindDeviceClaim+"/"+claimName(tc.device))), "the DeviceType is applied before its claim")
		}
	})

	It("writes nothing while Fleet serves a DeviceClaim that cannot name its DeviceType", func() {
		swap := startLegacyClaimEnvironment()
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		result, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		expectClaimSchemaHold(h, result)
		for _, kind := range fleet.WriteKinds {
			Expect(h.list(kind)).To(BeEmpty(), kind)
		}

		// Once Fleet serves the claim this release writes, the sync proceeds.
		swap()
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(condition(h.source(), ConditionApplied).Reason).To(Equal(ReasonApplied))
		Expect(claims(h)).To(HaveLen(5))
	})

	It("repairs, in place, claims and Devices written before Fleet required a claim to name its DeviceType", func() {
		swap := startLegacyClaimEnvironment()
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		// What an earlier release of this controller applied: claims with
		// expectedIdentity, and a Device written before its type.
		writeLegacyRecords(fixturePlan(h), "dcim/devices/1000")
		before := claims(h)
		Expect(before).To(HaveLen(5))

		// Until Fleet is upgraded, the source holds and the claims stay as
		// they are.
		result, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		expectClaimSchemaHold(h, result)
		for name, claim := range claims(h) {
			stored := before[name]
			Expect(claim.GetResourceVersion()).To(Equal(stored.GetResourceVersion()), name)
		}

		// Fleet is upgraded: the stored claims lose expectedIdentity, which the
		// schema no longer declares, and carry no deviceTypeRef.
		swap()
		Eventually(func() []string {
			var stale []string
			for name, claim := range claims(h) {
				if _, ok := claim.Object["spec"].(map[string]any)["expectedIdentity"]; ok {
					stale = append(stale, name)
				}
			}
			return stale
		}).Should(BeEmpty())

		writes := len(h.recorder.Applies())
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		s := h.source()
		Expect(condition(s, ConditionApplied).Reason).To(Equal(ReasonApplied), "%+v", s.Status.Records)
		for _, id := range []string{"1000", "1001", "1002", "1007", "1008"} {
			Expect(recordFor(s, "dcim/devices/"+id, fleet.KindDeviceClaim).State).To(Equal(netboxv1alpha1.RecordStateUpdated), id)
		}
		Expect(recordFor(s, "dcim/devices/1000", fleet.KindDevice).State).To(Equal(netboxv1alpha1.RecordStateUpdated))
		after := claims(h)
		for name, claim := range after {
			stored := before[name]
			Expect(claim.GetUID()).To(Equal(stored.GetUID()), "updated in place, never recreated")
			ref, _, _ := unstructured.NestedString(claim.Object, "spec", "deviceTypeRef", "name")
			Expect(ref).NotTo(BeEmpty(), name)
			Expect(claim.Object["spec"]).NotTo(HaveKey("expectedIdentity"))
			Expect(ownedFields(&claim, plan.FieldManager)["spec"]).To(ContainElement("deviceTypeRef"), name)
			Expect(ownedFields(&claim, plan.FieldManager)["spec"]).NotTo(ContainElement("expectedIdentity"), name)
		}
		ref, _, _ := unstructured.NestedString(after[claimName("1000")].Object, "spec", "deviceTypeRef", "name")
		Expect(ref).To(Equal(typeName("500")))
		serial, _, _ := unstructured.NestedString(after[claimName("1000")].Object, "spec", "expectedSerial")
		Expect(serial).To(Equal("SYNTH-CHASSIS-0001"))
		for _, device := range h.list(fleet.KindDevice) {
			if device.GetLabels()[plan.LabelID] == "1000" {
				ref, _, _ := unstructured.NestedString(device.Object, "spec", "deviceTypeRef", "name")
				Expect(ref).To(Equal(typeName("500")))
			}
		}
		Expect(len(h.recorder.Applies())).To(BeNumerically(">", writes))

		// The next sync finds nothing to repair.
		writes = len(h.recorder.Applies())
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()[writes:]).To(BeEmpty())
	})

	It("holds the shared pinned-site source while Fleet serves a DeviceClaim that cannot name its DeviceType, then repairs its claims in place", func() {
		swap := startLegacyClaimEnvironment()
		h := pinnedSitesHarness(1, 2)
		source := h.source()
		var mapping netboxv1alpha1.NetBoxMapping
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(source), &mapping)).To(Succeed())
		reader, err := netbox.New(netbox.Config{BaseURL: h.server.RootURL(), Token: testToken, Scheme: "Bearer", HTTPClient: h.server.Client()})
		Expect(err).NotTo(HaveOccurred())
		snapshot, err := reader.Snapshot(ctx, netbox.Scope{SiteIDs: source.Spec.Scope.SiteIDs}, testNow)
		Expect(err).NotTo(HaveOccurred())
		existing, err := h.r.observeFleet(ctx, h.namespace)
		Expect(err).NotTo(HaveOccurred())
		seed := plan.Build(plan.Input{System: testSystem, Namespace: h.namespace, Snapshot: snapshot, Mapping: mapping.Spec, Existing: existing, Reserved: seeded(testSystem)})
		writeLegacyRecords(seed)
		before := claims(h)
		// Site 2's device is placed in the site; site 1's needs a rack.
		Expect(before).To(HaveLen(1))
		pins, mappingRV := pinSites(h)
		h.r.SharedWrite = &SharedWrite{ObservePins: pins, Generation: h.source().Generation, MappingRV: mappingRV}

		// The shared source holds, and nothing in Fleet changes.
		versions := fleetVersions(h)
		result, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		expectClaimSchemaHold(h, result)
		Expect(fleetVersions(h)).To(Equal(versions))

		// Fleet is upgraded: one sync adds each claim's reference in place,
		// and the next writes nothing.
		swap()
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(condition(h.source(), ConditionApplied).Reason).To(Equal(ReasonApplied), "%+v", h.source().Status.Records)
		after := claims(h)
		Expect(after).To(HaveLen(len(before)))
		for name, claim := range after {
			stored := before[name]
			Expect(claim.GetUID()).To(Equal(stored.GetUID()), "updated in place, never recreated")
			ref, _, _ := unstructured.NestedString(claim.Object, "spec", "deviceTypeRef", "name")
			Expect(ref).To(Equal(typeName("500")), name)
		}
		Expect(h.recorder.Applies()).NotTo(BeEmpty())
		// A second pass may add physical leaves the ordinary seed lacked; the
		// one after it finds nothing to write.
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		writes := len(h.recorder.Applies())
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()[writes:]).To(BeEmpty())
	})

	It("keeps a class another writer set on a DeviceType it writes", func() {
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		staff := fleetObject(fleet.KindDeviceType, h.namespace, typeName("500"), map[string]any{"class": "server"})
		Expect(k8sClient.Apply(ctx, client.ApplyConfigurationFromUnstructured(staff), client.FieldOwner("example-staff-portal"))).To(Succeed())
		class := func() string {
			obj := &unstructured.Unstructured{}
			obj.SetGroupVersionKind(fleet.GVK(fleet.KindDeviceType))
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: h.namespace, Name: typeName("500")}, obj)).To(Succeed())
			Expect(ownedFields(obj, plan.FieldManager)["spec"]).NotTo(ContainElement("class"))
			value, _, _ := unstructured.NestedString(obj.Object, "spec", "class")
			return value
		}

		// A class is not drift: nothing is written.
		writes := len(h.recorder.Applies())
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()[writes:]).To(BeEmpty())
		Expect(class()).To(Equal("server"))

		// An update of the DeviceType's own fields leaves the class alone.
		h.server.Set(netbox.CollectionDeviceTypes, 500, "is_full_depth", false)
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(recordFor(h.source(), "dcim/device-types/500", fleet.KindDeviceType).State).To(Equal(netboxv1alpha1.RecordStateUpdated))
		Expect(class()).To(Equal("server"))
	})
})
