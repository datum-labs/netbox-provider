// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netboxv1alpha1 "go.miloapis.com/netbox-provider/api/v1alpha1"
	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/netbox"
	"go.miloapis.com/netbox-provider/internal/plan"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("another writer between plan and apply", func() {
	rackName := plan.Name(plan.SourceKey{Source: testSystem, Type: plan.TypeRack, ID: "100"}, fleet.KindRack)

	It("merges a pending release once and never transfers it to a replacement source", func() {
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		stale := h.source()
		entry := netboxv1alpha1.PendingRelease{Kind: fleet.KindRack, Namespace: h.namespace, Name: rackName, UID: "example-first", Since: metav1.Now()}
		other := entry
		other.UID = "example-other"
		current := h.source()
		current.Status.PendingReleases = []netboxv1alpha1.PendingRelease{other}
		Expect(k8sClient.Status().Update(ctx, current)).To(Succeed())
		for range 2 {
			Expect(h.r.recordPendingRelease(ctx, stale, entry)).To(Succeed())
		}
		pending := h.source().Status.PendingReleases
		Expect(pending).To(HaveLen(2))
		Expect(pending[0].UID).To(Equal(other.UID))
		Expect(pending[1].UID).To(Equal(entry.UID))
		Expect(k8sClient.Delete(ctx, current)).To(Succeed())
		replacement := &netboxv1alpha1.NetBoxSource{ObjectMeta: metav1.ObjectMeta{Namespace: current.Namespace, Name: current.Name}, Spec: current.Spec}
		Expect(k8sClient.Create(ctx, replacement)).To(Succeed())
		Expect(h.r.recordPendingRelease(ctx, stale, entry)).To(MatchError(ContainSubstring("replacement source")))
		Expect(h.source().Status.PendingReleases).To(BeEmpty())
	})

	// once runs f the first time an apply targets kind/name.
	once := func(h *harness, kind, name string, f func()) {
		var done sync.Once
		h.recorder.beforeApply = func(k, n string) {
			if k == kind && n == name {
				done.Do(f)
			}
		}
	}
	get := func(h *harness, kind, name string) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(fleet.GVK(kind))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: h.namespace, Name: name}, obj)).To(Succeed())
		return obj
	}

	DescribeTable("holds an unconfirmed create across restart without releasing fields", func(raced bool) {
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		if raced {
			once(h, fleet.KindRack, rackName, func() {
				operator := fleetObject(fleet.KindRack, h.namespace, rackName, map[string]any{"displayName": "Example Rack 01", "facilityRef": map[string]any{"name": testFacility}})
				Expect(k8sClient.Create(ctx, operator, client.FieldOwner("example-operator"))).To(Succeed())
			})
		}
		h.recorder.afterApply = func(kind, name string, obj metav1.Object) error { obj.SetManagedFields(nil); return nil }
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()).To(Equal([]string{fleet.KindRack + "/" + rackName}))
		Expect(h.source().Status.Plan.Created).To(BeZero())
		Expect(condition(h.source(), ConditionReady).Status).To(Equal(metav1.ConditionUnknown))
		rack := get(h, fleet.KindRack, rackName)
		Expect(rack.GetAnnotations()[plan.AnnotationAppliedDigest]).To(Equal(plan.UnconfirmedCreateDigest))
		h.recorder = &writeRecorder{}
		h.r = &NetBoxSourceReconciler{Client: k8sClient, APIReader: k8sClient, Fleet: recordingFleetClient(h.recorder), HTTPClient: h.server.Client(), Now: func() time.Time { return testNow.Add(time.Hour) }, ClaimSchema: h.r.ClaimSchema}
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(recordFor(h.source(), "dcim/racks/100", fleet.KindRack).Reason).To(Equal("UnconfirmedCreate"))
		Expect(recordFor(h.source(), "dcim/devices/1000", fleet.KindDeviceClaim).Reason).To(Equal(plan.ReasonDependencyBlocked))
		Expect(h.recorder.Applies()).NotTo(ContainElement(fleet.KindRack + "/" + rackName))
		Expect(get(h, fleet.KindRack, rackName).GetResourceVersion()).To(Equal(rack.GetResourceVersion()))
		Expect(h.source().Status.PendingReleases).To(BeEmpty())
	}, Entry("raced merge", true), Entry("rightful create", false))

	DescribeTable("retries create confirmation only for a verified status race", func(scenario string, wantApplies, wantReads int) {
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		name := plan.Name(plan.SourceKey{Source: testSystem, Type: plan.TypeDevice, ID: "1000"}, fleet.KindDevice)
		applies, reads := 0, 0
		h.recorder.beforeApply = func(kind, target string) {
			if kind != fleet.KindDevice || target != name {
				return
			}
			applies++
			if scenario != "lost reply" && (applies == 2 || (scenario == "repeated conflict" && applies == 3)) {
				device := get(h, kind, name)
				device.Object["status"] = map[string]any{"exampleRevision": int64(applies)}
				Expect(k8sClient.Status().Update(ctx, device, client.FieldOwner("example-observer"))).To(Succeed())
			}
		}
		h.recorder.afterGet = func(object client.Object) {
			if object.GetName() != name || object.GetObjectKind().GroupVersionKind().Kind != fleet.KindDevice {
				return
			}
			reads++
			device := object.(*unstructured.Unstructured)
			switch scenario {
			case "spec changed":
				Expect(unstructured.SetNestedField(device.Object, "Example changed", "spec", "displayName")).To(Succeed())
			case "ownership changed":
				entries := device.GetManagedFields()
				for i := range entries {
					if entries[i].Manager == plan.FieldManager {
						entries[i].Manager = "example-other"
					}
				}
				device.SetManagedFields(entries)
			}
		}
		h.recorder.afterApply = func(kind, target string, _ metav1.Object) error {
			if kind == fleet.KindDevice && target == name && scenario == "lost reply" && applies == 2 {
				return apierrors.NewTimeoutError("synthetic lost confirmation", 1)
			}
			return nil
		}
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(applies).To(Equal(wantApplies))
		Expect(reads).To(Equal(wantReads))
		device := get(h, fleet.KindDevice, name)
		if scenario == "status changed" {
			Expect(device.GetAnnotations()[plan.AnnotationAppliedDigest]).NotTo(Equal(plan.UnconfirmedCreateDigest))
			Expect(device.Object["status"]).To(HaveKeyWithValue("exampleRevision", int64(2)))
			Expect(readOwnership(device).foreign).To(BeFalse())
		} else {
			Expect(condition(h.source(), ConditionReady).Status).To(Equal(metav1.ConditionUnknown))
			Expect(h.source().Status.PendingReleases).To(BeEmpty())
		}
	}, Entry("status changed", "status changed", 3, 1), Entry("spec changed", "spec changed", 2, 1), Entry("ownership changed", "ownership changed", 2, 1), Entry("repeated conflict", "repeated conflict", 3, 1), Entry("lost reply after commit", "lost reply", 2, 0))

	DescribeTable("withholds dependents on incomplete create confirmation", func(fault string) {
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		calls := 0
		h.recorder.afterApply = func(kind, name string, obj metav1.Object) error {
			calls++
			if calls == 2 {
				Expect(name).To(Equal(rackName))
				annotations := obj.GetAnnotations()
				switch fault {
				case "missing":
					delete(annotations, plan.AnnotationAppliedDigest)
				case "provisional":
					annotations[plan.AnnotationAppliedDigest] = plan.UnconfirmedCreateDigest
				case "unowned":
					obj.SetManagedFields(nil)
				}
				obj.SetAnnotations(annotations)
			}
			return nil
		}
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).To(Equal(2))
		Expect(h.source().Status.Plan.Created).To(BeZero())
		Expect(condition(h.source(), ConditionReady).Status).To(Equal(metav1.ConditionUnknown))
	}, Entry("missing final digest", "missing"), Entry("still provisional", "provisional"), Entry("missing ownership", "unowned"))

	It("releases every field it applied to a record another writer created, and adopts nothing", func() {
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		// The other writer's Rack agrees with NetBox on the name and Facility,
		// so the create apply merges into it without a conflict.
		once(h, fleet.KindRack, rackName, func() {
			operator := fleetObject(fleet.KindRack, h.namespace, rackName, map[string]any{
				"displayName": "Example Rack 01", "facilityRef": map[string]any{"name": testFacility},
			})
			Expect(k8sClient.Create(ctx, operator, client.FieldOwner("example-operator"))).To(Succeed())
		})
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())

		rec := recordFor(h.source(), "dcim/racks/100", "Rack")
		Expect(rec.State).To(Equal(netboxv1alpha1.RecordStateQuarantined))
		Expect(rec.Reason).To(Equal(plan.ReasonNameConflict))
		Expect(rec.Message).To(ContainSubstring("fields were released"))

		rack := get(h, fleet.KindRack, rackName)
		for key := range rack.GetLabels() {
			Expect(key).NotTo(HavePrefix("netbox.miloapis.com/"), "no correlation label is left on the other writer's record")
		}
		for key := range rack.GetAnnotations() {
			Expect(key).NotTo(HavePrefix("netbox.miloapis.com/"))
		}
		Expect(plan.AppliedBy(rack, plan.FieldManager)).To(BeFalse(), "netbox-provider owns nothing on it")
		for _, entry := range rack.GetManagedFields() {
			Expect(entry.Manager).To(Equal("example-operator"))
		}
		_, has, _ := unstructured.NestedFieldNoCopy(rack.Object, "spec", "heightUnits")
		Expect(has).To(BeFalse(), "a field only this controller applied is removed")
		name, _, _ := unstructured.NestedString(rack.Object, "spec", "displayName")
		Expect(name).To(Equal("Example Rack 01"), "the other writer keeps its fields")

		// Records that reference the Rack are not written either.
		Expect(recordFor(h.source(), "dcim/devices/1000", "DeviceClaim").Reason).To(Equal(plan.ReasonDependencyBlocked))
		// The next reconcile sees the other writer's record and leaves it alone.
		applies := len(h.recorder.Applies())
		h.recorder.beforeApply = nil
		h.r.Now = func() time.Time { return testNow.Add(time.Hour) }
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()[applies:]).NotTo(ContainElement(fleet.KindRack + "/" + rackName))
		Expect(recordFor(h.source(), "dcim/racks/100", "Rack").Reason).To(Equal(plan.ReasonNameConflict))
	})

	It("retries a failed release on later reconciles and holds the record until it succeeds", func() {
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		once(h, fleet.KindRack, rackName, func() {
			operator := fleetObject(fleet.KindRack, h.namespace, rackName, map[string]any{
				"displayName": "Example Rack 01", "facilityRef": map[string]any{"name": testFacility},
			})
			Expect(k8sClient.Create(ctx, operator, client.FieldOwner("example-operator"))).To(Succeed())
		})
		// The create apply succeeds; every later apply to the Rack, which is
		// a release, fails until failing is cleared.
		var mu sync.Mutex
		rackApplies, failing := 0, true
		h.recorder.applyError = func(kind, name string) error {
			mu.Lock()
			defer mu.Unlock()
			if kind != fleet.KindRack || name != rackName {
				return nil
			}
			rackApplies++
			if rackApplies > 1 && failing {
				return apierrors.NewServiceUnavailable("synthetic release failure")
			}
			return nil
		}
		ownedByUs := func() bool { return plan.AppliedBy(get(h, fleet.KindRack, rackName), plan.FieldManager) }

		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		rec := recordFor(h.source(), "dcim/racks/100", "Rack")
		Expect(rec.State).To(Equal(netboxv1alpha1.RecordStateQuarantined))
		Expect(rec.Reason).To(Equal(plan.ReasonNameConflict))
		Expect(rec.Message).To(ContainSubstring("retried by later reconciles"))
		Expect(condition(h.source(), ConditionApplied).Status).To(BeEquivalentTo("Unknown"))
		Expect(condition(h.source(), ConditionReady).Status).To(BeEquivalentTo("Unknown"))
		pending := h.source().Status.PendingReleases
		Expect(pending).To(HaveLen(1))
		Expect(pending[0].Kind).To(Equal(fleet.KindRack))
		Expect(pending[0].Name).To(Equal(rackName))
		Expect(pending[0].UID).To(Equal(string(get(h, fleet.KindRack, rackName).GetUID())))
		Expect(ownedByUs()).To(BeTrue(), "the failed release left this controller's fields")

		// The release fails again. The record still carries this controller's
		// labels and ownership, so only the pending entry keeps it from being
		// planned as Unchanged and adopted.
		h.r.Now = func() time.Time { return testNow.Add(time.Hour) }
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		rec = recordFor(h.source(), "dcim/racks/100", "Rack")
		Expect(rec.State).To(Equal(netboxv1alpha1.RecordStateQuarantined))
		Expect(rec.Reason).To(Equal(plan.ReasonNameConflict))
		Expect(rec.Message).To(ContainSubstring("not yet released"))
		Expect(condition(h.source(), ConditionApplied).Reason).To(Equal(ReasonReleasePending))
		Expect(condition(h.source(), ConditionApplied).Status).To(BeEquivalentTo("Unknown"))
		Expect(condition(h.source(), ConditionReady).Status).To(BeEquivalentTo("Unknown"))
		Expect(h.source().Status.PendingReleases).To(HaveLen(1))
		Expect(ownedByUs()).To(BeTrue())

		// The release succeeds on the next reconcile.
		mu.Lock()
		failing = false
		mu.Unlock()
		h.r.Now = func() time.Time { return testNow.Add(2 * time.Hour) }
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.source().Status.PendingReleases).To(BeEmpty())
		rack := get(h, fleet.KindRack, rackName)
		Expect(plan.AppliedBy(rack, plan.FieldManager)).To(BeFalse(), "netbox-provider owns nothing on it")
		for key := range rack.GetLabels() {
			Expect(key).NotTo(HavePrefix("netbox.miloapis.com/"))
		}
		name, _, _ := unstructured.NestedString(rack.Object, "spec", "displayName")
		Expect(name).To(Equal("Example Rack 01"), "the other writer keeps its fields")
		rec = recordFor(h.source(), "dcim/racks/100", "Rack")
		Expect(rec.Reason).To(Equal(plan.ReasonNameConflict))
		Expect(rec.Message).To(ContainSubstring("released on a later reconcile"))
		Expect(condition(h.source(), ConditionReady).Reason).To(Equal(ReasonReviewRequired))

		// From then on the record is the other writer's, and nothing is applied to it.
		applies := len(h.recorder.Applies())
		h.r.Now = func() time.Time { return testNow.Add(3 * time.Hour) }
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()[applies:]).NotTo(ContainElement(fleet.KindRack + "/" + rackName))
		Expect(recordFor(h.source(), "dcim/racks/100", "Rack").Reason).To(Equal(plan.ReasonNameConflict))
	})

	DescribeTable("stops the pass and recomputes after an unverified existing-record apply", func(fault string) {
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		h.server.Set(netbox.CollectionRacks, 100, "u_height", 44)
		h.server.Set(netbox.CollectionDevices, 1000, "asset_tag", "SYNTH-CHANGED")
		start := len(h.recorder.Applies())
		switch fault {
		case "before commit":
			h.recorder.applyError = func(kind, name string) error { return apierrors.NewTimeoutError("synthetic timeout", 1) }
		case "after commit", "missing version":
			h.recorder.afterApply = func(kind, name string, obj metav1.Object) error {
				if fault == "missing version" {
					obj.SetResourceVersion("")
					return nil
				}
				return apierrors.NewTimeoutError("synthetic timeout", 1)
			}
		case "same UID, new version":
			once(h, fleet.KindRack, rackName, func() {
				rack := get(h, fleet.KindRack, rackName)
				annotations := rack.GetAnnotations()
				annotations["example.org/review"] = "changed"
				rack.SetAnnotations(annotations)
				Expect(k8sClient.Update(ctx, rack)).To(Succeed())
			})
		}
		h.r.Now = func() time.Time { return testNow.Add(time.Hour) }
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		key := fleet.KindRack + "/" + rackName
		Expect(h.recorder.Applies()[start:]).To(Equal([]string{key}))
		Expect(h.source().Status.Plan.Updated).To(BeZero())
		Expect(condition(h.source(), ConditionReady).Status).To(Equal(metav1.ConditionUnknown))
		h.recorder.afterApply, h.recorder.applyError, h.recorder.beforeApply = nil, nil, nil
		committed := fault == "after commit" || fault == "missing version"
		if !committed {
			height, _, _ := unstructured.NestedInt64(get(h, fleet.KindRack, rackName).Object, "spec", "heightUnits")
			Expect(height).NotTo(Equal(int64(44)))
			h.server.Set(netbox.CollectionRacks, 100, "u_height", 45)
		}
		h.r.Now = func() time.Time { return testNow.Add(2 * time.Hour) }
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		if committed {
			Expect(h.recorder.Applies()[start+1:]).NotTo(ContainElement(key))
		} else {
			height, _, _ := unstructured.NestedInt64(get(h, fleet.KindRack, rackName).Object, "spec", "heightUnits")
			Expect(height).To(Equal(int64(45)))
		}
	}, Entry("timeout before commit", "before commit"), Entry("timeout after commit", "after commit"), Entry("incomplete successful response", "missing version"), Entry("new revision after observation", "same UID, new version"))

	It("holds every pending release without Fleet writes in Observe, and stops Create on the first uncertain release", func() {
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		source := h.source()
		source.Spec.Mode = netboxv1alpha1.SourceModeObserve
		Expect(k8sClient.Update(ctx, source)).To(Succeed())
		for _, target := range []struct{ kind, name string }{{fleet.KindRack, rackName}, {fleet.KindDevice, plan.Name(plan.SourceKey{Source: testSystem, Type: plan.TypeDevice, ID: "1000"}, fleet.KindDevice)}} {
			obj := get(h, target.kind, target.name)
			source.Status.PendingReleases = append(source.Status.PendingReleases, netboxv1alpha1.PendingRelease{Kind: target.kind, Name: target.name, Namespace: h.namespace, UID: string(obj.GetUID()), Since: metav1.NewTime(testNow)})
		}
		Expect(k8sClient.Status().Update(ctx, source)).To(Succeed())
		start := len(h.recorder.Applies())
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()).To(HaveLen(start))
		source = h.source()
		Expect(source.Status.PendingReleases).To(HaveLen(2))
		source.Spec.Mode = netboxv1alpha1.SourceModeCreate
		Expect(k8sClient.Update(ctx, source)).To(Succeed())
		for _, fault := range []string{"missing UID", "missing managedFields", "unreadable managedFields"} {
			reads := 0
			h.recorder.afterGet = func(obj client.Object) {
				reads++
				switch fault {
				case "missing UID":
					obj.SetUID("")
				case "missing managedFields":
					obj.SetManagedFields(nil)
				default:
					Expect(unstructured.SetNestedField(obj.(*unstructured.Unstructured).Object, []any{map[string]any{"manager": "example-operator"}}, "metadata", "managedFields")).To(Succeed())
				}
			}
			_, err = h.reconcile()
			Expect(err).NotTo(HaveOccurred())
			Expect(reads).To(Equal(1), fault)
			Expect(h.recorder.Applies()).To(HaveLen(start), fault)
			Expect(h.source().Status.PendingReleases).To(HaveLen(2), fault)
			Expect(condition(h.source(), ConditionReady).Status).To(Equal(metav1.ConditionUnknown))
		}
		h.recorder.afterGet = nil
		h.recorder.applyError = func(kind, name string) error { return apierrors.NewTimeoutError("synthetic timeout", 1) }
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(h.recorder.Applies()[start:]).To(Equal([]string{fleet.KindRack + "/" + rackName}))
		Expect(h.source().Status.PendingReleases).To(HaveLen(2))
		Expect(condition(h.source(), ConditionReady).Status).To(Equal(metav1.ConditionUnknown))
	})

	It("never applies an update to a record replaced after it was observed", func() {
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())

		// NetBox changes the rack, so the next reconcile updates it. Between
		// plan and apply, another writer replaces the Rack with one that
		// agrees on every field, so only the UID precondition can tell.
		h.server.Set(netbox.CollectionRacks, 100, "u_height", 44)
		once(h, fleet.KindRack, rackName, func() {
			Expect(k8sClient.Delete(ctx, get(h, fleet.KindRack, rackName))).To(Succeed())
			replacement := fleetObject(fleet.KindRack, h.namespace, rackName, map[string]any{
				"displayName": "Example Rack 01", "facilityRef": map[string]any{"name": testFacility},
			})
			Expect(k8sClient.Create(ctx, replacement, client.FieldOwner("example-operator"))).To(Succeed())
		})
		h.r.Now = func() time.Time { return testNow.Add(time.Hour) }
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())

		rec := recordFor(h.source(), "dcim/racks/100", "Rack")
		Expect(rec.Message).To(ContainSubstring("replaced or deleted"))
		Expect(condition(h.source(), ConditionApplied).Status).To(BeEquivalentTo("Unknown"))
		rack := get(h, fleet.KindRack, rackName)
		Expect(plan.AppliedBy(rack, plan.FieldManager)).To(BeFalse(), "nothing was applied to the replacement")
		for key := range rack.GetLabels() {
			Expect(strings.HasPrefix(key, "netbox.miloapis.com/")).To(BeFalse())
		}
		_, has, _ := unstructured.NestedFieldNoCopy(rack.Object, "spec", "heightUnits")
		Expect(has).To(BeFalse())
	})
})
