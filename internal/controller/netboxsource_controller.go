// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"

	netboxv1alpha1 "go.miloapis.com/netbox-provider/api/v1alpha1"
	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/netbox"
	"go.miloapis.com/netbox-provider/internal/plan"
)

// Condition types. Ready is the summary; it describes this import, never the
// readiness of any Fleet record or hardware.
const (
	ConditionConfigurationResolved = "ConfigurationResolved"
	ConditionSourceObserved        = "SourceObserved"
	ConditionFleetObserved         = "FleetObserved"
	ConditionApplied               = "Applied"
	// ConditionCableReferencesDelivered is True when no Cable names a
	// component its Device dropped and no Device is left interim.
	ConditionCableReferencesDelivered = "CableReferencesDelivered"
	ConditionReady                    = "Ready"
)

// Condition reasons.
const (
	ReasonResolved             = "Resolved"
	ReasonMappingNotFound      = "MappingNotFound"
	ReasonSecretNotFound       = "SecretNotFound"
	ReasonSecretKeyMissing     = "SecretKeyMissing"
	ReasonTokenInvalid         = "TokenInvalid"
	ReasonTokenRejected        = "TokenRejected"
	ReasonInvalidConfiguration = "InvalidConfiguration"
	ReasonObserved             = "Observed"
	ReasonReadFailed           = "ReadFailed"
	ReasonNotAttempted         = "NotAttempted"
	ReasonObserveOnly          = "ObserveOnly"
	ReasonApplying             = "Applying"
	ReasonApplied              = "Applied"
	ReasonApplyUncertain       = "ApplyUncertain"
	ReasonReviewRequired       = "ReviewRequired"
	ReasonSuspended            = "Suspended"
	ReasonReleasePending       = "ReleasePending"
	ReasonBMCEndpointChanged   = "BMCEndpointChanged"
	ReasonDelivered            = "Delivered"
	// ReasonUndeliveredReferences: a Cable this plan does not write names a
	// component its Device no longer has.
	ReasonUndeliveredReferences = "UndeliveredReferences"
	// ReasonInterimDevices: a Device still holds old components because a
	// Cable rewrite it waits for has not landed.
	ReasonInterimDevices = "InterimDevices"
	// ReasonClaimSchemaUnqualified holds every write while Fleet serves a
	// DeviceClaim that cannot name its DeviceType.
	ReasonClaimSchemaUnqualified = "ClaimSchemaUnqualified"
)

const (
	mappingIndex = "spec.mappingRef.name"
	secretIndex  = "spec.tokenSecretRef.name"
	// pollInterval re-checks Fleet after an uncertain write, a pending
	// release, or a configuration the user must fix.
	pollInterval = time.Minute
	// defaultInterval matches the CRD default for spec.interval.
	defaultInterval = 30 * time.Minute
	// rejectedCredentialsInterval is the shortest wait before retrying a token
	// NetBox rejected, so a bad token cannot trip address bans.
	rejectedCredentialsInterval = time.Hour
	// failureBaseDelay and failureMaxDelay bound retries of other failures.
	failureBaseDelay = 30 * time.Second
	failureMaxDelay  = 30 * time.Minute
	// maxStatusRecords bounds status.records.
	maxStatusRecords = 100
	// maxPendingReleases bounds status.pendingReleases. While it is full,
	// nothing is created.
	maxPendingReleases = 100
	// maxInterimDevices bounds status.interimDevices, and maxWaitingFor each
	// entry's waitingFor.
	maxInterimDevices = 100
	maxWaitingFor     = 16
	// namedInMessage is how many Cable references a condition message names.
	namedInMessage = 3
	// maxReservedNames bounds status.reservedNames, about 80 bytes an entry.
	// A Create-mode plan mints names only while there is room; further
	// creates wait for the next reconcile, once the records created before
	// them are observed and their reservations dropped.
	maxReservedNames = 2000
)

// NetBoxSourceReconciler reconciles NetBoxSource objects.
//
// It reads NetBoxSource, NetBoxMapping and the token Secret through Client,
// and reads and creates Fleet inventory records through Fleet. Fleet must be
// an uncached client so plans are made against current state. The reconciler
// never calls Update, Patch or Delete on a Fleet record.
type NetBoxSourceReconciler struct {
	SharedWrite                                                       *SharedWrite
	PhysicalSourceID, PhysicalSchemaSHA256, PhysicalFleetSchemaSHA256 string
	PhysicalFleetSchemaMode                                           string
	ProjectSchema                                                     *fleet.ProjectSchema
	// ClaimSchema reads the DeviceClaim schema Fleet serves. A source in
	// Create mode writes nothing until it shows deviceTypeRef; nil holds.
	ClaimSchema                                ClaimSchemaChecker
	PhysicalSourceURL, PhysicalTargetNamespace string
	PhysicalSiteID                             int64
	Client                                     client.Client
	// APIReader reads Secrets without caching them cluster-wide.
	APIReader client.Reader
	Fleet     client.Client
	// HTTPClient is the NetBox transport; nil uses the default transport.
	HTTPClient *http.Client
	// Now is the clock; nil uses time.Now.
	Now func() time.Time
	// NewReader builds the NetBox reader; nil uses netbox.New.
	NewReader func(netbox.Config) (netbox.Reader, error)
	// NewName mints Fleet record names; nil uses fleet.NewID.
	NewName  func() string
	Recorder events.EventRecorder

	// tokensMu guards rejected and used. rejected remembers, per source, the
	// token NetBox last rejected, so a reconcile does not send it again before
	// its retry time. used remembers the token each source's last reconcile
	// resolved, so a Secret event that leaves it unchanged enqueues nothing.
	tokensMu sync.Mutex
	rejected map[types.NamespacedName]rejection
	used     map[types.NamespacedName]tokenUse
}

// tokenUse is the token a reconcile of one generation of a source resolved.
// Only its digest is kept, in memory; it never reaches status or logs.
type tokenUse struct {
	generation int64
	digest     [sha256.Size]byte
}

// rejection is a token NetBox rejected. Only its digest is kept, in memory;
// it never reaches status or logs.
type rejection struct {
	generation int64
	digest     [sha256.Size]byte
	retryAt    time.Time
}

// Access is declared by hand, not by kubebuilder RBAC markers, following
// Fleet: config/base/manager grants namespaced access to NetBoxSources,
// NetBoxMappings and Secrets on the local cluster, and Fleet inventory access
// is Milo IAM (docs/architecture/fleet-contract.md#4-iam), never local RBAC.

