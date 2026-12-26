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

var _ = Describe("a Device staff marked as running an external workload", func() {
	It("keeps the mark through imports, and still takes NetBox changes", func() {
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

		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		key := client.ObjectKey{Namespace: h.namespace, Name: testName(fleet.KindDevice, plan.SourceKey{Source: testSystem, Type: plan.TypeDevice, ID: "1000"})}
		device := func() *unstructured.Unstructured {
			obj := &unstructured.Unstructured{}
			obj.SetGroupVersionKind(fleet.GVK(fleet.KindDevice))
			Expect(k8sClient.Get(ctx, key, obj)).To(Succeed())
			return obj
		}

		mark := map[string]any{"state": "Running", "revision": int64(1), "reason": "Example cluster node"}
		marked := device()
		Expect(unstructured.SetNestedMap(marked.Object, mark, "spec", "externalWorkload")).To(Succeed())
		Expect(k8sClient.Update(ctx, marked, client.FieldOwner("example-staff"))).To(Succeed())

		before := len(h.recorder.Applies())
		h.r.Now = func() time.Time { return testNow.Add(time.Hour) }
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()[before:]).To(BeEmpty(), "the mark is not drift")

		h.server.Set(netbox.CollectionDevices, 1000, "asset_tag", "SYNTH-UPDATED")
		h.r.Now = func() time.Time { return testNow.Add(2 * time.Hour) }
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()[before:]).To(Equal([]string{fleet.KindDevice + "/" + key.Name}))
		spec := device().Object["spec"].(map[string]any)
		Expect(spec["assetTag"]).To(Equal("SYNTH-UPDATED"))
		Expect(spec["externalWorkload"]).To(Equal(mark))
	})
})
