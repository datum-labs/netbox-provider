// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"path/filepath"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	netboxv1alpha1 "go.miloapis.com/netbox-provider/api/v1alpha1"
	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/netbox"
	"go.miloapis.com/netbox-provider/internal/plan"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// addresslessFleetCRD is Fleet main at 35589b92, the last reviewed manifest
// before datum-cloud/fleet#1114 added Device.spec.addresses. Its DeviceClaim
// is the vendored fixture's.
var addresslessFleetCRD = filepath.Join("..", "..", "test", "fleet", "openapi", "fleet-pr-954-35589b92.yaml")

// startAddresslessFleetEnvironment starts a disposable API server with the
// Fleet CRDs that predate Device.spec.addresses, verbatim. The returned
// function moves its Device CRD to the vendored schema, as a Fleet upgrade
// does.
func startAddresslessFleetEnvironment() func() {
	server := &envtest.Environment{UseExistingCluster: new(false), CRDDirectoryPaths: []string{addresslessFleetCRD, filepath.Join("..", "..", "config", "base", "crd")}, ErrorIfCRDPathMissing: true}
	previousConfig, previousClient := cfg, k8sClient
	var err error
	cfg, err = server.Start()
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { cfg, k8sClient = previousConfig, previousClient; Expect(server.Stop()).To(Succeed()) })
	k8sClient, err = client.New(cfg, client.Options{Scheme: testScheme})
	Expect(err).NotTo(HaveOccurred())
	awaitServedClaims(Succeed())
	return func() {
		options := envtest.CRDInstallOptions{Paths: []string{filepath.Join("..", "..", "test", "fleet", "crds", "fleet.datumapis.com.yaml")}, ErrorIfPathMissing: true}
		Expect(envtest.ReadCRDFiles(&options)).To(Succeed())
		var current *apiextensionsv1.CustomResourceDefinition
		for _, crd := range options.CRDs {
			if crd.Spec.Names.Kind == fleet.KindDevice {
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
		reader := servedClaimSchema()
		Eventually(func() (bool, error) { return reader.CheckWriteSchema(ctx) }, "30s", "250ms").Should(BeTrue())
	}
}

// withHostAddresses gives the server Device 1000 a primary IPv4 and IPv6
// address on its bond and another IPv4 address on a port, and returns the
// list Fleet should store, in the planner's order.
func withHostAddresses(h *harness) []any {
	h.server.Set(netbox.CollectionDevices, 1000, "primary_ip4", map[string]any{"id": float64(9200), "address": "203.0.113.10/24"})
	h.server.Set(netbox.CollectionDevices, 1000, "primary_ip6", map[string]any{"id": float64(9201), "address": "2001:db8:10::10/64"})
	for _, ip := range []struct {
		id, iface float64
		address   string
	}{{9200, 2002, "203.0.113.10/24"}, {9201, 2002, "2001:db8:10::10/64"}, {9202, 2001, "198.51.100.20/24"}} {
		h.server.Add(netbox.CollectionIPAddresses, map[string]any{
			"id": ip.id, "address": ip.address, "status": map[string]any{"value": "active"},
			"assigned_object_type": netbox.ObjectTypeInterface, "assigned_object_id": ip.iface,
		})
	}
	return []any{
		map[string]any{"address": "198.51.100.20/24", "family": "IPv4", "interface": "eth1"},
		map[string]any{"address": "203.0.113.10/24", "family": "IPv4", "interface": "bond0", "primary": true},
		map[string]any{"address": "2001:db8:10::10/64", "family": "IPv6", "interface": "bond0", "primary": true},
	}
}

var _ = Describe("Host addresses", func() {
	device := func(h *harness) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(fleet.GVK(fleet.KindDevice))
		name := h.named(fleet.KindDevice, plan.SourceKey{Source: testSystem, Type: plan.TypeDevice, ID: "1000"})
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: h.namespace, Name: name}, obj)).To(Succeed())
		return obj
	}
	// expectSettled reconciles an hour later and asserts nothing is
	// re-applied: the Device Fleet stores matches its plan.
	expectSettled := func(h *harness, after time.Duration) {
		applies := len(h.recorder.Applies())
		h.r.Now = func() time.Time { return testNow.Add(after) }
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()).To(HaveLen(applies), "nothing is re-applied")
		Expect(condition(h.source(), ConditionApplied)).To(SatisfyAll(HaveField("Status", metav1.ConditionTrue), HaveField("Message", "no records to write")))
	}

	// The vendored Fleet CRD serves Device.spec.addresses, so Fleet's own
	// validation admits the list the planner writes, and stores it as written.
	It("are written to a Fleet that serves them, which admits them as written", func() {
		h := newHarness()
		want := withHostAddresses(h)
		h.withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		served, err := servedClaimSchema().CheckWriteSchema(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(served).To(BeTrue(), "the vendored Fleet CRD has Device.spec.addresses")

		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(device(h).Object["spec"]).To(HaveKeyWithValue("addresses", Equal(want)))
		Expect(h.source().Status.LastObservation.Counts).To(HaveKeyWithValue(netbox.CollectionIPAddresses, int32(6)), "the server's host addresses are read")
		expectSettled(h, time.Hour)
	})

	// Fleet copies every host address onto the customer's Machine, so an
	// address on a port NetBox marks mgmt_only never reaches Fleet, even on a
	// port the mapping does not name.
	It("leave out an address on a mgmt_only interface", func() {
		h := newHarness()
		want := withHostAddresses(h)
		h.server.Set(netbox.CollectionInterfaces, 2000, "mgmt_only", true)
		h.server.Add(netbox.CollectionIPAddresses, map[string]any{
			"id": float64(9203), "address": "198.51.100.30/24", "status": map[string]any{"value": "active"},
			"assigned_object_type": netbox.ObjectTypeInterface, "assigned_object_id": float64(2000),
		})
		h.withSourceAndToken(netboxv1alpha1.SourceModeCreate)

		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(device(h).Object["spec"]).To(HaveKeyWithValue("addresses", Equal(want)))
		Expect(h.source().Status.LastObservation.Counts).To(HaveKeyWithValue(netbox.CollectionIPAddresses, int32(7)), "the mgmt_only interface's address is read")
		expectSettled(h, time.Hour)
	})

	// A Fleet without the field refuses an apply that sets it, so the
	// server's Device would not be written at all. None are written until
	// Fleet serves the field, and nothing is re-applied meanwhile. Once Fleet
	// is upgraded, the next pass writes them as an update.
	It("are not written to a Fleet that does not serve them, and are written once it does", func() {
		upgrade := startAddresslessFleetEnvironment()
		h := newHarness()
		want := withHostAddresses(h)
		h.withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		served, err := servedClaimSchema().CheckWriteSchema(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(served).To(BeFalse(), "Fleet before datum-cloud/fleet#1114 has no Device.spec.addresses")

		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()).NotTo(BeEmpty())
		Expect(device(h).Object["spec"]).NotTo(HaveKey("addresses"))
		Expect(h.source().Status.LastObservation.Counts).To(HaveKeyWithValue(netbox.CollectionIPAddresses, int32(6)), "the server's host addresses are read")
		expectSettled(h, time.Hour)

		upgrade()
		applies := len(h.recorder.Applies())
		h.r.Now = func() time.Time { return testNow.Add(2 * time.Hour) }
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()[applies:]).To(ConsistOf(fleet.KindDevice+"/"+device(h).GetName()), "only the server with addresses is updated")
		Expect(device(h).Object["spec"]).To(HaveKeyWithValue("addresses", Equal(want)))
		expectSettled(h, 3*time.Hour)
	})

	// observe-shared-physical previews the shared write. It reads the served
	// schema as the write does, so once the write has stored a server's
	// addresses the preview plans them too, and finds nothing to write.
	It("are planned by the shared observation as the shared write wrote them", func() {
		h := pinnedSitesHarness(1, 2)
		// As NetBox does, return an interface for the site of its device.
		h.server.ScopeThroughDevices()
		h.server.Set(netbox.CollectionDevices, 1002, "role", map[string]any{"id": float64(7), "slug": "server"})
		h.server.Set(netbox.CollectionDevices, 1002, "primary_ip4", map[string]any{"id": float64(9300), "address": "203.0.113.30/24"})
		h.server.Add(netbox.CollectionInterfaces, map[string]any{"id": float64(2300), "device": map[string]any{"id": float64(1002)}, "name": "eth0", "type": map[string]any{"value": "1000base-t"}})
		h.server.Add(netbox.CollectionIPAddresses, map[string]any{
			"id": float64(9300), "address": "203.0.113.30/24", "status": map[string]any{"value": "active"},
			"assigned_object_type": netbox.ObjectTypeInterface, "assigned_object_id": float64(2300),
		})
		pins, mappingRV := pinSites(h)
		h.r.SharedWrite = &SharedWrite{ObservePins: pins, Generation: h.source().Generation, MappingRV: mappingRV}

		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(condition(h.source(), ConditionApplied).Reason).To(Equal(ReasonApplied), "%+v", h.source().Status.Records)
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(fleet.GVK(fleet.KindDevice))
		name := h.named(fleet.KindDevice, plan.SourceKey{Source: testSystem, Type: plan.TypeDevice, ID: "1002"})
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: h.namespace, Name: name}, obj)).To(Succeed())
		Expect(obj.Object["spec"]).To(HaveKeyWithValue("addresses", Equal([]any{
			map[string]any{"address": "203.0.113.30/24", "family": "IPv4", "interface": "eth0", "primary": true},
		})), "the shared write stores the server's address")

		summary, err := observeShared(ctx, k8sClient, h.r.Fleet, pins, h.server.Client(), h.r.ClaimSchema)
		Expect(err).NotTo(HaveOccurred())
		Expect(summary.Creates).To(BeZero())
		Expect(summary.Updates).To(BeZero(), "the stored addresses are what the observation plans")
		Expect(summary.Unchanged).To(BeNumerically(">", 0))
	})
})