// Reconcile observes NetBox and Fleet and, only in Create mode, creates new
// records. It returns an error only when a retry can fix it; see "Reconcile
// errors" in CLAUDE.md.
func (r *NetBoxSourceReconciler) Reconcile(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var source netboxv1alpha1.NetBoxSource
	if err := r.Client.Get(ctx, req.NamespacedName, &source); err != nil {
		if apierrors.IsNotFound(err) {
			forgetSourceMetrics(req.NamespacedName)
			r.rememberUsed(req.NamespacedName, 0, "")
			r.forgetRejected(req.NamespacedName)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	status := &source.Status
	status.ObservedGeneration = source.Generation
	set := func(conditionType string, s metav1.ConditionStatus, reason, message string) {
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: conditionType, Status: s, Reason: reason, Message: message, ObservedGeneration: source.Generation,
		})
	}

	if source.Spec.Suspend {
		set(ConditionReady, metav1.ConditionFalse, ReasonSuspended, "reads and writes are suspended")
		return ctrl.Result{}, r.updateStatus(ctx, &source)
	}
	if pins := r.SharedWrite; pins != nil && (req.NamespacedName == pins.Source || source.Spec.SourceID == pins.System) {
		return r.reconcileShared(ctx, &source)
	}

	// Resolve configuration. Nothing is read from NetBox until it resolves.
	mapping, token, reason, message, err := r.resolve(ctx, &source)
	if err != nil {
		return ctrl.Result{}, err
	}
	if reason != "" {
		set(ConditionConfigurationResolved, metav1.ConditionFalse, reason, message)
		set(ConditionSourceObserved, metav1.ConditionUnknown, ReasonNotAttempted, "configuration is unresolved")
		set(ConditionFleetObserved, metav1.ConditionUnknown, ReasonNotAttempted, "configuration is unresolved")
		set(ConditionApplied, metav1.ConditionUnknown, ReasonNotAttempted, "configuration is unresolved")
		set(ConditionCableReferencesDelivered, metav1.ConditionUnknown, ReasonNotAttempted, "configuration is unresolved")
		set(ConditionReady, metav1.ConditionFalse, reason, message)
		r.rememberUsed(req.NamespacedName, source.Generation, "")
		return ctrl.Result{RequeueAfter: pollInterval}, r.updateStatus(ctx, &source)
	}
	r.rememberUsed(req.NamespacedName, source.Generation, token)
	// A token NetBox rejected is not sent again before its retry time, whatever
	// triggered this reconcile, unless the token or the spec changed.
	if wait := r.rejectedFor(req.NamespacedName, source.Generation, token); wait > 0 {
		return ctrl.Result{RequeueAfter: wait}, nil
	}
	set(ConditionConfigurationResolved, metav1.ConditionTrue, ReasonResolved, "mapping and token resolved")

	// Read NetBox. A failed or partial read is Unknown; nothing is planned
	// or written from it.
	reader, err := r.newReader(source.Spec, token)
	if err != nil {
		set(ConditionConfigurationResolved, metav1.ConditionFalse, ReasonInvalidConfiguration, err.Error())
		set(ConditionReady, metav1.ConditionFalse, ReasonInvalidConfiguration, err.Error())
		if updateErr := r.updateStatus(ctx, &source); updateErr != nil {
			return ctrl.Result{}, updateErr
		}
		return ctrl.Result{}, reconcile.TerminalError(err)
	}
	scope := netbox.Scope{SiteIDs: source.Spec.Scope.SiteIDs}
	if mapping.Spec.BMC != nil {
		// The roles whose BMC is written are the servers, whose host
		// addresses are read as well.
		scope.BMCInterfaceNames, scope.HostAddressRoles = mapping.Spec.BMC.InterfaceNames, mapping.Spec.BMC.RoleSlugs
	}
	if r.PhysicalSourceID != "" && r.PhysicalSourceID == source.Spec.SourceID {
		scope.PhysicalProfile = true
		scope.SchemaSHA256 = r.PhysicalSchemaSHA256
		if r.PhysicalSourceURL != source.Spec.URL || r.PhysicalTargetNamespace != source.Spec.Target.Namespace || len(scope.SiteIDs) != 1 || scope.SiteIDs[0] != r.PhysicalSiteID {
			scope.SchemaSHA256 = ""
		}
	}
	snapshot, err := reader.Snapshot(ctx, scope, r.now())
	if errors.Is(err, netbox.ErrCredentialsRejected) {
		retry := max(rejectedCredentialsInterval, interval(source))
		r.rememberRejected(req.NamespacedName, source.Generation, token, retry)
		message := fmt.Sprintf("NetBox rejected the token; it is not retried for %s unless the Secret's token changes: %v", retry, err)
		set(ConditionConfigurationResolved, metav1.ConditionFalse, ReasonTokenRejected, message)
		set(ConditionSourceObserved, metav1.ConditionUnknown, ReasonReadFailed, "no complete NetBox observation")
		set(ConditionApplied, metav1.ConditionUnknown, ReasonNotAttempted, "no complete NetBox observation")
		set(ConditionCableReferencesDelivered, metav1.ConditionUnknown, ReasonNotAttempted, "no complete NetBox observation")
		set(ConditionReady, metav1.ConditionFalse, ReasonTokenRejected, message)
		return ctrl.Result{RequeueAfter: retry}, r.updateStatus(ctx, &source)
	}
	if err != nil {
		message := "NetBox read failed; source state is unknown: " + err.Error()
		set(ConditionSourceObserved, metav1.ConditionUnknown, ReasonReadFailed, message)
		set(ConditionApplied, metav1.ConditionUnknown, ReasonNotAttempted, "no complete NetBox observation")
		set(ConditionCableReferencesDelivered, metav1.ConditionUnknown, ReasonNotAttempted, "no complete NetBox observation")
		set(ConditionReady, metav1.ConditionUnknown, ReasonReadFailed, message)
		if updateErr := r.updateStatus(ctx, &source); updateErr != nil {
			return ctrl.Result{}, updateErr
		}
		return ctrl.Result{}, fmt.Errorf("reading NetBox: %w", err)
	}
	r.forgetRejected(req.NamespacedName)
	set(ConditionSourceObserved, metav1.ConditionTrue, ReasonObserved, "complete read of the scoped collections")

	// Read Fleet. Every kind must list completely before a plan is made.
	existing, err := r.observeFleet(ctx, source.Spec.Target.Namespace)
	if err == nil && scope.PhysicalProfile {
		err = r.checkPhysicalSchema(ctx)
	}
	if err != nil {
		message := "Fleet read failed; existing state is unknown: " + err.Error()
		set(ConditionFleetObserved, metav1.ConditionUnknown, ReasonReadFailed, message)
		set(ConditionApplied, metav1.ConditionUnknown, ReasonNotAttempted, "no complete Fleet observation")
		set(ConditionCableReferencesDelivered, metav1.ConditionUnknown, ReasonNotAttempted, "no complete Fleet observation")
		set(ConditionReady, metav1.ConditionUnknown, ReasonReadFailed, message)
		if updateErr := r.updateStatus(ctx, &source); updateErr != nil {
			return ctrl.Result{}, updateErr
		}
		return ctrl.Result{}, fmt.Errorf("reading Fleet: %w", err)
	}
	set(ConditionFleetObserved, metav1.ConditionTrue, ReasonObserved, "listed existing inventory in the target namespace")
	status.LastObservation = &netboxv1alpha1.ObservationSummary{
		SnapshotDigest:  snapshot.Digest(),
		ObservedAt:      metav1.NewTime(snapshot.ObservedAt),
		MappingRevision: mapping.Spec.Revision,
		Counts:          snapshot.Counts(),
	}
	// Observe mode writes nothing, so a schema it cannot read only leaves
	// addresses out of its preview.
	addresses, err := r.checkClaimSchema(ctx)
	if source.Spec.Mode == netboxv1alpha1.SourceModeCreate && err != nil {
		holdForClaimSchema(set, err)
		return ctrl.Result{RequeueAfter: pollInterval}, r.updateStatus(ctx, &source)
	}
	if source.Spec.Mode == netboxv1alpha1.SourceModeCreate && len(status.PendingReleases) > 0 {
		set(ConditionApplied, metav1.ConditionUnknown, ReasonReleasePending, "checking pending releases before planning writes")
		if err := r.updateStatus(ctx, &source); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Retry releases an earlier reconcile left pending before planning, so a
	// record another writer created is never planned as this controller's.
	held, releaseStopped := r.retryReleases(ctx, &source, source.Spec.Mode == netboxv1alpha1.SourceModeCreate, nil)

	// Names reserved by earlier reconciles are reused until their records are
	// observed. Only Create mode reserves the names it mints: Observe mode
	// writes nothing, so the names it previews are provisional.
	writing := source.Spec.Mode == netboxv1alpha1.SourceModeCreate
	reserved := plan.Unobserved(reservations(status.ReservedNames), source.Spec.SourceID, existing)
	in := plan.Input{
		System:    source.Spec.SourceID,
		Namespace: source.Spec.Target.Namespace,
		Snapshot:  snapshot,
		Mapping:   mapping.Spec,
		Existing:  existing,
		Held:      held,
		Reserved:  reserved,
		NewName:   r.NewName,
		// Read with the claim schema above.
		DeviceAddresses: addresses,
	}
	if writing {
		in.ReservationLimit = maxReservedNames
	}
	p := plan.Build(in)
	status.ReservedNames = reservedNames(reserved)
	if writing {
		// Persisted by the status write that precedes any Fleet write below,
		// or by the final one when nothing is written.
		status.ReservedNames = reservedNames(plan.MergeReservations(reserved, p.Minted))
	}

	created, updated, uncertain := 0, 0, 0
	var interim map[string][]string
	requeue := interval(source)
	creates, updates := p.Count(plan.ActionCreate), p.Count(plan.ActionUpdate)
	switch {
	case releaseStopped:
		set(ConditionApplied, metav1.ConditionUnknown, ReasonReleasePending, "release not verified; no further Fleet writes until re-observation")
		requeue = pollInterval
	case source.Spec.Mode != netboxv1alpha1.SourceModeCreate:
		set(ConditionApplied, metav1.ConditionFalse, ReasonObserveOnly,
			fmt.Sprintf("%d records would be created and %d updated; set spec.mode to Create to opt in to writes", creates, updates))
	case creates+updates == 0:
		set(ConditionApplied, metav1.ConditionTrue, ReasonApplied, "no records to write")
	default:
		// Retain the exact inputs before any effect.
		set(ConditionApplied, metav1.ConditionUnknown, ReasonApplying,
			fmt.Sprintf("applying %d new and %d changed records from snapshot %s and mapping revision %s", creates, updates, status.LastObservation.SnapshotDigest, mapping.Spec.Revision))
		r.summarize(&source, p)
		if err := r.updateStatus(ctx, &source); err != nil {
			return ctrl.Result{}, err
		}
		created, updated, uncertain, interim, err = r.applyGuarded(ctx, &source, p, nil)
		if err != nil {
			return ctrl.Result{}, err
		}
		if uncertain > 0 {
			set(ConditionApplied, metav1.ConditionUnknown, ReasonApplyUncertain,
				fmt.Sprintf("%d writes have an unknown outcome; they are re-observed before any retry", uncertain))
			requeue = pollInterval
		} else {
			set(ConditionApplied, metav1.ConditionTrue, ReasonApplied, fmt.Sprintf("created %d and updated %d records", created, updated))
		}
	}
	if writing && uncertain == 0 && deferred(p) {
		requeue = min(requeue, pollInterval)
	}
	releasePending := ""
	if pending := len(status.PendingReleases); pending > 0 {
		releasePending = fmt.Sprintf("%d records another writer created still hold fields this controller applied; they stay quarantined until a Create-mode reconcile releases them; see status.pendingReleases", pending)
		if source.Spec.Mode == netboxv1alpha1.SourceModeCreate && uncertain == 0 {
			set(ConditionApplied, metav1.ConditionUnknown, ReasonReleasePending, releasePending)
			requeue = pollInterval
		}
	}

	r.summarize(&source, p)
	r.reportCableReferences(&source, p, existing, interim, uncertain, set)
	if releaseStopped {
		set(ConditionCableReferencesDelivered, metav1.ConditionUnknown, ReasonReleasePending, "release not verified; Fleet state must be re-observed")
	}
	logPlan(logger, p)
	blocked := status.Plan.Quarantined + status.Plan.Unresolved
	switch {
	case uncertain > 0:
		set(ConditionReady, metav1.ConditionUnknown, ReasonApplyUncertain, "some writes have an unknown outcome")
	case releasePending != "":
		set(ConditionReady, metav1.ConditionUnknown, ReasonReleasePending, releasePending)
	case blocked > 0:
		set(ConditionReady, metav1.ConditionFalse, ReasonReviewRequired,
			fmt.Sprintf("%d quarantined and %d unresolved records need review; see status.records", status.Plan.Quarantined, status.Plan.Unresolved))
	default:
		set(ConditionReady, metav1.ConditionTrue, ReasonObserved, "complete observation with no conflicts")
	}
	logger.Info("reconciled NetBox source", "mode", source.Spec.Mode, "snapshot", status.LastObservation.SnapshotDigest,
		"create", status.Plan.Create, "update", status.Plan.Update, "created", created, "updated", updated,
		"uncertain", uncertain, "quarantined", status.Plan.Quarantined)
	return ctrl.Result{RequeueAfter: requeue}, r.updateStatus(ctx, &source)
}

// reservations converts status.reservedNames for the plan.
func reservations(names []netboxv1alpha1.ReservedName) []plan.Reservation {
	out := make([]plan.Reservation, 0, len(names))
	for _, n := range names {
		out = append(out, plan.Reservation{Kind: n.Kind, Source: n.Source, Name: n.Name})
	}
	return out
}

// reservedNames converts the plan's reservations for status.
func reservedNames(r []plan.Reservation) []netboxv1alpha1.ReservedName {
	if len(r) == 0 {
		return nil
	}
	out := make([]netboxv1alpha1.ReservedName, 0, len(r))
	for _, n := range r {
		out = append(out, netboxv1alpha1.ReservedName{Kind: n.Kind, Source: n.Source, Name: n.Name})
	}
	return out
}

// deferred reports whether the plan left creates for a later reconcile
// because the reservation list was full.
func deferred(p *plan.Plan) bool {
	return slices.ContainsFunc(p.Candidates, func(c *plan.Candidate) bool { return c.Reason == plan.ReasonNameReservationLimit })
}

// interval is the source's re-read period.
func interval(source netboxv1alpha1.NetBoxSource) time.Duration {
	if source.Spec.Interval != nil {
		return source.Spec.Interval.Duration
	}
	return defaultInterval
}

// rejectedFor returns how long the token must still wait when NetBox rejected
// this same token for this generation of the source, and zero otherwise.
func (r *NetBoxSourceReconciler) rejectedFor(key types.NamespacedName, generation int64, token string) time.Duration {
	r.tokensMu.Lock()
	defer r.tokensMu.Unlock()
	rej, ok := r.rejected[key]
	if !ok || rej.generation != generation || rej.digest != sha256.Sum256([]byte(token)) {
		return 0
	}
	return max(rej.retryAt.Sub(r.now()), 0)
}

func (r *NetBoxSourceReconciler) rememberRejected(key types.NamespacedName, generation int64, token string, retry time.Duration) {
	r.tokensMu.Lock()
	defer r.tokensMu.Unlock()
	if r.rejected == nil {
		r.rejected = map[types.NamespacedName]rejection{}
	}
	r.rejected[key] = rejection{generation: generation, digest: sha256.Sum256([]byte(token)), retryAt: r.now().Add(retry)}
}

// rememberUsed records the token a reconcile resolved; "" records none.
func (r *NetBoxSourceReconciler) rememberUsed(key types.NamespacedName, generation int64, token string) {
	r.tokensMu.Lock()
	defer r.tokensMu.Unlock()
	if token == "" {
		delete(r.used, key)
		return
	}
	if r.used == nil {
		r.used = map[types.NamespacedName]tokenUse{}
	}
	r.used[key] = tokenUse{generation: generation, digest: sha256.Sum256([]byte(token))}
}

// tokenUnchanged reports whether the last reconcile of this generation of the
// source resolved this same token.
func (r *NetBoxSourceReconciler) tokenUnchanged(key types.NamespacedName, generation int64, token string) bool {
	r.tokensMu.Lock()
	defer r.tokensMu.Unlock()
	use, ok := r.used[key]
	return ok && use.generation == generation && use.digest == sha256.Sum256([]byte(token))
}

func (r *NetBoxSourceReconciler) forgetRejected(key types.NamespacedName) {
	r.tokensMu.Lock()
	defer r.tokensMu.Unlock()
	delete(r.rejected, key)
}

func (r *NetBoxSourceReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// resolve reads the mapping and token. A non-empty reason is a condition the
// user must fix; err is a transient read failure.
func (r *NetBoxSourceReconciler) resolve(ctx context.Context, source *netboxv1alpha1.NetBoxSource) (*netboxv1alpha1.NetBoxMapping, string, string, string, error) {
	return resolve(ctx, r.Client, r.APIReader, source)
}

func resolve(ctx context.Context, mappings, secrets client.Reader, source *netboxv1alpha1.NetBoxSource) (*netboxv1alpha1.NetBoxMapping, string, string, string, error) {
	var mapping netboxv1alpha1.NetBoxMapping
	key := types.NamespacedName{Namespace: source.Namespace, Name: source.Spec.MappingRef.Name}
	if err := mappings.Get(ctx, key, &mapping); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, "", ReasonMappingNotFound, fmt.Sprintf("NetBoxMapping %q not found", key.Name), nil
		}
		return nil, "", "", "", err
	}
	var secret corev1.Secret
	ref := source.Spec.TokenSecretRef
	if err := secrets.Get(ctx, types.NamespacedName{Namespace: source.Namespace, Name: ref.Name}, &secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, "", ReasonSecretNotFound, fmt.Sprintf("Secret %q not found", ref.Name), nil
		}
		return nil, "", "", "", err
	}
	token, reason, message := secretToken(&secret, ref)
	if reason != "" {
		return nil, "", reason, message, nil
	}
	return &mapping, token, "", "", nil
}

