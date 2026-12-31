package controller

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	api "go.miloapis.com/netbox-provider/api/v1alpha1"
	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/netbox"
	"go.miloapis.com/netbox-provider/internal/netbox/netboxtest"
	"go.miloapis.com/netbox-provider/internal/plan"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func startReviewedProjectionEnvironment() *envtest.Environment {
	candidate := filepath.Join("..", "..", "test", "fleet", "review-candidate", "fleet.datumapis.com.yaml")
	manifest, err := os.ReadFile(candidate)
	Expect(err).NotTo(HaveOccurred())
	Expect(fmt.Sprintf("%x", sha256.Sum256(manifest))).To(Equal("e38954265ea45d6ea1b7539fae68e4462c55663d1744fe7d8964708b43271f06"))
	server := &envtest.Environment{UseExistingCluster: new(false), CRDs: candidateWithReleasedClaims(candidate), CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "base", "crd")}, ErrorIfCRDPathMissing: true}
	previousConfig, previousClient := cfg, k8sClient
	cfg, err = server.Start()
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { cfg, k8sClient = previousConfig, previousClient; Expect(server.Stop()).To(Succeed()) })
	k8sClient, err = client.New(cfg, client.Options{Scheme: testScheme})
	Expect(err).NotTo(HaveOccurred())
	awaitServedClaims(Succeed())
	return server
}

// candidateWithReleasedClaims reads the candidate manifest and, in memory
// only, swaps its DeviceClaim CRD for the vendored fixture's. The candidate
// predates Fleet's change of DeviceClaim to name a DeviceType, which this
// controller now writes; the projection under review covers only Devices,
// Cables and PowerFeeds, and the candidate file stays verbatim.
func candidateWithReleasedClaims(candidate string) []*apiextensionsv1.CustomResourceDefinition {
	read := func(path string) []*apiextensionsv1.CustomResourceDefinition {
		options := envtest.CRDInstallOptions{Paths: []string{path}, ErrorIfPathMissing: true}
		Expect(envtest.ReadCRDFiles(&options)).To(Succeed())
		return options.CRDs
	}
	var claims *apiextensionsv1.CustomResourceDefinition
	for _, crd := range read(filepath.Join("..", "..", "test", "fleet", "crds", "fleet.datumapis.com.yaml")) {
		if crd.Spec.Names.Kind == fleet.KindDeviceClaim {
			claims = crd
		}
	}
	Expect(claims).NotTo(BeNil(), "the vendored CRDs include DeviceClaim")
	crds := read(candidate)
	swapped := false
	for i, crd := range crds {
		if crd.Spec.Names.Kind == fleet.KindDeviceClaim {
			crds[i], swapped = claims, true
		}
	}
	Expect(swapped).To(BeTrue(), "the candidate CRDs include DeviceClaim")
	return crds
}

func ownsPhysicalField(obj *unstructured.Unstructured, manager string, path ...string) bool {
	for _, entry := range obj.GetManagedFields() {
		if entry.Manager != manager || entry.Subresource != "" {
			continue
		}
		var fields map[string]any
		Expect(json.Unmarshal(entry.FieldsV1.GetRawBytes(), &fields)).To(Succeed())
		_, found, err := unstructured.NestedFieldNoCopy(fields, path...)
		Expect(err).NotTo(HaveOccurred())
		if found {
			return true
		}
	}
	return false
}

func syntheticProfile(h *harness) {
	schemas := map[string]any{}
	for name, keys := range map[string]string{"Device": "site location rack status", "Location": "site parent", "Rack": "site location", "Cable": "length length_unit color a_terminations b_terminations status", "FrontPort": "label device", "RearPort": "label device", "PowerPort": "device maximum_draw allocated_draw", "PowerOutlet": "device power_port feed_leg", "PowerFeed": "rack power_panel type phase max_utilization status", "PowerPanel": "site name location"} {
		props := map[string]any{}
		for _, key := range strings.Fields(keys) {
			props[key] = map[string]any{"type": "string"}
		}
		if name == "Cable" {
			props["length_unit"] = map[string]any{"properties": map[string]any{"value": map[string]any{"enum": []string{"m"}}}}
		}
		schemas[name] = map[string]any{"properties": props}
	}
	data, err := json.Marshal(map[string]any{"info": map[string]any{"version": "4.6.8-example (4.6)"}, "components": map[string]any{"schemas": schemas}})
	Expect(err).NotTo(HaveOccurred())
	h.server.SetSchema(data)
	h.r.PhysicalSchemaSHA256 = fmt.Sprintf("%x", sha256.Sum256(data))
	schemas = map[string]any{}
	for _, plural := range []string{"cables", "devices", "powerfeeds"} {
		crd := &unstructured.Unstructured{}
		crd.SetGroupVersionKind(schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"})
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: plural + "." + fleet.Group}, crd)).To(Succeed())
		versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
		for _, raw := range versions {
			version := raw.(map[string]any)
			if version["name"] == fleet.Version {
				spec, _, _ := unstructured.NestedMap(version, "schema", "openAPIV3Schema", "properties", "spec")
				schemas[plural] = spec
			}
		}
	}
	data, err = json.Marshal(schemas)
	Expect(err).NotTo(HaveOccurred())
	h.r.PhysicalFleetSchemaSHA256 = fmt.Sprintf("%x", sha256.Sum256(data))
	h.r.PhysicalSourceID = testSystem
	h.r.PhysicalSourceURL = h.server.RootURL()
	h.r.PhysicalTargetNamespace = h.namespace
	h.r.PhysicalSiteID = 1
}

// exampleSite returns the NetBox rows of a synthetic site and its one rack.
// Sites 1 and 2 and their racks 100 and 101 come from the fixture files; a
// later site's rack is 100 plus its ID.
func exampleSite(site int64) (map[string]any, map[string]any) {
	return map[string]any{"id": float64(site), "name": fmt.Sprintf("Example Site %d", site), "slug": fmt.Sprintf("example-site-%d", site)},
		map[string]any{"id": float64(100 + site), "name": fmt.Sprintf("Example Rack %02d", site), "site": map[string]any{"id": site}, "location": nil}
}

// fleetVersions returns the UID and resourceVersion of every record this
// controller can write in the target namespace, by kind and name.
func fleetVersions(h *harness) map[string]string {
	versions := map[string]string{}
	for _, kind := range fleet.WriteKinds {
		for _, obj := range h.list(kind) {
			versions[kind+"/"+obj.GetName()] = string(obj.GetUID()) + "@" + obj.GetResourceVersion()
		}
	}
	return versions
}

