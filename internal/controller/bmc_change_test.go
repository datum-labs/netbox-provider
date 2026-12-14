// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr/funcr"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	netboxv1alpha1 "go.miloapis.com/netbox-provider/api/v1alpha1"
	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/netbox"
	"go.miloapis.com/netbox-provider/internal/plan"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("BMC endpoint changes", func() {
	It("log and record an Event with the old and new endpoint", func() {
		h := newHarness().withSourceAndToken(netboxv1alpha1.SourceModeCreate)
		recorder := events.NewFakeRecorder(16)
		h.r.Recorder = recorder
		var mu sync.Mutex
		var logs strings.Builder
		logger := funcr.New(func(prefix, args string) {
			mu.Lock()
			defer mu.Unlock()
			logs.WriteString(prefix + " " + args + "\n")
		}, funcr.Options{})
		reconcileLogged := func() {
			_, err := h.r.Reconcile(log.IntoContext(ctx, logger), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: h.namespace, Name: "example"}})
			Expect(err).NotTo(HaveOccurred())
		}
		captured := func() string {
			mu.Lock()
			defer mu.Unlock()
			return logs.String()
		}
		deviceName := plan.Name(plan.SourceKey{Source: testSystem, Type: plan.TypeDevice, ID: "1000"}, fleet.KindDevice)

		reconcileLogged()
		Expect(recorder.Events).To(BeEmpty(), "a first write is not a change")
		Expect(captured()).NotTo(ContainSubstring("BMC endpoint changed"))

		h.server.Set(netbox.CollectionIPAddresses, 9000, "address", "192.0.2.20/24")
		h.r.Now = func() time.Time { return testNow.Add(time.Hour) }
		reconcileLogged()

		Expect(recorder.Events).To(HaveLen(1))
		event := <-recorder.Events
		Expect(event).To(HavePrefix("Normal " + ReasonBMCEndpointChanged + " "))
		Expect(event).To(ContainSubstring(deviceName))
		Expect(event).To(ContainSubstring("from https://192.0.2.10:443 to https://192.0.2.20:443"))

		var line string
		for _, l := range strings.Split(captured(), "\n") {
			if strings.Contains(l, `"BMC endpoint changed"`) {
				line = l
			}
		}
		Expect(line).To(ContainSubstring(`"name"="` + deviceName + `"`))
		Expect(line).To(ContainSubstring(`"from"="https://192.0.2.10:443"`))
		Expect(line).To(ContainSubstring(`"to"="https://192.0.2.20:443"`))

		h.r.Now = func() time.Time { return testNow.Add(2 * time.Hour) }
		reconcileLogged()
		Expect(recorder.Events).To(BeEmpty(), "an unchanged endpoint records nothing")
	})
})