// secretToken returns the token ref names in secret, or the reason and
// message it is unusable.
func secretToken(secret *corev1.Secret, ref netboxv1alpha1.SecretKeyReference) (string, string, string) {
	keyName := ref.Key
	if keyName == "" {
		keyName = "token"
	}
	value, ok := secret.Data[keyName]
	if !ok {
		return "", ReasonSecretKeyMissing, fmt.Sprintf("Secret %q has no key %q", ref.Name, keyName)
	}
	token := strings.TrimSpace(string(value))
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return "", ReasonTokenInvalid, fmt.Sprintf("Secret %q key %q is empty or contains whitespace", ref.Name, keyName)
	}
	return token, "", ""
}

func (r *NetBoxSourceReconciler) newReader(spec netboxv1alpha1.NetBoxSourceSpec, token string) (netbox.Reader, error) {
	cfg := readerConfig(spec, token)
	cfg.HTTPClient = r.HTTPClient
	if r.NewReader != nil {
		return r.NewReader(cfg)
	}
	return netbox.New(cfg)
}

func readerConfig(spec netboxv1alpha1.NetBoxSourceSpec, token string) netbox.Config {
	scheme := string(spec.AuthScheme)
	if scheme == "" {
		scheme = string(netboxv1alpha1.AuthSchemeBearer)
	}
	return netbox.Config{BaseURL: spec.URL, Token: token, Scheme: scheme, Limits: readLimits(spec.ReadLimits)}
}

