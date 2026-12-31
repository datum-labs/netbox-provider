package controller

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	api "go.miloapis.com/netbox-provider/api/v1alpha1"
	"go.miloapis.com/netbox-provider/internal/netbox"
	"go.miloapis.com/netbox-provider/internal/plan"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type ObservePins struct {
	Source                                     client.ObjectKey
	UID, System, URL, Target, Revision, Schema string
	Sites                                      []int64
}

func (pins ObservePins) matches(source *api.NetBoxSource) bool {
	digest, err := hex.DecodeString(pins.Schema)
	return err == nil && len(digest) == 32 && pins.Source.Namespace != "" && pins.Source.Name != "" &&
		pins.UID != "" && pins.UID == string(source.UID) && pins.System != "" && pins.System == source.Spec.SourceID &&
		pins.URL != "" && pins.URL == source.Spec.URL && pins.Target != "" && pins.Target == source.Spec.Target.Namespace &&
		pins.Revision != "" && source.DeletionTimestamp == nil && !source.Spec.Suspend && source.Spec.Mode == api.SourceModeCreate && source.Spec.Target.Writer == api.FleetWriterOperator &&
		pins.sitesMatch(source.Spec.Scope.SiteIDs)
}

// sitesMatch reports whether the pinned sites are a valid list and exactly the
// sites of scope, in any order. A site in only one of the two is a mismatch:
// a scope that gained a site was not reviewed, and a pin the scope lacks would
// read outside it.
func (pins ObservePins) sitesMatch(scope []int64) bool {
	if !netbox.ValidPinnedSites(pins.Sites) || len(scope) != len(pins.Sites) {
		return false
	}
	for _, site := range pins.Sites {
		if !slices.Contains(scope, site) {
			return false
		}
	}
	return true
}

type ObserveSummary struct{ Creates, Updates, Unchanged, Quarantined, Unresolved, NonCandidates, Retained int }

// ObserveShared plans the pinned sites as the shared write would, without
// writing. It reads the served schema as the write does, so it plans Device
// addresses exactly when the write would, and fails where the write would
// hold for an unqualified DeviceClaim schema.
func ObserveShared(ctx context.Context, local, remote client.Reader, pins ObservePins, schema ClaimSchemaChecker) (ObserveSummary, error) {
	return observeShared(ctx, local, remote, pins, nil, schema)
}

func observeShared(ctx context.Context, local, remote client.Reader, pins ObservePins, transport *http.Client, schema ClaimSchemaChecker) (ObserveSummary, error) {
	addresses, err := checkWriteSchema(ctx, schema)
	if err != nil {
		return ObserveSummary{}, fmt.Errorf("no Fleet writes until Fleet serves the DeviceClaim this release writes: %w", err)
	}
	observation, err := readShared(ctx, local, remote, pins, transport, nil, addresses)
	if err != nil {
		return ObserveSummary{}, err
	}
	result := plan.Build(observation.input)
	return ObserveSummary{Creates: result.Count(plan.ActionCreate), Updates: result.Count(plan.ActionUpdate), Unchanged: result.Count(plan.ActionUnchanged), Quarantined: result.Count(plan.ActionQuarantined), Unresolved: result.Count(plan.ActionUnresolved), NonCandidates: len(result.Records), Retained: len(result.Retained)}, nil
}

type sharedObservation struct {
	input   plan.Input
	source  *api.NetBoxSource
	mapping *api.NetBoxMapping
}

// readShared reads one pinned-site observation. addresses is what
// checkWriteSchema reported: whether Fleet serves Device.spec.addresses.
func readShared(ctx context.Context, local, remote client.Reader, pins ObservePins, transport *http.Client, manager *NetBoxSourceReconciler, addresses bool) (*sharedObservation, error) {
	var source api.NetBoxSource
	if local.Get(ctx, pins.Source, &source) != nil || !pins.matches(&source) {
		return nil, errors.New("source unavailable or outside pinned scope")
	}
	mapping, token, reason, _, err := resolve(ctx, local, local, &source)
	if err != nil || reason != "" || mapping.DeletionTimestamp != nil || mapping.Spec.Revision != pins.Revision {
		return nil, errors.New("mapping or credentials unqualified")
	}
	for _, site := range pins.Sites {
		if !slices.ContainsFunc(mapping.Spec.Facilities, func(entry api.FacilityMapping) bool {
			return entry.SourceType == api.PremisesSourceSite && entry.SourceID == site && entry.FacilityRef.Name != ""
		}) {
			return nil, errors.New("missing site mapping")
		}
	}
	cfg := readerConfig(source.Spec, token)
	if manager != nil {
		manager.rememberUsed(pins.Source, source.Generation, token)
		if manager.rejectedFor(pins.Source, source.Generation, token) > 0 {
			return nil, netbox.ErrCredentialsRejected
		}
	}
	cfg.HTTPClient = transport
	reader, err := netbox.New(cfg)
	if err != nil {
		return nil, errors.New("source configuration invalid")
	}
	var interfaces netbox.Addresses
	if mapping.Spec.BMC != nil {
		interfaces = netbox.Addresses{BMCInterfaceNames: mapping.Spec.BMC.InterfaceNames, HostRoles: mapping.Spec.BMC.RoleSlugs}
	}
	snapshot, err := reader.ObserveSites(ctx, pins.Sites, pins.Schema, interfaces, time.Now())
	if manager != nil && errors.Is(err, netbox.ErrCredentialsRejected) {
		manager.rememberRejected(pins.Source, source.Generation, token, max(rejectedCredentialsInterval, interval(source)))
		return nil, netbox.ErrCredentialsRejected
	}
	if err != nil {
		return nil, errors.New("pinned-site source observation incomplete")
	}
	existing, err := observeFleet(ctx, remote, pins.Target)
	if err != nil {
		return nil, errors.New("incomplete Fleet observation")
	}
	var fresh api.NetBoxSource
	var mappingNow api.NetBoxMapping
	if local.Get(ctx, pins.Source, &fresh) != nil || fresh.UID != source.UID || fresh.Generation != source.Generation || fresh.DeletionTimestamp != nil || local.Get(ctx, client.ObjectKeyFromObject(mapping), &mappingNow) != nil || mappingNow.ResourceVersion != mapping.ResourceVersion {
		return nil, errors.New("source or mapping changed during observation")
	}
	held := map[string]string{}
	for _, entry := range slices.Concat(source.Status.PendingReleases, fresh.Status.PendingReleases) {
		if entry.Namespace == pins.Target {
			held[entry.Kind+"/"+entry.Name] = "pending release"
		}
	}
	// The source's reserved names name the records not yet observed, so an
	// observation previews the names a write would use.
	reserved := plan.Unobserved(reservations(fresh.Status.ReservedNames), pins.System, existing)
	return &sharedObservation{plan.Input{SharedOrdinaryCreates: true, System: pins.System, Namespace: pins.Target, Snapshot: snapshot, Mapping: mapping.Spec, Existing: existing, Held: held, Reserved: reserved, DeviceAddresses: addresses}, &fresh, mapping}, nil
}