// ordinaryPinnedSitesFixture imports the given sites through ordinary Create,
// one rack and one device each, and returns pins for the same sites in the
// reverse order, since the pinned order need not be the scope's.
func ordinaryPinnedSitesFixture(sites ...int64) (*harness, ObservePins, string) {
	h := pinnedSitesHarness(sites...)
	_, err := h.reconcile()
	Expect(err).NotTo(HaveOccurred())
	Expect(h.list(fleet.KindRack)).To(HaveLen(len(sites)))
	Expect(h.list(fleet.KindDeviceType)).To(HaveLen(1))
	Expect(h.list(fleet.KindManufacturer)).To(HaveLen(1))
	pins, mappingRV := pinSites(h)
	return h, pins, mappingRV
}

// pinnedSitesHarness is a Create-mode source scoped to the given fixture
// sites, each with one active device of type 500, and a mapping for them.
// Nothing is reconciled.
func pinnedSitesHarness(sites ...int64) *harness {
	h := newHarness()
	data, err := netboxtest.LoadFixture()
	Expect(err).NotTo(HaveOccurred())
	for collection := range data {
		switch collection {
		case netbox.CollectionSites, netbox.CollectionRacks, netbox.CollectionDeviceTypes, netbox.CollectionManufacturers:
		default:
			data[collection] = []map[string]any{}
		}
	}
	data[netbox.CollectionRacks][0]["location"] = nil
	for _, site := range sites {
		if site > 2 {
			row, rack := exampleSite(site)
			data[netbox.CollectionSites] = append(data[netbox.CollectionSites], row)
			data[netbox.CollectionRacks] = append(data[netbox.CollectionRacks], rack)
		}
		data[netbox.CollectionDevices] = append(data[netbox.CollectionDevices], map[string]any{"id": float64(1000 + site), "name": fmt.Sprintf("example-device-%d", site), "site": map[string]any{"id": site}, "location": nil, "rack": nil, "device_type": map[string]any{"id": 500}, "status": map[string]any{"value": "active"}})
	}
	h.server = netboxtest.New(data)
	DeferCleanup(h.server.Close)
	h.r.HTTPClient = h.server.Client()
	h.withSourceAndToken(api.SourceModeCreate)
	source := h.source()
	source.Spec.Scope.SiteIDs = sites
	Expect(k8sClient.Update(ctx, source)).To(Succeed())
	var mapping api.NetBoxMapping
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(source), &mapping)).To(Succeed())
	for _, site := range source.Spec.Scope.SiteIDs {
		mapping.Spec.Facilities = append(mapping.Spec.Facilities, api.FacilityMapping{SourceType: api.PremisesSourceSite, SourceID: site, FacilityRef: api.LocalObjectReference{Name: testFacility}})
	}
	Expect(k8sClient.Update(ctx, &mapping)).To(Succeed())
	return h
}

// pinSites qualifies the harness's synthetic profile and returns the pins
// and mapping resourceVersion a shared write authority holds for its source.
func pinSites(h *harness) (ObservePins, string) {
	syntheticProfile(h)
	source := h.source()
	var mapping api.NetBoxMapping
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(source), &mapping)).To(Succeed())
	pinned := slices.Clone(source.Spec.Scope.SiteIDs)
	slices.Reverse(pinned)
	pins := ObservePins{Source: client.ObjectKeyFromObject(source), UID: string(source.UID), System: testSystem, URL: h.server.RootURL(), Target: h.namespace, Revision: mapping.Spec.Revision, Schema: h.r.PhysicalSchemaSHA256, Sites: pinned}
	return pins, mapping.ResourceVersion
}