// readLimits applies a source's overrides to the reader's defaults.
func readLimits(l *netboxv1alpha1.ReadLimits) netbox.Limits {
	limits := netbox.DefaultLimits
	if l == nil {
		return limits
	}
	if l.MaxRecordsPerCollection > 0 {
		limits.Records = int(l.MaxRecordsPerCollection)
		limits.Pages = netbox.PagesFor(limits.Records)
	}
	if l.MaxMiBPerCollection > 0 {
		limits.CollectionBytes = int64(l.MaxMiBPerCollection) << 20
	}
	if l.CollectionTimeout != nil {
		limits.CollectionTimeout = l.CollectionTimeout.Duration
	}
	return limits
}

func (r *NetBoxSourceReconciler) observeFleet(ctx context.Context, namespace string) (plan.Existing, error) {
	return observeFleet(ctx, r.Fleet, namespace)
}

func observeFleet(ctx context.Context, reader client.Reader, namespace string) (plan.Existing, error) {
	existing := plan.Existing{}
	for _, kind := range fleet.ReadKinds {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(fleet.ListGVK(kind))
		if err := reader.List(ctx, list, client.InNamespace(namespace)); err != nil {
			return nil, fmt.Errorf("listing %s: %s", kind, truncate(apiMessage(err), 200))
		}
		if list.GetContinue() != "" {
			return nil, fmt.Errorf("incomplete %s list", kind)
		}
		existing[kind] = list.Items
	}
	return existing, nil
}

