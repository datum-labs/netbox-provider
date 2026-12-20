// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"errors"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	netboxv1alpha1 "go.miloapis.com/netbox-provider/api/v1alpha1"
	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/netbox"
	"go.miloapis.com/netbox-provider/internal/plan"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("random record names", func() {
	rackKey := plan.SourceKey{Source: testSystem, Type: plan.TypeRack, ID: "100"}

	// unseeded is a Create-mode harness whose records are named only by the
	// reconciler.
	unseeded := func() *harness {
		h := newHarness()
		h.noSeed = true
		return h.withSourceAndToken(netboxv1alpha1.SourceModeCreate)
	}
	reservedFor := func(s *netboxv1alpha1.NetBoxSource, kind string, key plan.SourceKey) string {
		for _, r := range s.Status.ReservedNames {
			if r.Kind == kind && r.Source == key.String() {
				return r.Name
			}
		}
		return ""
	}
	labelled := func(h *harness, kind string, key plan.SourceKey) []string {
		var out []string
		for _, obj := range h.list(kind) {
			if got, ok := plan.KeyOf(&obj); ok && got == key {
				out = append(out, obj.GetName())
			}
		}
		return out
	}

	It("names every record with a new Fleet ID reserved in status before it is written, and drops the reservation once observed", func() {
		h := unseeded()
		// Every create reaches Fleet only after its name is in status.
		h.recorder.beforeApply = func(kind, name string) {
			defer GinkgoRecover()
			Expect(slices.ContainsFunc(h.source().Status.ReservedNames, func(r netboxv1alpha1.ReservedName) bool {
				return r.Kind == kind && r.Name == name
			})).To(BeTrue(), "%s/%s is reserved before it is applied", kind, name)
		}
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		h.recorder.beforeApply = nil
		s := h.source()
		Expect(s.Status.Plan.Created).To(Equal(int32(19)))
		Expect(s.Status.ReservedNames).To(HaveLen(19), "the records are not yet observed")
		Expect(slices.IsSortedFunc(s.Status.ReservedNames, func(a, b netboxv1alpha1.ReservedName) int {
			return compareReserved(a, b)
		})).To(BeTrue())
		for _, kind := range fleet.WriteKinds {
			for _, obj := range h.list(kind) {
				Expect(fleet.IsID(obj.GetName())).To(BeTrue(), "%s/%s", kind, obj.GetName())
				key, ok := plan.KeyOf(&obj)
				Expect(ok).To(BeTrue())
				Expect(reservedFor(s, kind, key)).To(Equal(obj.GetName()))
				Expect(obj.GetName()).NotTo(Equal(testName(kind, key)), "the name is minted, not derived")
			}
		}

		// The next reconcile observes every record by its labels: nothing is
		// written, and every reservation is dropped.
		writes := len(h.recorder.Applies())
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()[writes:]).To(BeEmpty())
		s = h.source()
		Expect(s.Status.Plan.Unchanged).To(Equal(int32(19)))
		Expect(s.Status.ReservedNames).To(BeEmpty())
	})

	It("previews names in Observe mode without reserving them", func() {
		h := newHarness()
		h.noSeed = true
		h.withSourceAndToken(netboxv1alpha1.SourceModeObserve)
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		s := h.source()
		Expect(s.Status.Plan.Create).To(Equal(int32(19)))
		Expect(s.Status.ReservedNames).To(BeEmpty())
		Expect(h.recorder.Applies()).To(BeEmpty())
	})

	It("reuses the reserved name after a create that did not reach Fleet, and creates one record", func() {
		h := unseeded()
		failed := false
		h.recorder.applyError = func(kind, name string) error {
			if kind == fleet.KindRack && !failed {
				failed = true
				return errors.New("synthetic connection reset")
			}
			return nil
		}
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		s := h.source()
		name := reservedFor(s, fleet.KindRack, rackKey)
		Expect(fleet.IsID(name)).To(BeTrue())
		Expect(condition(s, ConditionApplied).Reason).To(Equal(ReasonApplyUncertain))
		Expect(labelled(h, fleet.KindRack, rackKey)).To(BeEmpty())

		h.recorder.applyError = nil
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(labelled(h, fleet.KindRack, rackKey)).To(Equal([]string{name}), "the retry uses the reserved name")
		Expect(h.list(fleet.KindRack)).To(HaveLen(1))
		Expect(recordFor(h.source(), rackKey.String(), fleet.KindRack).State).To(Equal(netboxv1alpha1.RecordStateCreated))
		Expect(reservedFor(h.source(), fleet.KindRack, rackKey)).To(Equal(name), "dropped only once observed")
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(reservedFor(h.source(), fleet.KindRack, rackKey)).To(BeEmpty())
		Expect(h.list(fleet.KindRack)).To(HaveLen(1))
	})

	It("finds a record whose create response was lost by its labels, and never creates a second", func() {
		h := unseeded()
		lost := false
		h.recorder.afterApply = func(kind, name string, _ metav1.Object) error {
			if kind == fleet.KindRack && !lost {
				lost = true
				return errors.New("synthetic response lost")
			}
			return nil
		}
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		name := reservedFor(h.source(), fleet.KindRack, rackKey)
		Expect(labelled(h, fleet.KindRack, rackKey)).To(Equal([]string{name}), "the create landed")

		h.recorder.afterApply = nil
		for range 2 {
			_, err = h.reconcile()
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(h.list(fleet.KindRack)).To(HaveLen(1), "no duplicate is created")
		Expect(labelled(h, fleet.KindRack, rackKey)).To(Equal([]string{name}))
		// The unconfirmed create is held for review, as before.
		Expect(recordFor(h.source(), rackKey.String(), fleet.KindRack).Reason).To(Equal("UnconfirmedCreate"))
		Expect(reservedFor(h.source(), fleet.KindRack, rackKey)).To(BeEmpty(), "the record is observed")
	})

	It("writes nothing to Fleet when the status write that reserves the names fails", func() {
		h := unseeded()
		inner, err := client.NewWithWatch(cfg, client.Options{Scheme: testScheme})
		Expect(err).NotTo(HaveOccurred())
		h.r.Client = interceptor.NewClient(inner, interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if s, ok := obj.(*netboxv1alpha1.NetBoxSource); ok && len(s.Status.ReservedNames) > 0 {
					return errors.New("synthetic status write failure")
				}
				return c.SubResource(sub).Update(ctx, obj, opts...)
			},
		})
		_, err = h.reconcile()
		Expect(err).To(HaveOccurred())
		Expect(h.recorder.Applies()).To(BeEmpty())
		Expect(fleetCount(h)).To(BeZero())
	})

	It("quarantines a source record two labelled records claim, and creates no third", func() {
		h := unseeded()
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		original := labelled(h, fleet.KindRack, rackKey)
		Expect(original).To(HaveLen(1))
		twin := fleetObject(fleet.KindRack, h.namespace, "k7m2x9q4ab", map[string]any{"displayName": "Example Rack 01", "facilityRef": map[string]any{"name": testFacility}})
		twin.SetLabels(rackKey.Labels())
		Expect(k8sClient.Create(ctx, twin)).To(Succeed())

		writes := len(h.recorder.Applies())
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		rec := recordFor(h.source(), rackKey.String(), fleet.KindRack)
		Expect(rec.State).To(Equal(netboxv1alpha1.RecordStateQuarantined))
		Expect(rec.Reason).To(Equal(plan.ReasonSourceAlreadyRecorded))
		Expect(rec.Message).To(SatisfyAll(ContainSubstring("k7m2x9q4ab"), ContainSubstring(original[0])))
		Expect(h.list(fleet.KindRack)).To(HaveLen(2))
		for _, applied := range h.recorder.Applies()[writes:] {
			Expect(applied).NotTo(HavePrefix(fleet.KindRack + "/"))
		}
	})

	It("reserves and verifies the names of a shared pinned-site write without minting again", func() {
		startReviewedProjectionEnvironment()
		h, pins, mappingRV := ordinaryPinnedSitesFixture(1, 2)
		h.noSeed = true
		h.r.SharedWrite = &SharedWrite{ObservePins: pins, Generation: h.source().Generation, MappingRV: mappingRV}
		key := plan.SourceKey{Source: testSystem, Type: plan.TypeRack, ID: "109"}
		h.server.Add(netbox.CollectionRacks, map[string]any{"id": float64(109), "name": "Example rack nine", "site": map[string]any{"id": 2}, "location": nil})
		var applied []string
		h.recorder.beforeApply = func(kind, name string) {
			defer GinkgoRecover()
			applied = append(applied, kind+"/"+name)
			Expect(reservedFor(h.source(), kind, key)).To(Equal(name), "the name is reserved before the apply")
		}
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		s := h.source()
		Expect(condition(s, ConditionApplied).Reason).To(Equal(ReasonApplied), "the verification plan matched: %+v", s.Status.Records)
		names := labelled(h, fleet.KindRack, key)
		Expect(names).To(HaveLen(1))
		Expect(fleet.IsID(names[0])).To(BeTrue())
		Expect(applied).To(Equal([]string{fleet.KindRack + "/" + names[0], fleet.KindRack + "/" + names[0]}), "created, then confirmed")
		Expect(reservedFor(s, fleet.KindRack, key)).To(BeEmpty(), "dropped once the verified observation found it")
	})
})

func compareReserved(a, b netboxv1alpha1.ReservedName) int {
	for _, pair := range [][2]string{{a.Kind, b.Kind}, {a.Source, b.Source}, {a.Name, b.Name}} {
		if pair[0] != pair[1] {
			if pair[0] < pair[1] {
				return -1
			}
			return 1
		}
	}
	return 0
}
