package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"

	api "go.miloapis.com/netbox-provider/api/v1alpha1"
	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/plan"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type SharedWrite struct {
	ObservePins
	Generation int64
	MappingRV  string
}

func (r *NetBoxSourceReconciler) reconcileShared(ctx context.Context, source *api.NetBoxSource) (ctrl.Result, error) {
	pins := r.SharedWrite
	set := func(kind string, state metav1.ConditionStatus, reason, message string) {
		apimeta.SetStatusCondition(&source.Status.Conditions, metav1.Condition{Type: kind, Status: state, Reason: reason, Message: message, ObservedGeneration: source.Generation})
	}
	hold := func(message string) (ctrl.Result, error) {
		for _, kind := range []string{ConditionApplied, ConditionReady, ConditionCableReferencesDelivered} {
			if kind == ConditionReady {
				if ready := apimeta.FindStatusCondition(source.Status.Conditions, kind); ready != nil && ready.Status == metav1.ConditionFalse && ready.ObservedGeneration == source.Generation {
					continue
				}
			}
			set(kind, metav1.ConditionUnknown, ReasonNotAttempted, message)
		}
		return ctrl.Result{RequeueAfter: pollInterval}, r.updateStatus(ctx, source)
	}
	if client.ObjectKeyFromObject(source) != pins.Source || !pins.matches(source) || pins.Generation != source.Generation || pins.MappingRV == "" {
		return hold("shared write authority does not match source")
	}
	if err := r.checkPhysicalSchema(ctx); err != nil {
		return hold("physical Fleet schema unqualified")
	}
	addresses, err := r.checkClaimSchema(ctx)
	if err != nil {
		holdForClaimSchema(set, err)
		return ctrl.Result{RequeueAfter: pollInterval}, r.updateStatus(ctx, source)
	}
	// The write and its verification plan addresses alike.
	read := func() (*sharedObservation, error) {
		obs, err := readShared(ctx, r.APIReader, r.Fleet, pins.ObservePins, r.HTTPClient, r)
		if obs != nil {
			obs.input.DeviceAddresses = addresses
		}
		return obs, err
	}
	obs, err := read()
	if err != nil {
		return hold(err.Error())
	}
	if obs.source.ResourceVersion != source.ResourceVersion || obs.mapping.ResourceVersion != pins.MappingRV {
		return hold("shared source or mapping changed; requalify inputs")
	}
	input := obs.input
	// Names reserved earlier are reused until their records are observed;
	// the names this plan mints are reserved by the Applying status write
	// below, before any Fleet write.
	input.NewName, input.ReservationLimit = r.NewName, maxReservedNames
	result := plan.Build(input)
	source.Status.ReservedNames = reservedNames(plan.MergeReservations(input.Reserved, result.Minted))
	r.summarize(source, result)
	source.Status.LastObservation = &api.ObservationSummary{SnapshotDigest: input.Snapshot.Digest(), ObservedAt: metav1.NewTime(input.Snapshot.ObservedAt), MappingRevision: pins.Revision, Counts: input.Snapshot.Counts()}
	for _, kind := range []string{ConditionConfigurationResolved, ConditionSourceObserved, ConditionFleetObserved} {
		set(kind, metav1.ConditionTrue, ReasonObserved, "complete qualified pinned-site observation")
	}
	guard := func() bool {
		var current api.NetBoxSource
		var mapping api.NetBoxMapping
		return r.APIReader.Get(ctx, pins.Source, &current) == nil && current.ResourceVersion == source.ResourceVersion && r.APIReader.Get(ctx, client.ObjectKeyFromObject(obs.mapping), &mapping) == nil && mapping.ResourceVersion == pins.MappingRV
	}
	pending := len(source.Status.PendingReleases) > 0
	if pending {
		for _, entry := range source.Status.PendingReleases {
			if entry.Namespace != pins.Target || !slices.Contains(fleet.WriteKinds, entry.Kind) {
				return hold("pending release outside shared authority")
			}
		}
	}
	if pending || result.Count(plan.ActionUpdate)+result.Count(plan.ActionCreate) > 0 {
		encoded, err := json.Marshal(struct {
			Authority   *SharedWrite
			FleetSchema string
		}{pins, r.PhysicalFleetSchemaSHA256})
		if err != nil {
			return ctrl.Result{}, err
		}
		message := fmt.Sprintf("shared authority sha256:%x; snapshot %s", sha256.Sum256(encoded), source.Status.LastObservation.SnapshotDigest)
		set(ConditionApplied, metav1.ConditionUnknown, ReasonApplying, message)
		set("SharedPhysicalAuthority", metav1.ConditionTrue, ReasonApplying, message)
		set(ConditionReady, metav1.ConditionUnknown, ReasonApplying, message)
		if err := r.updateStatus(ctx, source); err != nil {
			return ctrl.Result{}, err
		}
		if pending {
			r.retryReleases(ctx, source, true, guard)
			return hold("release-only pass; reobserve before shared writes")
		}
		_, _, uncertain, interim, err := r.applyGuarded(ctx, source, result, guard)
		if err != nil {
			return ctrl.Result{}, err
		}
		r.summarize(source, result)
		r.reportCableReferences(source, result, input.Existing, interim, uncertain, set)
		if uncertain > 0 {
			return hold("shared apply uncertain; reobserve before retry")
		}
		verified, err := read()
		if err != nil || !guard() || verified.input.Snapshot.Digest() != input.Snapshot.Digest() {
			return hold("post-apply observation unavailable or changed")
		}
		// The verification plan names every record as the first did: by the
		// records just written, or by the names reserved or previewed. It
		// mints nothing; a record it would name afresh is not verified.
		verified.input.Reserved = plan.MergeReservations(reservations(source.Status.ReservedNames), result.Provisional)
		minted := false
		verified.input.NewName = func() string {
			minted = true
			return ""
		}
		fresh := plan.Build(verified.input)
		if minted || len(fresh.Minted)+len(fresh.Provisional) > 0 {
			return hold("post-apply plan named a record afresh")
		}
		unchanged := map[string]string{}
		for _, candidate := range fresh.Candidates {
			if candidate.Action == plan.ActionUnchanged {
				unchanged[candidate.Key()] = string(candidate.ExistingUID)
			}
		}
		for _, candidate := range result.Candidates {
			if (candidate.Action == actionUpdated || candidate.Action == actionCreated) && unchanged[candidate.Key()] != string(candidate.ExistingUID) {
				return hold("post-apply observation did not verify an updated record")
			}
		}
		if fresh.Count(plan.ActionUpdate)+fresh.Count(plan.ActionCreate) > 0 {
			return hold("shared plan has not converged")
		}
		input, result = verified.input, fresh
		r.summarize(source, result)
	}
	if !guard() {
		return hold("shared authority changed during verification")
	}
	r.reportCableReferences(source, result, input.Existing, nil, 0, set)
	source.Status.ReservedNames = reservedNames(plan.Unobserved(reservations(source.Status.ReservedNames), input.System, input.Existing))
	set(ConditionApplied, metav1.ConditionTrue, ReasonApplied, "no outstanding writes in verified shared plan")
	if result.Count(plan.ActionQuarantined)+result.Count(plan.ActionUnresolved) > 0 {
		set(ConditionReady, metav1.ConditionFalse, ReasonReviewRequired, "shared plan contains held records")
	} else {
		set(ConditionReady, metav1.ConditionTrue, ReasonObserved, "shared plan converged")
	}
	return ctrl.Result{RequeueAfter: interval(*source)}, r.updateStatus(ctx, source)
}