// apply writes planned records in dependency order. Every write is a
// server-side apply under plan.FieldManager, never forced: a create for a
// missing record, and an update, preconditioned on the observed UID and RV, for a
// record this controller applied before. A field another manager owns is a
// conflict, which quarantines the record instead of taking the field. A write
// that fails ambiguously is counted uncertain; all further writes are skipped
// until a later reconcile re-observes Fleet.
//
// A create that lands on a record another writer made is undone by releasing
// this controller's fields. A release that fails is recorded in
// status.pendingReleases at once and retried by later reconciles.
//
// A Device Update with an interim is applied in two steps. The interim, which
// keeps the old components its existing Cables name, is applied in dependency
// order. The planned Device follows once every Cable it waits for is written.
// If one is not, the interim stays until a later reconcile writes it.
func (r *NetBoxSourceReconciler) applyGuarded(ctx context.Context, source *netboxv1alpha1.NetBoxSource, p *plan.Plan, guard func() bool) (int, int, int, map[string][]string, error) {
	logger := log.FromContext(ctx)
	created, updated := 0, 0
	// blocked contains targets whose writes were definitely rejected or skipped.
	blocked := map[string]bool{}
	var staged []stagedDevice
	interim := map[string][]string{}
	for _, kind := range fleet.WriteKinds {
		for _, c := range p.Candidates {
			if c.Kind != kind || (c.Action != plan.ActionCreate && c.Action != plan.ActionUpdate) {
				continue
			}
			depBlocked := false
			for _, dep := range c.DependsOn {
				if blocked[dep] {
					depBlocked = true
				}
			}
			if depBlocked {
				blocked[c.Key()] = true
				c.Action, c.Reason, c.Message = plan.ActionUnresolved, plan.ReasonDependencyBlocked, "a dependency was not written"
				continue
			}
			creating := c.Action == plan.ActionCreate
			if guard != nil && !guard() {
				return created, updated, 1, interim, nil
			}
			if creating && len(source.Status.PendingReleases) >= maxPendingReleases {
				blocked[c.Key()] = true
				c.Action, c.Reason, c.Message = plan.ActionUnresolved, ReasonReleasePending, "not created while status.pendingReleases is full"
				continue
			}
			obj := c.Object.DeepCopy()
			if c.Interim != nil && !creating {
				obj = c.Interim.DeepCopy()
			}
			var err error
			var foreign bool
			if creating {
				annotations := obj.GetAnnotations()
				annotations[plan.AnnotationAppliedDigest] = plan.UnconfirmedCreateDigest
				obj.SetAnnotations(annotations)
				err = r.Fleet.Apply(ctx, client.ApplyConfigurationFromUnstructured(obj), client.FieldOwner(plan.FieldManager))
				if err == nil {
					ownership := readOwnership(obj)
					if !ownership.known || !ownership.ownsDigest || obj.GetUID() == "" || obj.GetResourceVersion() == "" || obj.GetAnnotations()[plan.AnnotationAppliedDigest] != plan.UnconfirmedCreateDigest {
						c.Message = "create response did not establish ownership; no confirmation or release is authorized"
						return created, updated, 1, interim, nil
					}
					foreign = ownership.foreign
					if !foreign && !r.confirmCreate(ctx, c.Object, obj, guard) {
						c.Message = "create confirmation not verified; re-observe before any further write"
						return created, updated, 1, interim, nil
					}
				}
			} else {
				err = r.applyExisting(ctx, obj, c.ExistingUID, c.ExistingRV)
			}
			switch {
			case err == nil && creating && foreign:
				// Another writer created this name between observation and
				// apply, and the apply merged into it. Server-side apply has no
				// create-only precondition, so the write is undone instead:
				// applying an empty configuration releases every field only
				// this controller owned, leaving the record as its writer made it.
				c.Action, c.Reason = plan.ActionQuarantined, plan.ReasonNameConflict
				if releaseErr := r.release(ctx, obj); releaseErr != nil {
					c.Message = "another writer created this record while it was being applied, and releasing this controller's fields failed; the release is retried by later reconciles: " + truncate(apiMessage(releaseErr), 160)
					// Record the release before any further effect: until it
					// succeeds, the record carries this controller's labels and
					// fields, and only this entry keeps it from being adopted.
					err := r.recordPendingRelease(ctx, source, netboxv1alpha1.PendingRelease{
						Kind: kind, Namespace: obj.GetNamespace(), Name: obj.GetName(), UID: string(obj.GetUID()),
						Since: metav1.NewTime(r.now()), Message: truncate(apiMessage(releaseErr), 160),
					})
					return created, updated, 1, interim, err
				} else {
					blocked[c.Key()] = true
					c.Message = "another writer created this record while it was being applied; this controller's fields were released, and it is not adopted"
				}
				logger.Info("applied over a record another writer created", "kind", kind, "name", c.Name)
			case err == nil && creating:
				c.ExistingUID = obj.GetUID()
				c.Action, c.Reason, c.Message = actionCreated, "Created", ""
				created++
			case err == nil:
				r.traceBMCChange(ctx, source, c)
				if c.Interim != nil {
					staged = append(staged, stagedDevice{c, obj.GetResourceVersion()})
					interim[c.Key()] = waitingFor(c, nil)
					continue
				}
				c.Action, c.Reason, c.Message = actionUpdated, "Updated", ""
				updated++
			case isFieldManagerConflict(err):
				c.Action, c.Reason, c.Message = plan.ActionQuarantined, plan.ReasonApplyConflict, truncate(conflictMessage(err), 256)
				blocked[c.Key()] = true
				logger.Info("apply conflict; ownership is never forced", "kind", kind, "name", c.Name, "conflicts", conflictMessage(err))
			case !creating && (isUIDMismatch(err) || apierrors.IsConflict(err)):
				// The record was deleted or replaced after it was observed. The
				// UID precondition kept the apply off the replacement.
				c.Message = "the record changed, was replaced or deleted after it was observed; re-observed before any retry"
				return created, updated, 1, interim, nil
			case apierrors.IsInvalid(err) || apierrors.IsForbidden(err) || apierrors.IsBadRequest(err):
				// A definite rejection: nothing was written.
				reason := "Rejected"
				if strings.Contains(apiMessage(err), "immutable") {
					reason = plan.ReasonImmutableChanged
				}
				c.Action, c.Reason, c.Message = plan.ActionQuarantined, reason, truncate(apiMessage(err), 256)
				blocked[c.Key()] = true
			default:
				c.Message = "write outcome unknown: " + truncate(apiMessage(err), 200)
				logger.Info("write outcome unknown", "kind", kind, "name", c.Name)
				return created, updated, 1, interim, nil
			}
		}
	}
	finished, uncertain := r.completeStaged(ctx, p, staged, interim, guard)
	return created, updated + finished, uncertain, interim, nil
}

func (r *NetBoxSourceReconciler) traceBMCChange(ctx context.Context, source *netboxv1alpha1.NetBoxSource, c *plan.Candidate) {
	if c.BMCChange == nil {
		return
	}
	from, to := orNone(c.BMCChange.From), orNone(c.BMCChange.To)
	log.FromContext(ctx).Info("BMC endpoint changed", "kind", c.Kind, "namespace", c.Object.GetNamespace(), "name", c.Name, "source", c.Source, "from", from, "to", to)
	if r.Recorder != nil {
		r.Recorder.Eventf(source, nil, corev1.EventTypeNormal, ReasonBMCEndpointChanged, "Update",
			"Device %s/%s (NetBox %s) BMC endpoint changed from %s to %s", c.Object.GetNamespace(), c.Name, c.Source, from, to)
	}
}

func orNone(endpoint string) string {
	if endpoint == "" {
		return "none"
	}
	return endpoint
}

