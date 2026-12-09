package controller

import (
	"context"
	"encoding/hex"
	"errors"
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
		len(pins.Sites) == 2 && pins.Sites[0] > 0 && pins.Sites[1] > 0 && pins.Sites[0] != pins.Sites[1] &&
		len(source.Spec.Scope.SiteIDs) == 2 && slices.Contains(source.Spec.Scope.SiteIDs, pins.Sites[0]) && slices.Contains(source.Spec.Scope.SiteIDs, pins.Sites[1])
}

type ObserveSummary struct{ Creates, Updates, Unchanged, Quarantined, Unresolved, NonCandidates, Retained int }

func ObserveShared(ctx context.Context, local, remote client.Reader, pins ObservePins) (ObserveSummary, error) {
	return observeShared(ctx, local, remote, pins, nil)
}

func observeShared(ctx context.Context, local, remote client.Reader, pins ObservePins, transport *http.Client) (ObserveSummary, error) {
	observation, err := readShared(ctx, local, remote, pins, transport, nil)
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

func readShared(ctx context.Context, local, remote client.Reader, pins ObservePins, transport *http.Client, manager *NetBoxSourceReconciler) (*sharedObservation, error) {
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
	var bmcInterfaceNames []string
	if mapping.Spec.BMC != nil {
		bmcInterfaceNames = mapping.Spec.BMC.InterfaceNames
	}
	snapshot, err := reader.ObserveTwoSites(ctx, pins.Sites, pins.Schema, bmcInterfaceNames, time.Now())
	if manager != nil && errors.Is(err, netbox.ErrCredentialsRejected) {
		manager.rememberRejected(pins.Source, source.Generation, token, max(rejectedCredentialsInterval, interval(source)))
		return nil, netbox.ErrCredentialsRejected
	}
	if err != nil {
		return nil, errors.New("two-site source observation incomplete")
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
	return &sharedObservation{plan.Input{SharedOrdinaryCreates: true, System: pins.System, Namespace: pins.Target, Snapshot: snapshot, Mapping: mapping.Spec, Existing: existing, Held: held}, &fresh, mapping}, nil
}