var _ = Describe("qualified physical projection", func() {
	It("stops later shared updates when suspended between two candidates", func() {
		startReviewedProjectionEnvironment()
		h, pins, mappingRV := ordinaryPinnedSitesFixture(1, 2)
		h.r.SharedWrite = &SharedWrite{ObservePins: pins, Generation: h.source().Generation, MappingRV: mappingRV}
		for _, id := range []int{100, 101} {
			h.server.Set(netbox.CollectionRacks, id, "name", fmt.Sprintf("Example revised rack %d", id))
		}
		start := len(h.recorder.Applies())
		h.recorder.afterApply = func(kind, name string, response metav1.Object) error {
			if len(h.recorder.Applies()) == start+1 {
				source := h.source()
				source.Spec.Suspend = true
				Expect(k8sClient.Update(ctx, source)).To(Succeed())
			}
			return nil
		}
		_, err := h.reconcile()
		Expect(apierrors.IsConflict(err)).To(BeTrue(), "stale plan status must not overwrite the source edit")
		Expect(h.recorder.Applies()[start:]).To(HaveLen(1))
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(condition(h.source(), ConditionReady).Reason).To(Equal(ReasonSuspended))
		source := h.source()
		source.Spec.Suspend = false
		Expect(k8sClient.Update(ctx, source)).To(Succeed())
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(condition(h.source(), ConditionApplied).Message).To(ContainSubstring("authority does not match"))
		Expect(h.recorder.Applies()[start:]).To(HaveLen(1))
		h.r.SharedWrite.Generation = source.Generation
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(condition(h.source(), ConditionApplied).Reason).To(Equal(ReasonApplied))
		Expect(h.recorder.Applies()[start:]).To(HaveLen(2))
	})

	DescribeTable("recovers a raced shared create after suspension and restart", func(replaced bool) {
		startReviewedProjectionEnvironment()
		h, pins, mappingRV := ordinaryPinnedSitesFixture(1, 2)
		h.r.SharedWrite = &SharedWrite{ObservePins: pins, Generation: h.source().Generation, MappingRV: mappingRV}
		name := testName(fleet.KindRack, plan.SourceKey{Source: testSystem, Type: plan.TypeRack, ID: "102"})
		h.server.Add(netbox.CollectionRacks, map[string]any{"id": float64(102), "name": "Example new rack", "site": map[string]any{"id": 2}, "location": nil})
		operator := func() *unstructured.Unstructured {
			rack := fleetObject(fleet.KindRack, h.namespace, name, map[string]any{"displayName": "Example new rack", "facilityRef": map[string]any{"name": testFacility}})
			rack.SetLabels(map[string]string{"example.org/owner": "operator"})
			return rack
		}
		attempts := 0
		h.recorder.beforeApply = func(kind, target string) {
			Expect(target).To(Equal(name))
			attempts++
			if attempts == 1 {
				Expect(k8sClient.Create(ctx, operator(), client.FieldOwner("example-operator"))).To(Succeed())
			}
		}
		h.recorder.afterApply = func(kind, target string, response metav1.Object) error {
			source := h.source()
			source.Spec.Suspend = true
			Expect(k8sClient.Update(ctx, source)).To(Succeed())
			source.Status.Conditions = append(source.Status.Conditions, metav1.Condition{Type: "Concurrent", Status: metav1.ConditionTrue, Reason: "Retained", LastTransitionTime: metav1.Now(), Message: "keep"})
			Expect(k8sClient.Status().Update(ctx, source)).To(Succeed())
			return nil
		}
		h.recorder.applyError = func(kind, target string) error {
			if attempts == 2 {
				return apierrors.NewServiceUnavailable("synthetic release failure")
			}
			return nil
		}
		_, err := h.reconcile()
		Expect(apierrors.IsConflict(err)).To(BeTrue())
		Expect(attempts).To(Equal(2))
		rack := operator()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rack), rack)).To(Succeed())
		source := h.source()
		Expect(source.Status.PendingReleases).To(HaveLen(1))
		Expect(source.Status.PendingReleases[0].UID).To(Equal(string(rack.GetUID())))
		Expect(condition(source, "Concurrent").Message).To(Equal("keep"))
		h.recorder = &writeRecorder{}
		h.r = &NetBoxSourceReconciler{Client: k8sClient, APIReader: k8sClient, Fleet: recordingFleetClient(h.recorder), HTTPClient: h.server.Client(), SharedWrite: h.r.SharedWrite, ClaimSchema: h.r.ClaimSchema}
		syntheticProfile(h)
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()).To(BeEmpty())
		Expect(h.source().Status.PendingReleases).To(HaveLen(1))
		if replaced {
			Expect(k8sClient.Delete(ctx, rack)).To(Succeed())
			rack = operator()
			Expect(k8sClient.Create(ctx, rack, client.FieldOwner("example-operator"))).To(Succeed())
		}
		source = h.source()
		source.Spec.Suspend = false
		Expect(k8sClient.Update(ctx, source)).To(Succeed())
		h.r.SharedWrite.Generation = source.Generation
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.source().Status.PendingReleases).To(BeEmpty())
		Expect(condition(h.source(), ConditionApplied).Message).To(ContainSubstring("release-only"))
		if replaced {
			Expect(h.recorder.Applies()).To(BeEmpty())
		} else {
			Expect(h.recorder.Applies()).To(Equal([]string{fleet.KindRack + "/" + name}))
		}
		rack = operator()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rack), rack)).To(Succeed())
		Expect(rack.GetLabels()).To(Equal(map[string]string{"example.org/owner": "operator"}))
		Expect(plan.AppliedBy(rack, plan.FieldManager)).To(BeFalse())
		Expect(rack.Object["spec"]).To(Equal(operator().Object["spec"]))
	}, Entry("same UID", false), Entry("replacement UID", true))

	It("verifies a shared update, rejects a stale Fleet version and converges without replay", func() {
		startReviewedProjectionEnvironment()
		h, pins, mappingRV := ordinaryPinnedSitesFixture(1, 2)
		h.r.SharedWrite = &SharedWrite{ObservePins: pins, Generation: h.source().Generation, MappingRV: mappingRV}
		h.server.Set(netbox.CollectionRacks, 101, "name", "Example revised rack")
		h.recorder.beforeApply = func(kind, name string) {
			Expect(condition(h.source(), ConditionApplied).Message).To(ContainSubstring("shared authority sha256:"))
			obj := &unstructured.Unstructured{}
			obj.SetGroupVersionKind(fleet.GVK(kind))
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: h.namespace, Name: name}, obj)).To(Succeed())
			labels := obj.GetLabels()
			labels["example.org/race"] = "yes"
			obj.SetLabels(labels)
			Expect(k8sClient.Update(ctx, obj)).To(Succeed())
		}
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(condition(h.source(), ConditionApplied).Message).To(ContainSubstring("uncertain"))
		h.recorder.beforeApply = nil
		h.server.Add(netbox.CollectionRacks, map[string]any{"id": float64(102), "name": "Example new rack", "site": map[string]any{"id": 2}, "location": nil})
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(condition(h.source(), ConditionApplied).Reason).To(Equal(ReasonApplied))
		Expect(len(h.list(fleet.KindRack))).To(Equal(3), "%+v", h.source().Status.Records)
		writes := len(h.recorder.Applies())
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()).To(HaveLen(writes))
		h.r.SharedWrite.MappingRV = "stale"
		h.server.Set(netbox.CollectionRacks, 101, "name", "Example changed rack")
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(condition(h.source(), ConditionApplied).Message).To(ContainSubstring("requalify"))
		Expect(h.recorder.Applies()).To(HaveLen(writes))
		suspended := h.source()
		suspended.Spec.Suspend = true
		Expect(k8sClient.Update(ctx, suspended)).To(Succeed())
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(condition(h.source(), ConditionReady).Reason).To(Equal(ReasonSuspended))
		h.r.SharedWrite = nil
		h.r.PhysicalSourceID = ""
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()).To(HaveLen(writes))
	})
	It("plans only the claim of a planned device in the third pinned site, and its Device once it is installed with a serial", func() {
		startReviewedProjectionEnvironment()
		h, pins, mappingRV := ordinaryPinnedSitesFixture(1, 2, 3)
		h.r.SharedWrite = &SharedWrite{ObservePins: pins, Generation: h.source().Generation, MappingRV: mappingRV}
		h.server.Add(netbox.CollectionDevices, map[string]any{"id": float64(1008), "name": "example-planned-device", "site": map[string]any{"id": 3}, "location": nil, "rack": map[string]any{"id": 103}, "device_type": map[string]any{"id": 500}, "serial": "", "status": map[string]any{"value": "planned", "label": "Planned"}})
		key := plan.SourceKey{Source: testSystem, Type: plan.TypeDevice, ID: "1008"}
		get := func(kind string) (*unstructured.Unstructured, error) {
			obj := &unstructured.Unstructured{}
			obj.SetGroupVersionKind(fleet.GVK(kind))
			return obj, k8sClient.Get(ctx, client.ObjectKey{Namespace: h.namespace, Name: testName(kind, key)}, obj)
		}
		writes := len(h.recorder.Applies())
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		source := h.source()
		Expect(condition(source, ConditionApplied).Reason).To(Equal(ReasonApplied), "%+v", source.Status.Records)
		Expect(source.Status.Records).To(ContainElement(SatisfyAll(HaveField("Source", "dcim/devices/1008"), HaveField("Target", ""),
			HaveField("State", api.RecordStateExcluded), HaveField("Reason", plan.ReasonAwaitingIdentity))))
		// A create is two applies of one record: the create, then its confirmation.
		planned := fleet.KindDeviceClaim + "/" + testName(fleet.KindDeviceClaim, key)
		Expect(h.recorder.Applies()[writes:]).To(Equal([]string{planned, planned}), "a planned slot writes its claim and nothing else")
		claim, err := get(fleet.KindDeviceClaim)
		Expect(err).NotTo(HaveOccurred())
		_, err = get(fleet.KindDevice)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())

		h.server.Set(netbox.CollectionDevices, 1008, "status", map[string]any{"value": "active", "label": "Active"})
		h.server.Set(netbox.CollectionDevices, 1008, "serial", "SYNTH-CHASSIS-0008")
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		source = h.source()
		Expect(condition(source, ConditionApplied).Reason).To(Equal(ReasonApplied), "%+v", source.Status.Records)
		device, err := get(fleet.KindDevice)
		Expect(err).NotTo(HaveOccurred())
		serial, _, _ := unstructured.NestedString(device.Object, "spec", "identity", "serial")
		bound, _, _ := unstructured.NestedString(device.Object, "spec", "claimRef", "name")
		Expect(serial).To(Equal("SYNTH-CHASSIS-0008"))
		Expect(bound).To(Equal(claim.GetName()))
		after, err := get(fleet.KindDeviceClaim)
		Expect(err).NotTo(HaveOccurred())
		Expect(after.GetUID()).To(Equal(claim.GetUID()))
		expected, _, _ := unstructured.NestedString(after.Object, "spec", "expectedSerial")
		Expect(expected).To(Equal("SYNTH-CHASSIS-0008"))
		writes = len(h.recorder.Applies())
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()).To(HaveLen(writes))
	})
	It("observes three pinned sites of an ordinary Create source without marking another site's records missing", func() {
		h, pins, _ := ordinaryPinnedSitesFixture(1, 2, 3)
		before := h.source()
		writes := len(h.recorder.Applies())
		fleetBefore := fleetVersions(h)
		observe := func() (ObserveSummary, error) {
			return observeShared(ctx, k8sClient, h.r.Fleet, pins, h.server.Client(), h.r.ClaimSchema)
		}
		retained := func() []string {
			observation, err := readShared(ctx, k8sClient, h.r.Fleet, pins, h.server.Client(), nil, false)
			Expect(err).NotTo(HaveOccurred())
			var sources []string
			for _, record := range plan.Build(observation.input).Retained {
				sources = append(sources, record.Source)
			}
			return sources
		}
		result, err := observe()
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Retained).To(BeZero())
		Expect(result.Creates).To(BeZero())
		Expect(result.Updates).To(BeZero())
		Expect(result.Unchanged).To(Equal(len(fleetBefore)), "every record of all three sites is read")
		Expect(result.Unchanged).To(BeNumerically(">=", 5))
		h.server.Set(netbox.CollectionRacks, 101, "name", "Example revised rack")
		result, err = observe()
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Updates).To(Equal(1))
		Expect(result.Retained).To(BeZero())
		for _, rack := range h.list(fleet.KindRack) {
			Expect(rack.Object["spec"]).NotTo(HaveKeyWithValue("displayName", "Example revised rack"))
		}
		h.server.Remove(netbox.CollectionRacks, 103)
		result, err = observe()
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Retained).To(Equal(1))
		Expect(retained()).To(Equal([]string{plan.SourceKey{Source: testSystem, Type: plan.TypeRack, ID: "103"}.String()}), "only the record removed from the third site is retained")
		Expect(h.list(fleet.KindRack)).To(HaveLen(3))
		Expect(fleetVersions(h)).To(Equal(fleetBefore), "a record missing from one site deletes and changes nothing")
		// Rack 101 is in site 2; a second row with its ID in site 3 is one
		// local ID claimed by two partitions.
		h.server.Add(netbox.CollectionRacks, map[string]any{"id": 101, "site": map[string]any{"id": 3}, "location": nil})
		result, err = observe()
		Expect(err).To(MatchError("pinned-site source observation incomplete"))
		Expect(result).To(BeZero())
		pins.Sites = []int64{1, 1, 2}
		_, err = observe()
		Expect(err).To(MatchError("source unavailable or outside pinned scope"))
		Expect(h.source().ResourceVersion).To(Equal(before.ResourceVersion))
		Expect(h.recorder.Applies()).To(HaveLen(writes))
		Expect(fleetVersions(h)).To(Equal(fleetBefore))
	})
	It("holds a source whose pinned sites are not exactly its scope, and writes nothing", func() {
		h, pins, mappingRV := ordinaryPinnedSitesFixture(1, 2, 3)
		reviewed := slices.Clone(pins.Sites)
		_, err := observeShared(ctx, k8sClient, h.r.Fleet, pins, h.server.Client(), h.r.ClaimSchema)
		Expect(err).NotTo(HaveOccurred(), "the pins that match the scope are readable")
		// A row that would be an update if any of these pins were accepted.
		h.server.Set(netbox.CollectionRacks, 103, "name", "Example revised rack")
		writes := len(h.recorder.Applies())
		fleetBefore := fleetVersions(h)
		held := func(scope, pinned []int64, why string) {
			source := h.source()
			if !slices.Equal(source.Spec.Scope.SiteIDs, scope) {
				source.Spec.Scope.SiteIDs = scope
				Expect(k8sClient.Update(ctx, source)).To(Succeed())
			}
			pins.Sites = pinned
			_, err := observeShared(ctx, k8sClient, h.r.Fleet, pins, h.server.Client(), h.r.ClaimSchema)
			Expect(err).To(MatchError("source unavailable or outside pinned scope"), why)
			// Only the sites differ: the generation and mapping version are current.
			h.r.SharedWrite = &SharedWrite{ObservePins: pins, Generation: h.source().Generation, MappingRV: mappingRV}
			_, err = h.reconcile()
			Expect(err).NotTo(HaveOccurred(), why)
			applied := condition(h.source(), ConditionApplied)
			Expect(applied.Status).To(Equal(metav1.ConditionUnknown), why)
			Expect(applied.Message).To(Equal("shared write authority does not match source"), why)
			Expect(h.recorder.Applies()).To(HaveLen(writes), why)
			Expect(fleetVersions(h)).To(Equal(fleetBefore), why)
		}
		held([]int64{1, 2, 3}, []int64{1, 2}, "the scope has a site the pins lack")
		held([]int64{1, 2, 3}, []int64{1, 2, 2}, "a repeated pin is not the missing site")
		held([]int64{1, 2, 3}, []int64{1, 2, 4}, "a pinned site outside the scope")
		held([]int64{1, 2, 3}, []int64{1, 2, 0}, "a site ID that is not positive")
		held([]int64{1, 2, 3}, nil, "no pinned site")
		held([]int64{1, 2}, []int64{1, 2, 3}, "the pins have a site the scope lacks")
		held(nil, nil, "an unscoped source with no pinned site")
		held(nil, reviewed, "an unscoped source")

		source := h.source()
		source.Spec.Scope.SiteIDs = []int64{2, 3, 1}
		Expect(k8sClient.Update(ctx, source)).To(Succeed())
		pins.Sites = reviewed
		result, err := observeShared(ctx, k8sClient, h.r.Fleet, pins, h.server.Client(), h.r.ClaimSchema)
		Expect(err).NotTo(HaveOccurred(), "the same sites in another order match")
		Expect(result.Updates).To(Equal(1))
		Expect(h.recorder.Applies()).To(HaveLen(writes))
	})
	It("adds a third site to a converged source: holds every site until re-pinned, then creates only the new site's records and shares the catalog", func() {
		startReviewedProjectionEnvironment()
		h, pins, mappingRV := ordinaryPinnedSitesFixture(1, 2)
		h.r.SharedWrite = &SharedWrite{ObservePins: pins, Generation: h.source().Generation, MappingRV: mappingRV}
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		source := h.source()
		Expect(condition(source, ConditionApplied).Reason).To(Equal(ReasonApplied), "%+v", source.Status.Records)
		Expect(source.Status.Plan).NotTo(BeNil())
		planBefore := *source.Status.Plan
		Expect(planBefore.RetainedMissingSource).To(BeZero())
		fleetBefore := fleetVersions(h)
		writes := len(h.recorder.Applies())
		unchanged := func(why string) {
			Expect(h.recorder.Applies()).To(HaveLen(writes), why)
			Expect(fleetVersions(h)).To(Equal(fleetBefore), why)
			Expect(*h.source().Status.Plan).To(Equal(planBefore), why)
		}

		// The new site exists in NetBox before anything names it. Device
		// 1013 uses the type site 1 already uses; 1014 and 1015 share a type
		// no other site uses.
		row, rack := exampleSite(3)
		h.server.Add(netbox.CollectionSites, row)
		h.server.Add(netbox.CollectionRacks, rack)
		for id, deviceType := range map[int]int{1013: 500, 1014: 503, 1015: 503} {
			h.server.Add(netbox.CollectionDevices, map[string]any{"id": float64(id), "name": fmt.Sprintf("example-device-%d", id), "site": map[string]any{"id": 3}, "location": nil, "rack": map[string]any{"id": 103}, "device_type": map[string]any{"id": deviceType}, "serial": fmt.Sprintf("SYNTH-CHASSIS-%d", id), "status": map[string]any{"value": "active"}})
		}
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(condition(h.source(), ConditionApplied).Reason).To(Equal(ReasonApplied))
		unchanged("a site outside the scope is not read")

		// One mapping change: the facility entry, the per-device entries and
		// a new revision. The site joins the scope after it.
		var mapping api.NetBoxMapping
		Expect(k8sClient.Get(ctx, pins.Source, &mapping)).To(Succeed())
		mapping.Spec.Revision = "example-reviewed-2"
		mapping.Spec.Facilities = append(mapping.Spec.Facilities, api.FacilityMapping{SourceType: api.PremisesSourceSite, SourceID: 3, FacilityRef: api.LocalObjectReference{Name: testFacility}})
		for _, id := range []int64{1013, 1014, 1015} {
			mapping.Spec.Devices = append(mapping.Spec.Devices, api.DeviceMapping{ID: id, Classification: api.DeviceClassificationPhysical, SerialMeaning: api.SerialMeaningChassis, Placement: api.PlacementScopeRackMembership})
		}
		Expect(k8sClient.Update(ctx, &mapping)).To(Succeed())

		// A change in an existing site is held with the rest.
		h.server.Set(netbox.CollectionRacks, 100, "name", "Example revised rack")
		heldFor := func(message, why string) {
			_, err := h.reconcile()
			Expect(err).NotTo(HaveOccurred(), why)
			applied := condition(h.source(), ConditionApplied)
			Expect(applied.Status).To(Equal(metav1.ConditionUnknown), why)
			Expect(applied.Message).To(ContainSubstring(message), why)
			unchanged(why)
		}
		heldFor("mapping or credentials unqualified", "the mapping edit alone holds the source")
		source = h.source()
		source.Spec.Scope.SiteIDs = []int64{1, 2, 3}
		Expect(k8sClient.Update(ctx, source)).To(Succeed())
		source = h.source()
		heldFor("authority does not match", "the old pins no longer cover the scope")
		_, err = observeShared(ctx, k8sClient, h.r.Fleet, pins, h.server.Client(), h.r.ClaimSchema)
		Expect(err).To(MatchError("source unavailable or outside pinned scope"))
		h.r.SharedWrite.Sites = []int64{1, 2, 3}
		heldFor("authority does not match", "the sites alone are not the reviewed generation")
		h.r.SharedWrite.Generation = source.Generation
		heldFor("mapping or credentials unqualified", "the sites and generation alone are not the reviewed mapping revision")
		h.r.SharedWrite.Revision = mapping.Spec.Revision
		heldFor("requalify", "the reviewed mapping version is still the old one")
		h.server.Set(netbox.CollectionRacks, 100, "name", "Example Rack 01")

		// Observe with every site and the new revision, then re-pin.
		pins = h.r.SharedWrite.ObservePins
		name := func(sourceType, id, kind string) string {
			return kind + "/" + testName(kind, plan.SourceKey{Source: testSystem, Type: sourceType, ID: id})
		}
		created := []string{name(plan.TypeRack, "103", fleet.KindRack), name(plan.TypeDeviceType, "503", fleet.KindDeviceType)}
		for _, id := range []string{"1013", "1014", "1015"} {
			created = append(created, name(plan.TypeDevice, id, fleet.KindDeviceClaim), name(plan.TypeDevice, id, fleet.KindDevice))
		}
		summary, err := observeShared(ctx, k8sClient, h.r.Fleet, pins, h.server.Client(), h.r.ClaimSchema)
		Expect(err).NotTo(HaveOccurred())
		Expect(summary.Creates).To(Equal(len(created)))
		Expect(summary.Updates).To(BeZero())
		Expect(summary.Retained).To(BeZero())
		unchanged("Observe writes nothing")
		h.r.SharedWrite.MappingRV = mapping.ResourceVersion
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		source = h.source()
		Expect(condition(source, ConditionApplied).Reason).To(Equal(ReasonApplied), "%+v", source.Status.Records)
		// A create is two applies of one record: the create, then its confirmation.
		Expect(h.recorder.Applies()[writes:]).To(ConsistOf(slices.Concat(created, created)), "only the new site's records are written, each created once")
		Expect(source.Status.Plan.RetainedMissingSource).To(BeZero())
		after := fleetVersions(h)
		for key, version := range fleetBefore {
			Expect(after).To(HaveKeyWithValue(key, version), "a record of an existing site or of the shared catalog is untouched")
		}
		Expect(after).To(HaveLen(len(fleetBefore) + len(created)))
		Expect(h.list(fleet.KindManufacturer)).To(HaveLen(1), "the manufacturer the new site shares is not duplicated")
		Expect(h.list(fleet.KindDeviceType)).To(HaveLen(2), "the type site 1 uses is shared; the type only site 3 uses is created once")
		Expect(after).To(HaveKey(name(plan.TypeDeviceType, "500", fleet.KindDeviceType)))
		Expect(after).To(HaveKey(name(plan.TypeManufacturer, "50", fleet.KindManufacturer)))
		writes = len(h.recorder.Applies())
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(condition(h.source(), ConditionApplied).Reason).To(Equal(ReasonApplied))
		Expect(h.recorder.Applies()).To(HaveLen(writes), "the next reconcile writes nothing")
		Expect(fleetVersions(h)).To(Equal(after))
	})
	It("reads the addresses on the mapping's BMC interfaces for every pinned site", func() {
		h, pins, _ := ordinaryPinnedSitesFixture(1, 2, 3)
		// As NetBox does, return an interface for the site of its device.
		h.server.ScopeThroughDevices()
		for _, site := range []int{1, 2, 3} {
			h.server.Add(netbox.CollectionInterfaces, map[string]any{
				"id": 2090 + site, "device": map[string]any{"id": 1000 + site}, "name": "bmc0", "type": map[string]any{"value": "1000base-t"},
			})
			h.server.Add(netbox.CollectionIPAddresses, map[string]any{
				"id": 9100 + site, "address": fmt.Sprintf("192.0.2.%d/24", 50+site), "assigned_object_type": netbox.ObjectTypeInterface, "assigned_object_id": 2090 + site,
			})
		}
		addresses := func() []int64 {
			observation, err := readShared(ctx, k8sClient, h.r.Fleet, pins, h.server.Client(), nil, false)
			Expect(err).NotTo(HaveOccurred())
			var ids []int64
			for _, ip := range observation.input.Snapshot.IPAddresses {
				ids = append(ids, ip.ID)
			}
			return ids
		}
		Expect(addresses()).To(BeEmpty(), "no interface is named, so none of their addresses is read")

		var mapping api.NetBoxMapping
		Expect(k8sClient.Get(ctx, pins.Source, &mapping)).To(Succeed())
		mapping.Spec.BMC.InterfaceNames = []string{"bmc0"}
		Expect(k8sClient.Update(ctx, &mapping)).To(Succeed())
		Expect(addresses()).To(ConsistOf(int64(9101), int64(9102), int64(9103)))
	})

	It("uses the live reader, compares Observe and Create, preserves sibling ownership and converges", func() {
		server := startReviewedProjectionEnvironment()
		h := newHarness().withSourceAndToken(api.SourceModeCreate)
		src := h.source()
		src.Spec.Scope.SiteIDs = []int64{1}
		Expect(k8sClient.Update(ctx, src)).To(Succeed())
		fixture, err := netboxSnapshot(h)
		h.server.Set(netbox.CollectionLocations, 10, "parent", nil)
		Expect(err).NotTo(HaveOccurred())
		for _, row := range fixture.Cables {
			switch row.ID {
			case 5000, 5005, 5007, 5008:
				h.server.Set(netbox.CollectionCables, int(row.ID), "length", nil)
				h.server.Set(netbox.CollectionCables, int(row.ID), "length_unit", nil)
				h.server.Set(netbox.CollectionCables, int(row.ID), "color", nil)
			default:
				h.server.Remove(netbox.CollectionCables, int(row.ID))
			}
		}
		h.server.Set(netbox.CollectionCables, 5008, "a_terminations", []map[string]any{{"object_type": "dcim.interface", "object_id": 2020, "object": map[string]any{"id": 2020, "description": "synthetic", "cable": map[string]any{"id": 5008, "label": ""}}}, {"object_type": "dcim.interface", "object_id": 2003}})
		for _, id := range []int{1002, 1003, 1004, 1005} {
			h.server.Set(netbox.CollectionDevices, id, "status", map[string]any{"value": "active"})
		}
		h.server.Set(netbox.CollectionCables, 5000, "length", "1.500")
		h.server.Set(netbox.CollectionCables, 5000, "length_unit", map[string]any{"value": "m"})
		h.server.Set(netbox.CollectionCables, 5000, "color", "AABBCC")
		h.server.Remove(netbox.CollectionPowerFeeds, 6002)
		h.server.Set(netbox.CollectionPowerFeeds, 6001, "type", map[string]any{"value": "redundant"})
		h.server.Set(netbox.CollectionPowerFeeds, 6001, "max_utilization", 80)
		h.server.Set(netbox.CollectionPowerFeeds, 6000, "type", map[string]any{"value": "primary"})
		h.server.Set(netbox.CollectionPowerFeeds, 6000, "max_utilization", 80)
		for _, collection := range []string{netbox.CollectionFrontPorts, netbox.CollectionRearPorts, netbox.CollectionPowerPorts, netbox.CollectionPowerOutlets} {
			for _, row := range fixture.Components[collection] {
				switch collection {
				case netbox.CollectionPowerPorts:
					h.server.Set(collection, int(row.ID), "maximum_draw", 90)
					h.server.Set(collection, int(row.ID), "allocated_draw", 40)
				case netbox.CollectionPowerOutlets:
					h.server.Set(collection, int(row.ID), "feed_leg", map[string]any{"value": "B"})
				default:
					h.server.Set(collection, int(row.ID), "label", "Example jack")
				}
			}
		}
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		base := len(h.recorder.Applies())
		Expect(base).To(BeNumerically(">", 0))
		feed := h.list(fleet.KindPowerFeed)[0]
		externalPanel := map[string]any{"name": "example-declared-panel", "uid": "example-unverified-uid"}
		Expect(k8sClient.Apply(ctx, client.ApplyConfigurationFromUnstructured(fleetObject(fleet.KindPowerFeed, h.namespace, feed.GetName(), map[string]any{"panelRef": externalPanel})), client.FieldOwner("example-panel-writer"))).To(Succeed())
		h.server.Set(netbox.CollectionPowerFeeds, 6000, "name", "renamed feed")
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		feed = h.list(fleet.KindPowerFeed)[0]
		Expect(feed.Object["spec"]).To(HaveKeyWithValue("displayName", "renamed feed"))
		Expect(feed.Object["spec"]).To(HaveKeyWithValue("panelRef", externalPanel))
		Expect(ownsPhysicalField(&feed, "example-panel-writer", "f:spec", "f:panelRef", "f:uid")).To(BeTrue())
		Expect(ownsPhysicalField(&feed, plan.FieldManager, "f:spec", "f:panelRef")).To(BeFalse())
		base = len(h.recorder.Applies())
		var taggedDevice, taggedComponent string
		for _, device := range h.list(fleet.KindDevice) {
			rows, _, _ := unstructured.NestedSlice(device.Object, "spec", "components")
			for _, item := range rows {
				part := item.(map[string]any)
				if part["type"] != "PowerInlet" {
					continue
				}
				taggedDevice, taggedComponent = device.GetName(), part["id"].(string)
				tag := fleetObject(fleet.KindDevice, h.namespace, taggedDevice, map[string]any{"components": []any{map[string]any{"id": taggedComponent, "assetTag": "EXAMPLE-SIBLING"}}})
				Expect(k8sClient.Apply(ctx, client.ApplyConfigurationFromUnstructured(tag), client.FieldOwner("example-layout"))).To(Succeed())
				break
			}
			if taggedDevice != "" {
				break
			}
		}
		Expect(taggedDevice).NotTo(BeEmpty())
		syntheticProfile(h)
		Expect(h.r.checkPhysicalSchema(ctx)).To(Succeed())
		h.r.PhysicalFleetSchemaMode = fleet.ProjectOpenAPIV3
		h.r.PhysicalFleetSchemaSHA256 = fleet.CandidateProjectSchema
		identity, err := server.AddUser(envtest.User{Name: "example-importer"}, nil)
		Expect(err).NotTo(HaveOccurred())
		restricted, err := client.New(identity.Config(), client.Options{})
		Expect(err).NotTo(HaveOccurred())
		for _, plural := range []string{"devices", "cables", "powerfeeds"} {
			crd := &unstructured.Unstructured{}
			crd.SetGroupVersionKind(schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"})
			Expect(apierrors.IsForbidden(restricted.Get(ctx, client.ObjectKey{Name: plural + "." + fleet.Group}, crd))).To(BeTrue())
		}
		h.r.ProjectSchema, err = fleet.NewProjectSchema(identity.Config())
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() error { return h.r.checkPhysicalSchema(ctx) }, "15s", "250ms").Should(Succeed())
		src = h.source()
		src.Spec.Mode = api.SourceModeObserve
		Expect(k8sClient.Update(ctx, src)).To(Succeed())
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()).To(HaveLen(base))
		Expect(h.source().Status.Plan.Update).To(BeNumerically(">", 0), "%+v", h.source().Status.Records)
		src = h.source()
		src.Spec.Mode = api.SourceModeCreate
		Expect(k8sClient.Update(ctx, src)).To(Succeed())
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		cables := h.list(fleet.KindCable)
		Expect(cables).To(HaveLen(1))
		cable := cables[0]
		spec := cable.Object["spec"].(map[string]any)
		Expect(spec).To(HaveKeyWithValue("color", "aabbcc"))
		Expect(spec).To(HaveKeyWithValue("length", map[string]any{"value": "1.5", "unit": "m"}))
		feeds := h.list(fleet.KindPowerFeed)
		Expect(feeds).To(HaveLen(1))
		Expect(feeds[0].Object["spec"]).To(HaveKeyWithValue("designation", "Primary"))
		Expect(feeds[0].Object["spec"]).To(HaveKeyWithValue("panelRef", externalPanel))
		Expect(ownsPhysicalField(&feeds[0], "example-panel-writer", "f:spec", "f:panelRef", "f:uid")).To(BeTrue())
		Expect(ownsPhysicalField(&feeds[0], plan.FieldManager, "f:spec", "f:panelRef")).To(BeFalse())
		parts := []any{}
		for _, device := range h.list(fleet.KindDevice) {
			rows, _, _ := unstructured.NestedSlice(device.Object, "spec", "components")
			parts = append(parts, rows...)
			if device.GetName() == taggedDevice {
				Expect(rows).To(ContainElement(SatisfyAll(HaveKeyWithValue("id", taggedComponent), HaveKeyWithValue("assetTag", "EXAMPLE-SIBLING"), HaveKeyWithValue("maximumDrawW", int64(90)))))
				for _, entry := range device.GetManagedFields() {
					if entry.Manager == "example-layout" {
						Expect(string(entry.FieldsV1.GetRawBytes())).To(ContainSubstring("f:assetTag"))
						Expect(string(entry.FieldsV1.GetRawBytes())).NotTo(ContainSubstring("f:maximumDrawW"))
					}
				}
			}
		}
		for field, value := range map[string]any{"label": "Example jack", "maximumDrawW": int64(90), "allocatedDrawW": int64(40), "feedLeg": "B"} {
			Expect(parts).To(ContainElement(HaveKeyWithValue(field, value)), field)
		}
		n := len(h.recorder.Applies())
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()).To(HaveLen(n))
		h.server.Set(netbox.CollectionPowerPorts, 3000, "maximum_draw", nil)
		h.server.Set(netbox.CollectionPowerPorts, 3000, "allocated_draw", nil)
		for _, rack := range []map[string]any{{"id": 999999}, {"id": 100, "site": map[string]any{"id": 2}}} {
			h.server.Set(netbox.CollectionPowerPorts, 3000, "device", map[string]any{"id": 1000, "rack": rack})
			_, err = h.reconcile()
			Expect(err).To(HaveOccurred())
			Expect(h.recorder.Applies()).To(HaveLen(n))
			stored := h.list(fleet.KindDevice)
			var retained []any
			for _, device := range stored {
				if device.GetLabels()[plan.LabelID] == "1000" {
					retained, _, _ = unstructured.NestedSlice(device.Object, "spec", "components")
				}
			}
			Expect(retained).To(ContainElement(SatisfyAll(HaveKeyWithValue("maximumDrawW", int64(90)), HaveKeyWithValue("allocatedDrawW", int64(40)))))
		}
		h.server.Set(netbox.CollectionPowerPorts, 3000, "device", map[string]any{"id": 1000})
		h.server.Set(netbox.CollectionDevices, 1000, "status", map[string]any{"value": "planned"})
		h.server.Set(netbox.CollectionCables, 5000, "color", "abcdef")
		h.server.Set(netbox.CollectionPowerFeeds, 6000, "max_utilization", 70)
		h.server.Unset(netbox.CollectionPowerFeeds, 6001, "max_utilization")
		_, err = h.reconcile()
		Expect(err).To(HaveOccurred())
		Expect(h.recorder.Applies()).To(HaveLen(n))
		h.server.Set(netbox.CollectionPowerFeeds, 6001, "max_utilization", 80)
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()).To(HaveLen(n + 1))
		Expect(h.list(fleet.KindPowerFeed)[0].Object["spec"]).To(HaveKeyWithValue("maxUtilizationPercent", int64(70)))
		Expect(h.list(fleet.KindCable)[0].Object["spec"]).To(HaveKeyWithValue("color", "aabbcc"))
		n++
		for _, invalid := range []func(){
			func() {
				h.server.Set(netbox.CollectionPowerPorts, 3000, "device", map[string]any{"id": 1000, "status": map[string]any{"value": "active"}})
			},
			func() {
				h.server.Set(netbox.CollectionPowerPorts, 3000, "device", map[string]any{"id": 1000})
				h.server.Unset(netbox.CollectionDevices, 1000, "status")
			},
		} {
			invalid()
			_, err = h.reconcile()
			Expect(err).To(HaveOccurred())
			Expect(h.recorder.Applies()).To(HaveLen(n))
			for _, device := range h.list(fleet.KindDevice) {
				if device.GetLabels()[plan.LabelID] == "1000" {
					rows, _, _ := unstructured.NestedSlice(device.Object, "spec", "components")
					Expect(rows).To(ContainElement(HaveKeyWithValue("maximumDrawW", int64(90))))
				}
			}
		}
		h.server.Set(netbox.CollectionDevices, 1000, "status", map[string]any{"value": "active"})
		h.server.Set(netbox.CollectionPowerPorts, 3000, "maximum_draw", 90)
		h.server.Set(netbox.CollectionPowerPorts, 3000, "allocated_draw", 40)
		h.server.Set(netbox.CollectionRacks, 100, "location", map[string]any{"id": 10, "site": map[string]any{"id": 2}})
		_, err = h.reconcile()
		Expect(err).To(HaveOccurred())
		Expect(h.recorder.Applies()).To(HaveLen(n))
		h.server.Set(netbox.CollectionRacks, 100, "location", map[string]any{"id": 10})
		originalPin := h.r.PhysicalFleetSchemaSHA256
		h.r.PhysicalFleetSchemaSHA256 = strings.Repeat("0", 64)
		_, err = h.reconcile()
		Expect(err).To(HaveOccurred())
		Expect(h.recorder.Applies()).To(HaveLen(n))
		h.r.PhysicalFleetSchemaSHA256 = originalPin
		h.server.Set(netbox.CollectionPowerOutlets, 3100, "power_port", map[string]any{"id": 3010, "device": map[string]any{"id": 1000}})
		_, err = h.reconcile()
		Expect(err).To(HaveOccurred())
		Expect(h.recorder.Applies()).To(HaveLen(n))
		h.server.Set(netbox.CollectionPowerOutlets, 3100, "power_port", map[string]any{"id": 3010})
		h.server.Set(netbox.CollectionCables, 5000, "color", "invalid")
		_, err = h.reconcile()
		Expect(err).To(HaveOccurred())
		Expect(h.recorder.Applies()).To(HaveLen(n))
		h.server.Set(netbox.CollectionCables, 5000, "color", nil)
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		cable = h.list(fleet.KindCable)[0]
		Expect(cable.Object["spec"]).NotTo(HaveKey("color"))
		Expect(cable.Object["spec"]).To(HaveKey("length"))
		competing := fleetObject(fleet.KindCable, h.namespace, cable.GetName(), map[string]any{"color": "112233"})
		Expect(k8sClient.Apply(ctx, client.ApplyConfigurationFromUnstructured(competing), client.FieldOwner("example-layout"))).To(Succeed())
		h.server.Set(netbox.CollectionCables, 5000, "color", "112233")
		cable = h.list(fleet.KindCable)[0]
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.list(fleet.KindCable)[0].GetResourceVersion()).To(Equal(cable.GetResourceVersion()))
		Expect(recordFor(h.source(), "dcim/cables/5000", fleet.KindCable).Reason).To(Equal("PhysicalProjectionUnqualified"))
		h.r.PhysicalSourceID = ""
		h.server.Set(netbox.CollectionCables, 5000, "label", "changed")
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.list(fleet.KindCable)[0].GetResourceVersion()).To(Equal(cable.GetResourceVersion()))
		Expect(recordFor(h.source(), "dcim/cables/5000", fleet.KindCable).Reason).To(Equal("PhysicalProjectionUnqualified"))
		Expect(plan.AppliedBy(&cable, plan.FieldManager)).To(BeTrue())
		h.r.PhysicalSourceID = testSystem
		externalLength := map[string]any{"value": "7", "unit": "m"}
		replacement := fleetObject(fleet.KindCable, h.namespace, cable.GetName(), map[string]any{"length": externalLength})
		Expect(k8sClient.Apply(ctx, client.ApplyConfigurationFromUnstructured(replacement), client.FieldOwner("example-length-writer"), client.ForceOwnership)).To(Succeed())
		stored := h.list(fleet.KindCable)[0]
		Expect(ownsPhysicalField(&stored, "example-length-writer", "f:spec", "f:length")).To(BeTrue())
		Expect(ownsPhysicalField(&stored, "example-length-writer", "f:spec", "f:length", "f:value")).To(BeFalse())
		Expect(ownsPhysicalField(&stored, plan.FieldManager, "f:spec", "f:length")).To(BeFalse())
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		after := h.list(fleet.KindCable)[0]
		Expect(after.GetResourceVersion()).To(Equal(stored.GetResourceVersion()))
		Expect(after.Object["spec"]).To(HaveKeyWithValue("length", externalLength))
		Expect(after.GetManagedFields()).To(Equal(stored.GetManagedFields()))
	})
})
