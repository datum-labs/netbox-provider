// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"path/filepath"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	netboxv1alpha1 "go.miloapis.com/netbox-provider/api/v1alpha1"
	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/netbox"
	"go.miloapis.com/netbox-provider/internal/plan"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// startExternalWorkloadEnvironment starts a disposable API server with the
// Fleet CRDs that let staff record an external workload on a Device.
func startExternalWorkloadEnvironment() {
	server := &envtest.Environment{
		UseExistingCluster: new(false),
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "test", "fleet", "openapi", "fleet-pr-954-35589b92.yaml"),
			filepath.Join("..", "..", "config", "base", "crd"),
		},
		ErrorIfCRDPathMissing: true,
	}
	previousConfig, previousClient := cfg, k8sClient
	var err error
	cfg, err = server.Start()
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { cfg, k8sClient = previousConfig, previousClient; Expect(server.Stop()).To(Succeed()) })
	k8sClient, err = client.New(cfg, client.Options{Scheme: testScheme})
	Expect(err).NotTo(HaveOccurred())
	awaitServedClaims(Succeed())
}

var _ = Describe("a Device staff marked as running an external workload", func() {
	mark := map[string]any{"state": "Running", "revision": int64(1), "reason": "Example cluster node"}
	device := func(h *harness, id string) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(fleet.GVK(fleet.KindDevice))
		name := testName(fleet.KindDevice, plan.SourceKey{Source: testSystem, Type: plan.TypeDevice, ID: id})
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: h.namespace, Name: name}, obj)).To(Succeed())
		return obj
	}
	markDevice := func(h *harness, id string) {
		marked := device(h, id)
		Expect(unstructured.SetNestedMap(marked.Object, mark, "spec", "externalWorkload")).To(Succeed())
		Expect(k8sClient.Update(ctx, marked, client.FieldOwner("example-staff"))).To(Succeed())
	}

	It("keeps the mark through ordinary imports, and still takes NetBox changes", func() {
		startExternalWorkloadEnvironment()
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		markDevice(h, "1000")

		before := len(h.recorder.Applies())
		h.r.Now = func() time.Time { return testNow.Add(time.Hour) }
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()[before:]).To(BeEmpty(), "the mark is not drift")

		h.server.Set(netbox.CollectionDevices, 1000, "asset_tag", "SYNTH-UPDATED")
		h.r.Now = func() time.Time { return testNow.Add(2 * time.Hour) }
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		after := device(h, "1000")
		Expect(h.recorder.Applies()[before:]).To(Equal([]string{fleet.KindDevice + "/" + after.GetName()}))
		Expect(after.Object["spec"]).To(HaveKeyWithValue("assetTag", "SYNTH-UPDATED"))
		Expect(after.Object["spec"]).To(HaveKeyWithValue("externalWorkload", mark))
	})

	It("keeps the mark through shared writes, and still takes NetBox changes", func() {
		startExternalWorkloadEnvironment()
		h, pins, mappingRV := ordinaryPinnedSitesFixture(1, 2)
		h.r.SharedWrite = &SharedWrite{ObservePins: pins, Generation: h.source().Generation, MappingRV: mappingRV}
		h.server.ScopeThroughDevices()
		converge := func() {
			_, err := h.reconcile()
			Expect(err).NotTo(HaveOccurred())
			source := h.source()
			Expect(condition(source, ConditionApplied).Reason).To(Equal(ReasonApplied), "%+v", source.Status)
		}
		converge()
		markDevice(h, "1002")

		before := len(h.recorder.Applies())
		converge()
		Expect(h.recorder.Applies()[before:]).To(BeEmpty(), "the mark is not drift")

		h.server.Set(netbox.CollectionDevices, 1002, "asset_tag", "SYNTH-UPDATED")
		h.server.Add(netbox.CollectionPowerPorts, map[string]any{"id": float64(3900), "name": "PSU1", "device": map[string]any{"id": 1002}, "type": map[string]any{"value": "iec-60320-c14"}, "maximum_draw": 90, "allocated_draw": 40})
		converge()
		h.server.Set(netbox.CollectionPowerPorts, 3900, "maximum_draw", 95)
		converge()
		after := device(h, "1002")
		written := fleet.KindDevice + "/" + after.GetName()
		Expect(h.recorder.Applies()[before:]).To(Equal([]string{written, written}))
		Expect(after.Object["spec"]).To(HaveKeyWithValue("assetTag", "SYNTH-UPDATED"))
		Expect(after.Object["spec"]).To(HaveKeyWithValue("components", ConsistOf(HaveKeyWithValue("maximumDrawW", int64(95)))))
		Expect(after.Object["spec"]).To(HaveKeyWithValue("externalWorkload", mark))
	})
})