func (r *NetBoxSourceReconciler) recordPendingRelease(ctx context.Context, source *netboxv1alpha1.NetBoxSource, entry netboxv1alpha1.PendingRelease) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current netboxv1alpha1.NetBoxSource
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(source), &current); err != nil {
			return err
		}
		if source.UID == "" || current.UID != source.UID {
			return errors.New("cannot record pending release on a replacement source")
		}
		if slices.ContainsFunc(current.Status.PendingReleases, func(other netboxv1alpha1.PendingRelease) bool {
			return other.Kind == entry.Kind && other.Namespace == entry.Namespace && other.Name == entry.Name && other.UID == entry.UID
		}) {
			return nil
		}
		base := current.DeepCopy()
		current.Status.PendingReleases = append(current.Status.PendingReleases, entry)
		if err := r.Client.Status().Patch(ctx, &current, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
		if source.ResourceVersion == base.ResourceVersion {
			source.ResourceVersion = current.ResourceVersion
			source.Status.PendingReleases = current.Status.PendingReleases
		}
		return nil
	})
}

type stagedDevice struct {
	candidate *plan.Candidate
	version   string
}

func (r *NetBoxSourceReconciler) confirmCreate(ctx context.Context, desired, first *unstructured.Unstructured, guard func() bool) bool {
	want := desired.GetAnnotations()[plan.AnnotationAppliedDigest]
	if want == "" || want == plan.UnconfirmedCreateDigest || (guard != nil && !guard()) {
		return false
	}
	confirmed := desired.DeepCopy()
	err := r.applyExisting(ctx, confirmed, first.GetUID(), first.GetResourceVersion())
	if apierrors.IsConflict(err) && !isFieldManagerConflict(err) {
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(first.GroupVersionKind())
		if r.Fleet.Get(ctx, client.ObjectKeyFromObject(first), live) != nil || !onlyStatusChanged(first, live) || (guard != nil && !guard()) {
			return false
		}
		confirmed = desired.DeepCopy()
		err = r.applyExisting(ctx, confirmed, first.GetUID(), live.GetResourceVersion())
	}
	return err == nil && confirmed.GetAnnotations()[plan.AnnotationAppliedDigest] == want && readOwnership(confirmed).ownsDigest
}

func onlyStatusChanged(first, live *unstructured.Unstructured) bool {
	ownership := readOwnership(live)
	if live.GetUID() != first.GetUID() || live.GetResourceVersion() == "" || live.GetResourceVersion() == first.GetResourceVersion() || live.GetAnnotations()[plan.AnnotationAppliedDigest] != plan.UnconfirmedCreateDigest || !ownership.ownsDigest || ownership.foreign {
		return false
	}
	normalize := func(obj *unstructured.Unstructured) (map[string]any, []any) {
		copy := obj.DeepCopy()
		copy.SetResourceVersion("")
		delete(copy.Object, "status")
		metadata := copy.Object["metadata"].(map[string]any)
		var status, other []any
		for _, value := range metadata["managedFields"].([]any) {
			if value.(map[string]any)["subresource"] == "status" {
				status = append(status, value)
			} else {
				other = append(other, value)
			}
		}
		metadata["managedFields"] = other
		return copy.Object, status
	}
	before, beforeStatus := normalize(first)
	after, afterStatus := normalize(live)
	return len(afterStatus) > 0 && reflect.DeepEqual(before, after) && (!reflect.DeepEqual(beforeStatus, afterStatus) || !reflect.DeepEqual(first.Object["status"], live.Object["status"]))
}

func (r *NetBoxSourceReconciler) applyExisting(ctx context.Context, obj *unstructured.Unstructured, uid types.UID, version string) error {
	if uid == "" || version == "" {
		return errors.New("missing observed UID or resourceVersion")
	}
	obj.SetUID(uid)
	obj.SetResourceVersion(version)
	if err := r.Fleet.Apply(ctx, client.ApplyConfigurationFromUnstructured(obj), client.FieldOwner(plan.FieldManager)); err != nil {
		return err
	}
	if obj.GetUID() != uid || obj.GetResourceVersion() == "" {
		return errors.New("apply response did not confirm the expected UID and resourceVersion")
	}
	return nil
}

// completeStaged applies the planned Device of each interim that was written,
// once every Cable it waits for is written. It returns completed and uncertain
// final writes; interim tracks confirmed intermediate writes not yet finalized.
func (r *NetBoxSourceReconciler) completeStaged(ctx context.Context, p *plan.Plan, staged []stagedDevice, interim map[string][]string, guard func() bool) (int, int) {
	byKey := map[string]*plan.Candidate{}
	for _, c := range p.Candidates {
		byKey[c.Key()] = c
	}
	finished := 0
	for _, device := range staged {
		c := device.candidate
		if waiting := waitingFor(c, byKey); len(waiting) > 0 {
			c.Message = "keeps the old components that " + fleet.KindCable + "/" + waiting[0] + " still names until that Cable is written"
			interim[c.Key()] = waiting
			continue
		}
		obj := c.Object.DeepCopy()
		if guard != nil && !guard() {
			return finished, 1
		}
		err := r.applyExisting(ctx, obj, c.ExistingUID, device.version)
		switch {
		case err == nil:
			c.Action, c.Reason, c.Message = actionUpdated, "Updated", ""
			delete(interim, c.Key())
			finished++
			continue
		case isFieldManagerConflict(err):
			c.Action, c.Reason, c.Message = plan.ActionQuarantined, plan.ReasonApplyConflict, truncate(conflictMessage(err), 256)
		case !isUIDMismatch(err) && (apierrors.IsInvalid(err) || apierrors.IsForbidden(err) || apierrors.IsBadRequest(err)):
			c.Action, c.Reason, c.Message = plan.ActionQuarantined, "Rejected", truncate(apiMessage(err), 256)
		default:
			c.Message = "the interim components were written and removing them has an unknown outcome: " + truncate(apiMessage(err), 160)
			delete(interim, c.Key())
			return finished, 1
		}
		// The interim landed and the planned Device did not.
		interim[c.Key()] = nil
	}
	return finished, 0
}

// waitingFor returns the names of the Cables a staged Device waits for whose
// rewrite did not land, or every Cable it waits for when byKey is nil.
func waitingFor(c *plan.Candidate, byKey map[string]*plan.Candidate) []string {
	var out []string
	for _, key := range c.Holders {
		if h := byKey[key]; byKey == nil || h == nil || h.Action != actionUpdated {
			out = append(out, strings.TrimPrefix(key, fleet.KindCable+"/"))
		}
	}
	return out
}

