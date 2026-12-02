// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"errors"
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netboxv1alpha1 "go.miloapis.com/netbox-provider/api/v1alpha1"
	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/netbox"
	"go.miloapis.com/netbox-provider/internal/plan"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Cable references in status", func() {
	deviceName := plan.Name(plan.SourceKey{Source: testSystem, Type: plan.TypeDevice, ID: "1000"}, fleet.KindDevice)
	cableName := plan.Name(plan.SourceKey{Source: testSystem, Type: plan.TypeCable, ID: "5000"}, fleet.KindCable)
	renamed := []struct {
		collection string
		id         int
		name       string
	}{
		{netbox.CollectionInterfaceTemplates, 700, "eth0"},
		{netbox.CollectionInterfaceTemplates, 701, "eth1"},
		{netbox.CollectionPowerPortTemplates, 710, "PSU1"},
		{netbox.CollectionRearPortTemplates, 720, "rear1"},
	}
	gauges := func(h *harness) (float64, float64) {
		return testutil.ToFloat64(interimDevicesGauge.WithLabelValues(h.namespace, "example")),
			testutil.ToFloat64(undeliveredCableReferencesGauge.WithLabelValues(h.namespace, "example"))
	}
	// withInstanceIDs applies the fixture as an earlier version did, with
	// every component under its instance ID, and then restores the template
	// names, so the next reconcile moves components to template IDs.
	withInstanceIDs := func() *harness {
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		for _, t := range renamed {
			h.server.Set(t.collection, t.id, "name", t.name+" (renamed)")
		}
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		for _, t := range renamed {
			h.server.Set(t.collection, t.id, "name", t.name)
		}
		return h
	}
	at := func(h *harness, d time.Duration) { h.r.Now = func() time.Time { return testNow.Add(d) } }

	DescribeTable("does not finalize a staged Device after an unverified write", func(missingVersion bool) {
		h := withInstanceIDs()
		start := len(h.recorder.Applies())
		h.recorder.afterApply = func(kind, name string, response metav1.Object) error {
			if missingVersion && kind == fleet.KindDevice && name == deviceName {
				response.SetResourceVersion("")
			}
			if !missingVersion && kind == fleet.KindCable && name == cableName {
				return apierrors.NewTimeoutError("synthetic lost reply", 1)
			}
			return nil
		}
		at(h, time.Hour)
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		source := h.source()
		Expect(condition(source, ConditionReady).Status).To(Equal(metav1.ConditionUnknown))
		Expect(recordFor(source, "dcim/devices/1000", fleet.KindDevice).State).To(Equal(netboxv1alpha1.RecordStateUpdate))
		writes := h.recorder.Applies()[start:]
		stoppedAt := fleet.KindCable + "/" + cableName
		if missingVersion {
			stoppedAt = fleet.KindDevice + "/" + deviceName
		}
		Expect(writes[len(writes)-1]).To(Equal(stoppedAt))
	}, Entry("interim reply has no version", true), Entry("Cable reply timed out after commit", false))

	It("rejects a final Device write if its interim version changed during the Cable write", func() {
		h := withInstanceIDs()
		h.recorder.afterApply = func(kind, name string, response metav1.Object) error {
			if kind != fleet.KindCable || name != cableName {
				return nil
			}
			device := &unstructured.Unstructured{}
			device.SetGroupVersionKind(fleet.GVK(fleet.KindDevice))
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: h.namespace, Name: deviceName}, device)).To(Succeed())
			annotations := device.GetAnnotations()
			annotations["example.org/review"] = "interim-reviewed"
			device.SetAnnotations(annotations)
			Expect(k8sClient.Update(ctx, device)).To(Succeed())
			return nil
		}
		at(h, time.Hour)
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		source := h.source()
		Expect(condition(source, ConditionReady).Reason).To(Equal(ReasonApplyUncertain))
		Expect(recordFor(source, "dcim/devices/1000", fleet.KindDevice).State).To(Equal(netboxv1alpha1.RecordStateUpdate))
		h.recorder.afterApply = nil
		at(h, 2*time.Hour)
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(recordFor(h.source(), "dcim/devices/1000", fleet.KindDevice).State).To(Equal(netboxv1alpha1.RecordStateUpdated))
	})

	It("is True with zero gauges when every Cable names components its Device has", func() {
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		s := h.source()
		Expect(condition(s, ConditionCableReferencesDelivered)).To(SatisfyAll(
			HaveField("Status", metav1.ConditionTrue), HaveField("Reason", ReasonDelivered)))
		Expect(s.Status.InterimDeviceCount).To(BeZero())
		Expect(s.Status.InterimDevices).To(BeEmpty())
		Expect(s.Status.UndeliveredCableReferences).To(BeZero())
		interim, undelivered := gauges(h)
		Expect(interim).To(BeZero())
		Expect(undelivered).To(BeZero())
	})

	It("lists a Device left interim by a blocked Cable write, and recovers once the Cable lands", func() {
		h := withInstanceIDs()
		h.recorder.applyError = func(kind, name string) error {
			if kind == fleet.KindCable && name == cableName {
				return apierrors.NewForbidden(schema.GroupResource{Group: fleet.Group, Resource: "cables"}, name, errors.New("synthetic denial"))
			}
			return nil
		}
		for i, d := range []time.Duration{time.Hour, 2 * time.Hour} {
			at(h, d)
			_, err := h.reconcile()
			Expect(err).NotTo(HaveOccurred())
			s := h.source()
			Expect(condition(s, ConditionCableReferencesDelivered)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionFalse), HaveField("Reason", ReasonInterimDevices),
				HaveField("Message", SatisfyAll(ContainSubstring("1 Devices still hold old components"), ContainSubstring("Device/"+deviceName)))))
			Expect(s.Status.InterimDeviceCount).To(Equal(int32(1)))
			Expect(s.Status.InterimDevicesTruncated).To(BeFalse())
			Expect(s.Status.InterimDevices).To(HaveLen(1))
			Expect(s.Status.InterimDevices[0]).To(SatisfyAll(
				HaveField("Name", deviceName), HaveField("Source", "dcim/devices/1000"),
				HaveField("WaitingFor", []string{cableName}), HaveField("Message", ContainSubstring(cableName))))
			Expect(s.Status.InterimDevices[0].Since.Time).To(BeTemporally("==", testNow.Add(time.Hour)), "reconcile %d keeps when the Device was first left interim", i+1)
			Expect(s.Status.UndeliveredCableReferences).To(BeZero(), "the interim keeps the component the Cable names")
			interim, undelivered := gauges(h)
			Expect(interim).To(Equal(1.0))
			Expect(undelivered).To(BeZero())
		}

		h.recorder.applyError = nil
		at(h, 3*time.Hour)
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		s := h.source()
		Expect(condition(s, ConditionCableReferencesDelivered)).To(SatisfyAll(
			HaveField("Status", metav1.ConditionTrue), HaveField("Reason", ReasonDelivered)))
		Expect(s.Status.InterimDeviceCount).To(BeZero())
		Expect(s.Status.InterimDevices).To(BeEmpty())
		interim, _ := gauges(h)
		Expect(interim).To(BeZero())
	})

	It("reports a Cable this plan does not write that names a component its Device dropped, on every reconcile", func() {
		h := withInstanceIDs()
		// The Cable leaves NetBox, so it is retained in Fleet and not written.
		h.server.Remove(netbox.CollectionCables, 5000)
		for _, d := range []time.Duration{time.Hour, 2 * time.Hour} {
			at(h, d)
			_, err := h.reconcile()
			Expect(err).NotTo(HaveOccurred())
			s := h.source()
			Expect(condition(s, ConditionCableReferencesDelivered)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionFalse), HaveField("Reason", ReasonUndeliveredReferences),
				HaveField("Message", SatisfyAll(
					ContainSubstring("1 Cable endpoints"),
					ContainSubstring("Cable/"+cableName+" -> Device/"+deviceName+" component interfaces-2001")))))
			Expect(s.Status.UndeliveredCableReferences).To(Equal(int32(1)))
			Expect(s.Status.InterimDeviceCount).To(BeZero())
			interim, undelivered := gauges(h)
			Expect(interim).To(BeZero())
			Expect(undelivered).To(Equal(1.0))
		}
	})

	Describe("in Observe mode", func() {
		observe := func(h *harness) {
			s := h.source()
			s.Spec.Mode = netboxv1alpha1.SourceModeObserve
			Expect(k8sClient.Update(ctx, s)).To(Succeed())
		}

		It("previews the undelivered references Create mode would leave, writing nothing", func() {
			h := withInstanceIDs()
			h.server.Remove(netbox.CollectionCables, 5000)
			observe(h)
			before := len(h.recorder.Applies())
			at(h, time.Hour)
			_, err := h.reconcile()
			Expect(err).NotTo(HaveOccurred())
			Expect(h.recorder.Applies()[before:]).To(BeEmpty())
			s := h.source()
			Expect(condition(s, ConditionCableReferencesDelivered)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionFalse), HaveField("Reason", ReasonUndeliveredReferences),
				HaveField("Message", SatisfyAll(
					ContainSubstring("would name, once this plan is written,"),
					ContainSubstring("Cable/"+cableName+" -> Device/"+deviceName+" component interfaces-2001")))))
			Expect(s.Status.UndeliveredCableReferences).To(Equal(int32(1)))
			Expect(s.Status.InterimDeviceCount).To(BeZero())
			_, undelivered := gauges(h)
			Expect(undelivered).To(Equal(1.0))

			// Create mode leaves exactly what the preview named.
			s.Spec.Mode = netboxv1alpha1.SourceModeCreate
			Expect(k8sClient.Update(ctx, s)).To(Succeed())
			at(h, 2*time.Hour)
			_, err = h.reconcile()
			Expect(err).NotTo(HaveOccurred())
			s = h.source()
			Expect(condition(s, ConditionCableReferencesDelivered).Message).To(SatisfyAll(
				Not(ContainSubstring("would")), ContainSubstring("Cable/"+cableName+" -> Device/"+deviceName+" component interfaces-2001")))
			Expect(s.Status.UndeliveredCableReferences).To(Equal(int32(1)))
		})

		It("reports no interim Device for a staged move, since nothing is applied", func() {
			h := withInstanceIDs()
			observe(h)
			before := len(h.recorder.Applies())
			at(h, time.Hour)
			_, err := h.reconcile()
			Expect(err).NotTo(HaveOccurred())
			Expect(h.recorder.Applies()[before:]).To(BeEmpty())
			s := h.source()
			Expect(recordFor(s, "dcim/devices/1000", "Device").State).To(Equal(netboxv1alpha1.RecordStateUpdate), "the move is planned")
			Expect(condition(s, ConditionCableReferencesDelivered)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionTrue), HaveField("Reason", ReasonDelivered)))
			Expect(s.Status.InterimDeviceCount).To(BeZero())
			Expect(s.Status.InterimDevices).To(BeEmpty())
			interim, undelivered := gauges(h)
			Expect(interim).To(BeZero())
			Expect(undelivered).To(BeZero())
		})
	})

	It("caps interimDevices at 100 and waitingFor at 16, keeps the full count, and the status write succeeds", func() {
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		source := h.source()
		set := func(conditionType string, status metav1.ConditionStatus, reason, message string) {
			apimeta.SetStatusCondition(&source.Status.Conditions, metav1.Condition{Type: conditionType, Status: status, Reason: reason, Message: message})
		}
		// 150 Devices left interim, each waiting for 20 Cables.
		const devices, cables = 150, 20
		p := &plan.Plan{}
		interim := map[string][]string{}
		for i := range devices {
			c := &plan.Candidate{
				Kind: fleet.KindDevice, Name: fmt.Sprintf("example-device-%03d", i), Source: fmt.Sprintf("dcim/devices/%d", 9000+i),
				Object: fleetObject(fleet.KindDevice, h.namespace, fmt.Sprintf("example-device-%03d", i), map[string]any{}),
				Action: actionUpdated, Message: "keeps the old components until its Cables are written",
			}
			p.Candidates = append(p.Candidates, c)
			for j := range cables {
				interim[c.Key()] = append(interim[c.Key()], fmt.Sprintf("example-cable-%03d-%02d", i, j))
			}
		}
		h.r.reportCableReferences(source, p, plan.Existing{}, interim, 0, set)
		Expect(h.r.updateStatus(ctx, source)).To(Succeed())

		s := h.source()
		Expect(s.Status.InterimDeviceCount).To(Equal(int32(devices)))
		Expect(s.Status.InterimDevicesTruncated).To(BeTrue())
		Expect(s.Status.InterimDevices).To(HaveLen(maxInterimDevices))
		Expect(s.Status.InterimDevices[0].Name).To(Equal("example-device-000"))
		Expect(s.Status.InterimDevices[maxInterimDevices-1].Name).To(Equal("example-device-099"))
		for _, d := range s.Status.InterimDevices {
			Expect(d.WaitingFor).To(HaveLen(maxWaitingFor))
		}
		Expect(condition(s, ConditionCableReferencesDelivered)).To(SatisfyAll(
			HaveField("Reason", ReasonInterimDevices), HaveField("Message", ContainSubstring("150 Devices")), HaveField("Message", ContainSubstring("and 147 more"))))
		interimGauge, _ := gauges(h)
		Expect(interimGauge).To(Equal(float64(devices)), "the gauge counts every Device, not only those listed")

		// Without the cap, the CRD refuses the whole status write.
		over := s.DeepCopy()
		over.Status.InterimDevices = append(over.Status.InterimDevices, netboxv1alpha1.InterimDevice{Name: "example-device-extra", Source: "dcim/devices/1", Since: metav1.Now()})
		err = k8sClient.Status().Update(ctx, over)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%v", err)
		Expect(err.Error()).To(ContainSubstring("status.interimDevices"))
	})

	It("drops a deleted source's series", func() {
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		_, err := h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(testutil.CollectAndCount(interimDevicesGauge)).To(BeNumerically(">", 0))
		Expect(k8sClient.Delete(ctx, h.source())).To(Succeed())
		_, err = h.reconcile()
		Expect(err).NotTo(HaveOccurred())
		for _, gauge := range []interface {
			DeleteLabelValues(...string) bool
		}{interimDevicesGauge, undeliveredCableReferencesGauge} {
			Expect(gauge.DeleteLabelValues(h.namespace, "example")).To(BeFalse(), "the series is already gone")
		}
	})
})