// retryReleases retries each release in status.pendingReleases when write is
// true, and returns the records the plan must hold this reconcile: every
// pending entry in the target namespace, including one released now, since
// the Fleet observation was read before the release. An entry is dropped once
// its record is released, gone, replaced by a record with another UID, or
// holds nothing this controller applied. Observe mode writes nothing, so its
// entries wait for Create mode.
func (r *NetBoxSourceReconciler) retryReleases(ctx context.Context, source *netboxv1alpha1.NetBoxSource, write bool, guard func() bool) (map[string]string, bool) {
	logger := log.FromContext(ctx)
	held := map[string]string{}
	var pending []netboxv1alpha1.PendingRelease
	stopped := false
	for _, entry := range source.Status.PendingReleases {
		if stopped {
			pending = append(pending, entry)
			if entry.Namespace == source.Spec.Target.Namespace {
				held[entry.Kind+"/"+entry.Name] = "pending release; not attempted after an uncertain release"
			}
			continue
		}
		message := "another writer created this record while it was being applied; this controller's fields were released on a later reconcile, and it is not adopted"
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(fleet.GVK(entry.Kind))
		err := r.Fleet.Get(ctx, client.ObjectKey{Namespace: entry.Namespace, Name: entry.Name}, obj)
		ownership := readOwnership(obj)
		keep := false
		switch {
		case apierrors.IsNotFound(err) || (err == nil && entry.UID != "" && obj.GetUID() != "" && string(obj.GetUID()) != entry.UID):
			logger.Info("pending release dropped: the record is gone or replaced", "kind", entry.Kind, "name", entry.Name)
			message = "the record this controller had yet to release was deleted or replaced; it is re-observed before anything is written"
		case err != nil:
			keep, entry.Message = true, "reading the record failed: "+truncate(apiMessage(err), 160)
			stopped = true
		case entry.UID == "" || obj.GetUID() == "" || obj.GetResourceVersion() == "" || !ownership.known:
			keep, stopped, entry.Message = true, true, "read did not establish UID, resourceVersion and managed field ownership"
		case !ownership.ours:
			logger.Info("pending release dropped: this controller owns nothing on the record", "kind", entry.Kind, "name", entry.Name)
		case !write:
			keep = true
		case guard != nil && !guard():
			keep, stopped, entry.Message = true, true, "shared write authority changed"
		default:
			if err := r.release(ctx, obj); err != nil {
				keep, entry.Message = true, truncate(apiMessage(err), 160)
				stopped = true
			} else {
				logger.Info("released this controller's fields on a record another writer created", "kind", entry.Kind, "name", entry.Name)
			}
		}
		if keep {
			pending = append(pending, entry)
			message = "another writer created this record while it was being applied, and this controller's fields on it are not yet released; it is not adopted, and the release is retried on every Create-mode reconcile: " + entry.Message
		}
		if entry.Namespace == source.Spec.Target.Namespace {
			held[entry.Kind+"/"+entry.Name] = message
		}
	}
	source.Status.PendingReleases = pending
	return held, stopped
}

// release applies an empty configuration as plan.FieldManager to the record
// it just wrote, preconditioned on its UID and RV, so server-side apply removes every
// field only this controller owned. Fields another writer also owns stay theirs.
func (r *NetBoxSourceReconciler) release(ctx context.Context, written *unstructured.Unstructured) error {
	empty := &unstructured.Unstructured{}
	empty.SetGroupVersionKind(written.GroupVersionKind())
	empty.SetNamespace(written.GetNamespace())
	empty.SetName(written.GetName())
	return r.applyExisting(ctx, empty, written.GetUID(), written.GetResourceVersion())
}

// isUIDMismatch reports a rejected UID precondition: the record is gone, or
// another record now has its name.
func isUIDMismatch(err error) bool {
	if err == nil {
		return false
	}
	message := apiMessage(err)
	return (apierrors.IsConflict(err) && strings.Contains(message, "uid mismatch")) ||
		(apierrors.IsInvalid(err) && strings.Contains(message, "metadata.uid"))
}

type fieldOwnership struct {
	known, ours, foreign, ownsDigest bool
}

func readOwnership(obj *unstructured.Unstructured) fieldOwnership {
	var result fieldOwnership
	raw, _, _ := unstructured.NestedFieldNoCopy(obj.Object, "metadata", "managedFields")
	entries, _ := raw.([]any)
	for _, value := range entries {
		entry, _ := value.(map[string]any)
		manager, _ := entry["manager"].(string)
		version, _ := entry["apiVersion"].(string)
		subresource, present := entry["subresource"]
		_, validSubresource := subresource.(string)
		tree, _ := entry["fieldsV1"].(map[string]any)
		if manager == "" || version == "" || (entry["operation"] != "Apply" && entry["operation"] != "Update") || (present && !validSubresource) || entry["fieldsType"] != "FieldsV1" || !validFieldTree(tree) {
			return fieldOwnership{}
		}
		result.known = true
		if subresource == "status" {
			continue
		}
		if manager != plan.FieldManager {
			result.foreign = true
		} else if entry["operation"] == "Apply" && (!present || subresource == "") {
			result.ours = true
			_, owns, _ := unstructured.NestedFieldNoCopy(tree, "f:metadata", "f:annotations", "f:"+plan.AnnotationAppliedDigest)
			result.ownsDigest = result.ownsDigest || owns
		}
	}
	return result
}

func validFieldTree(tree map[string]any) bool {
	if len(tree) == 0 {
		return false
	}
	for key, value := range tree {
		child, ok := value.(map[string]any)
		if !ok || (len(child) > 0 && (key == "." || !validFieldTree(child))) {
			return false
		}
		if key != "." {
			if _, err := fieldpath.DeserializePathElement(key); err != nil {
				return false
			}
		}
	}
	return true
}

func isFieldManagerConflict(err error) bool {
	var status apierrors.APIStatus
	if !apierrors.IsConflict(err) || !errors.As(err, &status) || status.Status().Details == nil {
		return false
	}
	for _, cause := range status.Status().Details.Causes {
		if cause.Type == metav1.CauseTypeFieldManagerConflict {
			return true
		}
	}
	return false
}

// conflictMessage names each conflicting manager and field path.
func conflictMessage(err error) string {
	var status apierrors.APIStatus
	if !errors.As(err, &status) || status.Status().Details == nil {
		return "apply conflict"
	}
	var parts []string
	for _, cause := range status.Status().Details.Causes {
		if cause.Type == metav1.CauseTypeFieldManagerConflict {
			parts = append(parts, cause.Field+" ("+cause.Message+")")
		}
	}
	return "fields owned by another manager; ownership is never forced: " + strings.Join(parts, "; ")
}

// actionCreated and actionUpdated mark candidates written in this reconcile.
const (
	actionCreated plan.Action = "Created"
	actionUpdated plan.Action = "Updated"
)

func apiMessage(err error) string {
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		return status.Status().Message
	}
	return "request failed"
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// logPlan logs every planned target and source record. Status holds at most
// maxStatusRecords rows; the log is where a whole plan can be reviewed. It
// carries the same fields as status, never serials or tokens.
func logPlan(logger logr.Logger, p *plan.Plan) {
	for _, c := range p.Candidates {
		logger.Info("planned record", "source", c.Source, "target", c.Key(), "action", c.Action, "reason", c.Reason, "message", c.Message)
	}
	for _, rec := range append(append([]plan.Record{}, p.Records...), p.Retained...) {
		logger.Info("planned record", "source", rec.Source, "action", rec.State, "reason", rec.Reason, "message", truncate(rec.Message, 256))
	}
}

// summarize writes plan counts and the bounded record list to status.
func (r *NetBoxSourceReconciler) summarize(source *netboxv1alpha1.NetBoxSource, p *plan.Plan) {
	summary := &netboxv1alpha1.PlanSummary{}
	var rows []netboxv1alpha1.RecordStatus
	for _, c := range p.Candidates {
		row := netboxv1alpha1.RecordStatus{Source: c.Source, Target: c.Key(), Reason: c.Reason, Message: c.Message}
		switch c.Action {
		case plan.ActionCreate:
			summary.Create++
			row.State = netboxv1alpha1.RecordStateCreate
		case actionCreated:
			summary.Created++
			row.State = netboxv1alpha1.RecordStateCreated
		case plan.ActionUpdate:
			summary.Update++
			row.State = netboxv1alpha1.RecordStateUpdate
		case actionUpdated:
			summary.Updated++
			row.State = netboxv1alpha1.RecordStateUpdated
		case plan.ActionUnchanged:
			summary.Unchanged++
			row.State = netboxv1alpha1.RecordStateUnchanged
		case plan.ActionQuarantined:
			summary.Quarantined++
			row.State = netboxv1alpha1.RecordStateQuarantined
		default:
			summary.Unresolved++
			row.State = netboxv1alpha1.RecordStateUnresolved
		}
		rows = append(rows, row)
	}
	for _, rec := range append(append([]plan.Record{}, p.Records...), p.Retained...) {
		switch rec.State {
		case netboxv1alpha1.RecordStateExcluded:
			summary.Excluded++
		case netboxv1alpha1.RecordStateUnsupported:
			summary.Unsupported++
		case netboxv1alpha1.RecordStateRetainedMissingSource:
			summary.RetainedMissingSource++
		default:
			summary.Unresolved++
		}
		rows = append(rows, netboxv1alpha1.RecordStatus{Source: rec.Source, State: rec.State, Reason: rec.Reason, Message: truncate(rec.Message, 256)})
	}
	priority := map[netboxv1alpha1.RecordState]int{
		netboxv1alpha1.RecordStateQuarantined: 0, netboxv1alpha1.RecordStateUnresolved: 1,
		netboxv1alpha1.RecordStateUnsupported: 2, netboxv1alpha1.RecordStateRetainedMissingSource: 3,
		netboxv1alpha1.RecordStateCreate: 4, netboxv1alpha1.RecordStateUpdate: 4,
		netboxv1alpha1.RecordStateCreated: 5, netboxv1alpha1.RecordStateUpdated: 5,
		netboxv1alpha1.RecordStateExcluded: 6, netboxv1alpha1.RecordStateUnchanged: 7,
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if priority[rows[i].State] != priority[rows[j].State] {
			return priority[rows[i].State] < priority[rows[j].State]
		}
		return rows[i].Target+rows[i].Source < rows[j].Target+rows[j].Source
	})
	source.Status.RecordsTruncated = len(rows) > maxStatusRecords
	if len(rows) > maxStatusRecords {
		rows = rows[:maxStatusRecords]
	}
	source.Status.Plan = summary
	source.Status.Records = rows
}

func (r *NetBoxSourceReconciler) updateStatus(ctx context.Context, source *netboxv1alpha1.NetBoxSource) error {
	if err := r.Client.Status().Update(ctx, source); err != nil {
		return fmt.Errorf("updating status: %w", err)
	}
	return nil
}

// SetupWithManager sets up the controller with the Manager. It watches
// NetBoxMappings and token Secrets and requeues the sources that reference
// them. Secrets are watched as metadata only, through the cache CacheOptions
// configures, so no token is ever cached; the reconciler reads the token with
// an uncached get.
func (r *NetBoxSourceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	indexer := mgr.GetFieldIndexer()
	if err := indexer.IndexField(context.Background(), &netboxv1alpha1.NetBoxSource{}, mappingIndex,
		func(obj client.Object) []string {
			return []string{obj.(*netboxv1alpha1.NetBoxSource).Spec.MappingRef.Name}
		}); err != nil {
		return err
	}
	if err := indexer.IndexField(context.Background(), &netboxv1alpha1.NetBoxSource{}, secretIndex,
		func(obj client.Object) []string {
			return []string{obj.(*netboxv1alpha1.NetBoxSource).Spec.TokenSecretRef.Name}
		}); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("netboxsource").
		// Status writes do not trigger reads; only spec changes, mappings and
		// requeues do.
		For(&netboxv1alpha1.NetBoxSource{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&netboxv1alpha1.NetBoxMapping{}, handler.EnqueueRequestsFromMapFunc(r.sourcesForMapping)).
		// Resyncs carry no change, so only a new resource version enqueues.
		WatchesMetadata(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.sourcesForSecret),
			builder.WithPredicates(predicate.ResourceVersionChangedPredicate{})).
		WithOptions(controller.Options{
			RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](failureBaseDelay, failureMaxDelay),
		}).
		Complete(r)
}

func (r *NetBoxSourceReconciler) sourcesForMapping(ctx context.Context, obj client.Object) []reconcile.Request {
	var requests []reconcile.Request
	for _, s := range r.sourcesReferencing(ctx, mappingIndex, obj) {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&s)})
	}
	return requests
}

// sourcesForSecret returns the sources that name the Secret, except those
// whose last reconcile, of their current generation, resolved the token the
// Secret now holds: a change to the Secret's metadata alone reads nothing from
// NetBox. The token is read with an uncached get, only when a source names
// the Secret. A Secret that cannot be read enqueues every source naming it.
func (r *NetBoxSourceReconciler) sourcesForSecret(ctx context.Context, obj client.Object) []reconcile.Request {
	sources := r.sourcesReferencing(ctx, secretIndex, obj)
	if len(sources) == 0 {
		return nil
	}
	var secret corev1.Secret
	err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(obj), &secret)
	var requests []reconcile.Request
	for i := range sources {
		key := client.ObjectKeyFromObject(&sources[i])
		if err == nil {
			if token, reason, _ := secretToken(&secret, sources[i].Spec.TokenSecretRef); reason == "" && r.tokenUnchanged(key, sources[i].Generation, token) {
				continue
			}
		}
		requests = append(requests, reconcile.Request{NamespacedName: key})
	}
	return requests
}

// sourcesReferencing returns the sources in obj's namespace whose index field
// names obj.
func (r *NetBoxSourceReconciler) sourcesReferencing(ctx context.Context, index string, obj client.Object) []netboxv1alpha1.NetBoxSource {
	var sources netboxv1alpha1.NetBoxSourceList
	if err := r.Client.List(ctx, &sources, client.InNamespace(obj.GetNamespace()), client.MatchingFields{index: obj.GetName()}); err != nil {
		return nil
	}
	return sources.Items
}

// CacheOptions returns the manager cache options. A non-empty namespace scopes
// the whole cache, including the Secret metadata watch, to that namespace.
// Secrets are cached as metadata only, and every annotation is dropped before
// caching: a Secret applied with kubectl carries its data in the
// last-applied-configuration annotation. Secret data that ever reaches the
// cache is dropped too, so the cache never holds a token.
func CacheOptions(namespace string) cache.Options {
	var opts cache.Options
	if namespace != "" {
		opts.DefaultNamespaces = map[string]cache.Config{namespace: {}}
	}
	opts.ByObject = map[client.Object]cache.ByObject{
		&corev1.Secret{}: {Transform: stripSecret},
	}
	return opts
}

// stripSecret keeps only what the Secret watch needs: the name, namespace,
// UID and resource version.
func stripSecret(in any) (any, error) {
	if secret, ok := in.(*corev1.Secret); ok {
		secret.Data, secret.StringData = nil, nil
	}
	if obj, err := apimeta.Accessor(in); err == nil {
		obj.SetAnnotations(nil)
		obj.SetLabels(nil)
		obj.SetManagedFields(nil)
	}
	return in, nil
}
