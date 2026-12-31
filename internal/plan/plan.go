// SPDX-License-Identifier: AGPL-3.0-only

// Package plan turns a NetBox snapshot, a reviewed mapping, and the existing
// Fleet records into an additive plan.
//
// Build is a pure function. Each target is created, updated in the fields
// this controller owns, already present and equal, or blocked with a reason.
// Records are written by server-side apply under FieldManager, so a record is
// only ever updated in fields this controller applied. The plan never adopts a
// record it did not apply, changes an immutable field, or deletes anything.
package plan

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	netboxv1alpha1 "go.miloapis.com/netbox-provider/api/v1alpha1"
	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/netbox"
)

// Reasons are stable CamelCase causes reported in status.
const (
	ReasonNew                   = "New"
	ReasonUnchanged             = "Unchanged"
	ReasonNameConflict          = "NameConflict"
	ReasonOwnedFieldsChanged    = "OwnedFieldsChanged"
	ReasonNotApplyOwned         = "NotApplyOwned"
	ReasonImmutableChanged      = "ImmutableChanged"
	ReasonApplyConflict         = "ApplyConflict"
	ReasonExistingDeleting      = "ExistingDeleting"
	ReasonSourceAlreadyRecorded = "SourceAlreadyRecorded"
	ReasonIdentityCollision     = "IdentityCollision"
	ReasonDependencyBlocked     = "DependencyBlocked"
	ReasonPremisesUnmapped      = "PremisesUnmapped"
	ReasonFacilityUnavailable   = "FacilityUnavailable"
	ReasonMappedSourceAbsent    = "MappedSourceAbsent"
	ReasonDeviceUnmapped        = "DeviceUnmapped"
	ReasonExcludedByMapping     = "ExcludedByMapping"
	ReasonExcludedByRole        = "ExcludedByRole"
	ReasonDeviceTypeAbsent      = "DeviceTypeAbsent"
	ReasonDeviceTypeUnavailable = "DeviceTypeUnavailable"
	ReasonModelAbsent           = "ModelAbsent"
	ReasonRackAbsent            = "RackAbsent"
	ReasonFieldTooLong          = "FieldTooLong"
	ReasonMissingSource         = "MissingFromSnapshot"
	ReasonIdentityUnavailable   = "IdentityUnavailable"
	ReasonAwaitingIdentity      = "AwaitingIdentity"
)

// Fixed reasons written with Fleet's unidentified-device marker. They describe
// the source's evidence and never name a host.
const (
	UnidentifiedNoSerial         = "no serial recorded in the inventory source"
	UnidentifiedSerialUnreviewed = "the inventory source's serial is not a reviewed chassis serial"
)

// Source record types: the NetBox collection paths, used in this
// controller's correlation labels.
const (
	TypeRack   = netbox.CollectionRacks
	TypeDevice = netbox.CollectionDevices
)

// Action is what happens to a planned target.
type Action string

// Actions. Create and Update are the only actions with an effect; both are a
// server-side apply.
const (
	ActionCreate      Action = "Create"
	ActionUpdate      Action = "Update"
	ActionUnchanged   Action = "Unchanged"
	ActionQuarantined Action = "Quarantined"
	ActionUnresolved  Action = "Unresolved"
)

// Candidate is one planned Fleet record.
type Candidate struct {
	Kind      string
	Name      string
	Source    string
	Object    *unstructured.Unstructured
	Action    Action
	Reason    string
	Message   string
	DependsOn []string
	// ExistingUID and ExistingRV bind an Update to the exact observation.
	ExistingUID types.UID
	ExistingRV  string
	// Interim, when set, is applied before Object. It is a Device Update that
	// keeps the components whose IDs Object drops while existing Cables in
	// Holders still name them. Object is applied only after every holder is
	// written, so no Cable names a component its Device no longer has.
	Interim *unstructured.Unstructured
	// Holders are the Kind/name keys of the Cable Updates Object waits for.
	Holders   []string
	BMCChange *EndpointChange
	// label is the record's NetBox name for messages and Cable display names,
	// also for a Device, which carries no display name of its own.
	label string
}

type EndpointChange struct {
	From, To string
}

// FieldManager is the server-side apply field manager of every write.
const FieldManager = "netbox-provider"

// Key is Kind/name.
func (c *Candidate) Key() string { return c.Kind + "/" + c.Name }

// Record is a source record that produced no candidate.
type Record struct {
	Source  string
	State   netboxv1alpha1.RecordState
	Reason  string
	Message string
}

// Existing holds the Fleet records of the target namespace, by kind. Every
// listed kind must be complete; a partial list must not reach Build.
type Existing map[string][]unstructured.Unstructured

// Input is everything Build reads.
type Input struct {
	SharedOrdinaryCreates bool
	// System is the opaque source identifier (NetBoxSource.spec.sourceID).
	System    string
	Namespace string
	Snapshot  *netbox.Snapshot
	Mapping   netboxv1alpha1.NetBoxMappingSpec
	Existing  Existing
	// Held maps Kind/name to why the existing record must not be written or
	// adopted, such as a release this controller has yet to complete. A held
	// candidate is Quarantined/NameConflict with that message.
	Held map[string]string
	// Reserved are the names reserved earlier for records not yet observed,
	// from NetBoxSource status. A record without an existing record carrying
	// its labels takes its reserved name before a new one is minted.
	Reserved []Reservation
	// NewName mints a new record name; nil uses fleet.NewID. Build is
	// deterministic given NewName.
	NewName func() string
	// ReservationLimit, when positive, bounds Reserved plus the names this
	// plan mints for creates. A create beyond it is deferred.
	ReservationLimit int
	// DeviceAddresses says Fleet serves Device.spec.addresses. Without it no
	// addresses are planned: Fleet refuses an apply that sets a field it does
	// not serve, so the server's Device would not be written at all.
	DeviceAddresses bool
}

// Plan is the result of Build.
type Plan struct {
	Candidates []*Candidate
	Records    []Record
	// Retained lists existing records from this source that the snapshot
	// no longer contains. They are retained, never deleted.
	Retained []Record
	// Minted lists the names this plan minted for the records it creates. They
	// must be reserved, in the same status write, before any Fleet write.
	Minted []Reservation
	// Provisional lists the names minted for candidates this plan does not
	// create. They are not reserved, and a later plan may name the record
	// otherwise.
	Provisional []Reservation
}

// Count returns the number of candidates with an action.
func (p *Plan) Count(action Action) int {
	n := 0
	for _, c := range p.Candidates {
		if c.Action == action {
			n++
		}
	}
	return n
}

type builder struct {
	in         Input
	plan       *Plan
	facilities map[string]*unstructured.Unstructured
	byKey      map[string]*Candidate
	rackByID   map[int64]*Candidate
	feedByID   map[int64]*Candidate
	deviceByID map[int64]*Candidate
	parts      map[int64]*deviceParts
	bmcRoles   map[string]bool
	// manufacturerByID and deviceTypeByID are the catalog candidates by NetBox
	// ID; canonical maps a planned Manufacturer's name to its canonicalName.
	manufacturerByID map[int64]*Candidate
	deviceTypeByID   map[int64]*Candidate
	canonical        map[string]string
	// deviceTypeOf is each Device and DeviceClaim candidate's NetBox device
	// type; claimDevice names the Device each claim is for; rebound marks
	// Devices whose NetBox type no longer matches their deviceTypeRef.
	deviceTypeOf map[*Candidate]int64
	claimDevice  map[*Candidate]string
	// standing holds the keys of claims that exist in Fleet but cannot be
	// written for their DeviceType. Their stored claim still stands for an
	// existing Device, whose other updates are not blocked by it.
	standing map[string]bool
	rebound  map[*Candidate]bool
	bmcVRFs  map[int64]bool
	// bmcInterfaceIPs holds, per device, the address records on the
	// interfaces the mapping names as BMC ports.
	bmcInterfaceIPs map[int64][]netbox.IPAddress
	// bmcInterfaces maps each interface the mapping names as a BMC port to
	// its device, and interfaces holds every interface record by ID.
	bmcInterfaces map[int64]int64
	interfaces    map[int64]netbox.Component
	ips           map[int64]netbox.IPAddress
	components    map[string]owned
	logical       map[string]bool
	// lanes are the breakout lane interfaces, by source key, and brokenOut
	// the ports with a cable on one of their lanes; see breakout.go.
	lanes     map[string]breakout
	brokenOut map[string]bool
	premises  map[netboxv1alpha1.PremisesSourceType]map[int64]string
	sourceAt  string
	// labelled maps Kind/qualified source key to the existing records of the
	// kind carrying it, sorted; reserved maps Kind/source key to its reserved
	// name; used holds every Kind/name taken; names memoizes resolutions; and
	// mintedFor holds the reservation of each Kind/name minted here.
	labelled  map[string][]string
	reserved  map[string]string
	used      map[string]bool
	names     map[string]resolution
	mintedFor map[string]Reservation
	// hostCandidates and hostInvalid hold, per server, the address records
	// that may be its host addresses and those that are not valid ones,
	// hostManagement the addresses left out as another device's management
	// address, and hostServers counts the servers each IP is recorded on,
	// from every record before any is left out; see hostAddressCandidates.
	hostCandidates map[int64][]hostCandidate
	hostInvalid    map[int64][]string
	hostManagement map[int64][]string
	hostServers    map[netip.Addr]int
}

// Build computes the plan. It never mutates its input.
func Build(in Input) *Plan {
	b := &builder{
		in:               in,
		plan:             &Plan{},
		facilities:       map[string]*unstructured.Unstructured{},
		byKey:            map[string]*Candidate{},
		rackByID:         map[int64]*Candidate{},
		feedByID:         map[int64]*Candidate{},
		deviceByID:       map[int64]*Candidate{},
		manufacturerByID: map[int64]*Candidate{},
		deviceTypeByID:   map[int64]*Candidate{},
		canonical:        map[string]string{},
		deviceTypeOf:     map[*Candidate]int64{},
		claimDevice:      map[*Candidate]string{},
		standing:         map[string]bool{},
		rebound:          map[*Candidate]bool{},
		premises:         map[netboxv1alpha1.PremisesSourceType]map[int64]string{},
		sourceAt:         in.Snapshot.ObservedAt.UTC().Format(time.RFC3339),
		labelled:         map[string][]string{},
		reserved:         map[string]string{},
		used:             map[string]bool{},
		names:            map[string]resolution{},
		mintedFor:        map[string]Reservation{},
	}
	b.indexNames()
	for i := range in.Existing[fleet.KindFacility] {
		f := &in.Existing[fleet.KindFacility][i]
		b.facilities[f.GetName()] = f
	}
	b.bmcRoles, b.bmcVRFs, b.ips = map[string]bool{}, map[int64]bool{}, map[int64]netbox.IPAddress{}
	b.bmcInterfaceIPs = map[int64][]netbox.IPAddress{}
	bmcInterfaces := map[int64]int64{}
	b.bmcInterfaces, b.interfaces = bmcInterfaces, map[int64]netbox.Component{}
	for _, i := range in.Snapshot.Components[netbox.CollectionInterfaces] {
		b.interfaces[i.ID] = i
	}
	if in.Mapping.BMC != nil {
		for _, slug := range in.Mapping.BMC.RoleSlugs {
			b.bmcRoles[slug] = true
		}
		for _, vrf := range in.Mapping.BMC.VRFIDs {
			b.bmcVRFs[vrf] = true
		}
		if len(in.Mapping.BMC.InterfaceNames) > 0 {
			for _, i := range in.Snapshot.Components[netbox.CollectionInterfaces] {
				// A LAG, bridge or virtual interface is not a port, whatever
				// its name.
				if i.Device != nil && !logicalInterfaceTypes[netbox.ChoiceValue(i.Type)] && slices.Contains(in.Mapping.BMC.InterfaceNames, i.Name) {
					bmcInterfaces[i.ID] = i.Device.ID
				}
			}
		}
	}
	for _, ip := range in.Snapshot.IPAddresses {
		b.ips[ip.ID] = ip
		if device, ok := bmcInterfaces[ip.AssignedObjectID]; ok && ip.AssignedObjectType == netbox.ObjectTypeInterface {
			b.bmcInterfaceIPs[device] = append(b.bmcInterfaceIPs[device], ip)
		}
	}
	if in.DeviceAddresses {
		b.hostAddressCandidates()
	}
	b.mapPremises()
	b.racks()
	b.powerFeeds()
	b.catalog()
	b.catalogDuplicates()
	b.collectComponents()
	b.devices()
	b.cables()
	catalogKind := func(c *Candidate) bool { return c.Kind == fleet.KindManufacturer || c.Kind == fleet.KindDeviceType }
	b.reconcile(catalogKind)
	b.attachDeviceTypes()
	b.preparePhysical()
	b.reconcile(func(c *Candidate) bool { return !catalogKind(c) })
	if in.Snapshot.Physical != nil && !in.SharedOrdinaryCreates {
		for _, candidate := range b.plan.Candidates {
			if candidate.Action == ActionCreate {
				candidate.Action, candidate.Reason, candidate.Message = ActionUnresolved, physicalReason, "the physical profile does not create records"
			}
		}
	}
	for c := range b.rebound {
		if c.Action != ActionQuarantined {
			c.Action, c.Reason, c.Message = ActionQuarantined, ReasonImmutableChanged, deviceTypeReboundMessage
		}
	}
	b.collisions()
	b.limitMinted()
	b.propagate()
	b.interims()
	b.propagate()
	b.unwaited()
	b.retained()
	b.splitMinted()
	return b.plan
}

func (b *builder) mapPremises() {
	sites := map[int64]bool{}
	for _, s := range b.in.Snapshot.Sites {
		sites[s.ID] = true
	}
	locations := map[int64]bool{}
	for _, l := range b.in.Snapshot.Locations {
		locations[l.ID] = true
	}
	b.premises[netboxv1alpha1.PremisesSourceSite] = map[int64]string{}
	b.premises[netboxv1alpha1.PremisesSourceLocation] = map[int64]string{}
	for _, m := range b.in.Mapping.Facilities {
		present := sites[m.SourceID]
		collection := netbox.CollectionSites
		if m.SourceType == netboxv1alpha1.PremisesSourceLocation {
			present = locations[m.SourceID]
			collection = netbox.CollectionLocations
		}
		if !present {
			b.record(collection+"/"+strconv.FormatInt(m.SourceID, 10), netboxv1alpha1.RecordStateUnresolved, ReasonMappedSourceAbsent,
				"the mapping names a site or location that the scoped snapshot does not contain")
			continue
		}
		b.premises[m.SourceType][m.SourceID] = m.FacilityRef.Name
	}
}

// facility resolves premises: a mapped location wins over its site. The
// Facility must already exist in the target namespace and not be deleting.
func (b *builder) facility(site, location *netbox.Ref) (string, string, string) {
	name := ""
	if location != nil {
		name = b.premises[netboxv1alpha1.PremisesSourceLocation][location.ID]
	}
	if name == "" && site != nil {
		name = b.premises[netboxv1alpha1.PremisesSourceSite][site.ID]
	}
	if name == "" {
		return "", ReasonPremisesUnmapped, "no reviewed Facility mapping for this site or location"
	}
	f, ok := b.facilities[name]
	if !ok || f.GetDeletionTimestamp() != nil {
		return "", ReasonFacilityUnavailable, fmt.Sprintf("mapped Facility %q does not exist in the target namespace or is being deleted", name)
	}
	return name, "", ""
}

func (b *builder) ref(typ string, id int64) SourceKey {
	return SourceKey{Source: b.in.System, Type: typ, ID: strconv.FormatInt(id, 10)}
}

// add plans a record. A Device carries no display name: Fleet names a Device
// only by its random ID and shows its identity and placement instead. Every
// other kind carries the NetBox name as its display name annotation.
func (b *builder) add(kind, source, display string, spec any, ref SourceKey, deps ...string) *Candidate {
	resolved := b.name(kind, ref)
	name := resolved.name
	annotations := map[string]string{
		AnnotationSnapshotDigest:  b.in.Snapshot.Digest(),
		AnnotationMappingRevision: b.in.Mapping.Revision,
		AnnotationObservedAt:      b.sourceAt,
	}
	display = displayAnnotation(display)
	if display != "" && kind != fleet.KindDevice {
		annotations[AnnotationDisplayName] = display
	}
	obj, err := fleet.NewObject(kind, b.in.Namespace, name, ref.Labels(), annotations, spec)
	if err == nil {
		annotations[AnnotationAppliedDigest] = AppliedDigest(obj)
		obj.SetAnnotations(annotations)
	}
	c := &Candidate{Kind: kind, Name: name, Source: source, Object: obj, Action: ActionCreate, Reason: ReasonNew, DependsOn: deps, label: display}
	switch {
	case resolved.fail:
		c.Action, c.Reason, c.Message = ActionUnresolved, resolved.reason, resolved.message
	case err != nil:
		c.Action, c.Reason, c.Message = ActionUnresolved, ReasonFieldTooLong, "record cannot be encoded"
	case resolved.quarantine:
		c.Action, c.Reason, c.Message = ActionQuarantined, resolved.reason, resolved.message
	}
	b.plan.Candidates = append(b.plan.Candidates, c)
	b.byKey[c.Key()] = c
	return c
}

func (b *builder) record(source string, state netboxv1alpha1.RecordState, reason, message string) {
	b.plan.Records = append(b.plan.Records, Record{Source: source, State: state, Reason: reason, Message: message})
}

func displayName(name, fallback string) string {
	if name == "" || len(name) > 253 {
		return fallback
	}
	return name
}

func (b *builder) racks() {
	for _, rack := range b.in.Snapshot.Racks {
		source := TypeRack + "/" + strconv.FormatInt(rack.ID, 10)
		facility, reason, message := b.facility(rack.Site, rack.Location)
		if facility == "" {
			b.record(source, netboxv1alpha1.RecordStateUnresolved, reason, message)
			continue
		}
		ref := b.ref(TypeRack, rack.ID)
		spec := fleet.RackSpec{
			DisplayName: displayName(rack.Name, b.name(fleet.KindRack, ref).name),
			FacilityRef: fleet.LocalReference{Name: facility},
		}
		if rack.UHeight != nil && float64(*rack.UHeight) == float64(int32(*rack.UHeight)) && *rack.UHeight >= 1 && *rack.UHeight <= 100 {
			spec.HeightUnits = int32(*rack.UHeight)
		}
		b.rackByID[rack.ID] = b.add(fleet.KindRack, source, rack.Name, spec, ref)
	}
}

func (b *builder) devices() {
	types := map[int64]netbox.DeviceType{}
	for _, t := range b.in.Snapshot.DeviceTypes {
		types[t.ID] = t
	}
	mappings := map[int64]netboxv1alpha1.DeviceMapping{}
	for _, m := range b.in.Mapping.Devices {
		mappings[m.ID] = m
	}
	excludedRoles := map[string]string{}
	for _, e := range b.in.Mapping.Exclusions {
		for _, slug := range e.RoleSlugs {
			excludedRoles[slug] = e.Reason
		}
	}
	for _, device := range b.in.Snapshot.Devices {
		source := TypeDevice + "/" + strconv.FormatInt(device.ID, 10)
		if device.Role != nil {
			if reason, ok := excludedRoles[device.Role.Slug]; ok {
				b.record(source, netboxv1alpha1.RecordStateExcluded, ReasonExcludedByRole, reason)
				continue
			}
		}
		m, ok := mappings[device.ID]
		if !ok {
			b.record(source, netboxv1alpha1.RecordStateUnresolved, ReasonDeviceUnmapped, "no reviewed classification for this device; nothing is imported by default")
			continue
		}
		if m.Classification == netboxv1alpha1.DeviceClassificationExcluded {
			b.record(source, netboxv1alpha1.RecordStateExcluded, ReasonExcludedByMapping, m.Reason)
			continue
		}
		b.device(source, device, m, types)
	}
}

func tooLong(values ...string) bool {
	for _, v := range values {
		if len(v) > 253 {
			return true
		}
	}
	return false
}

func (b *builder) device(source string, device netbox.Device, m netboxv1alpha1.DeviceMapping, types map[int64]netbox.DeviceType) {
	unresolved := func(reason, message string) {
		b.record(source, netboxv1alpha1.RecordStateUnresolved, reason, message)
	}
	if device.DeviceType == nil {
		unresolved(ReasonDeviceTypeAbsent, "device has no device type")
		return
	}
	dt, ok := types[device.DeviceType.ID]
	if !ok {
		unresolved(ReasonDeviceTypeAbsent, "device type is not in the snapshot")
		return
	}
	if dt.Model == "" {
		unresolved(ReasonModelAbsent, "device type has no model; Fleet requires one")
		return
	}
	manufacturer := ""
	if dt.Manufacturer != nil {
		manufacturer = dt.Manufacturer.Name
	}
	display := device.Name
	if display == "" {
		display = strings.TrimSpace(fmt.Sprintf("%s %s (%d)", manufacturer, dt.Model, device.ID))
	}
	if tooLong(dt.Model, manufacturer, device.Serial, device.AssetTag) {
		b.record(source, netboxv1alpha1.RecordStateUnsupported, ReasonFieldTooLong, "a source field exceeds Fleet's 253 character limit")
		return
	}

	var placement fleet.Placement
	var deps []string
	switch m.Placement {
	case netboxv1alpha1.PlacementScopeRackMembership:
		if device.Rack == nil {
			unresolved(ReasonRackAbsent, "RackMembership placement needs a rack in NetBox")
			return
		}
		rack, ok := b.rackByID[device.Rack.ID]
		if !ok {
			unresolved(ReasonDependencyBlocked, "the device's rack is not in the snapshot or is unresolved")
			return
		}
		placement = fleet.Placement{Scope: string(netboxv1alpha1.PlacementScopeRackMembership), RackRef: &fleet.LocalReference{Name: rack.Name}}
		deps = append(deps, rack.Key())
	case netboxv1alpha1.PlacementScopeRackUnits:
		if device.Rack == nil {
			unresolved(ReasonRackAbsent, "RackUnits placement needs a rack in NetBox")
			return
		}
		rack, ok := b.rackByID[device.Rack.ID]
		if !ok {
			unresolved(ReasonDependencyBlocked, "the device's rack is not in the snapshot or is unresolved")
			return
		}
		var problem string
		if placement, problem = rackUnits(device, dt, rack.Name); problem != "" {
			unresolved(ReasonRackUnitsUnavailable, problem)
			return
		}
		deps = append(deps, rack.Key())
	default:
		facility, reason, message := b.facility(device.Site, device.Location)
		if facility == "" {
			unresolved(reason, message)
			return
		}
		placement = fleet.Placement{Scope: string(netboxv1alpha1.PlacementScopeFacility), FacilityRef: &fleet.LocalReference{Name: facility}}
	}

	ref := b.ref(TypeDevice, device.ID)
	claimName := b.name(fleet.KindDeviceClaim, ref).name
	identity := fleet.DeviceIdentity{Manufacturer: manufacturer, Model: dt.Model}
	spec := fleet.DeviceSpec{
		AssetTag:          device.AssetTag,
		TopologyAuthority: "Cable",
		ClaimRef:          fleet.LocalReference{Name: claimName},
	}
	if m.SerialMeaning == netboxv1alpha1.SerialMeaningChassis {
		identity.Serial = device.Serial
	}
	spec.Identity = identity
	shape := fleet.ModelShape{}
	if dt.UHeight != nil && *dt.UHeight >= 0 && *dt.UHeight <= 100 {
		h := float64(*dt.UHeight)
		shape.HeightUnits = &h
	}
	if dt.IsFullDepth != nil {
		v := *dt.IsFullDepth
		shape.FullDepth = &v
	}
	if shape != (fleet.ModelShape{}) {
		spec.ModelShape = &shape
	}
	// The claim's deviceTypeRef is set by attachDeviceTypes once the catalog
	// is reconciled; a claim whose type cannot be named is not written.
	claim := fleet.DeviceClaimSpec{
		DisplayName:    displayName(device.Name, ""),
		Lifecycle:      "Installation",
		ExpectedSerial: identity.Serial,
		Placement:      placement,
	}
	claimCandidate := b.add(fleet.KindDeviceClaim, source, display, claim, ref, deps...)
	b.deviceTypeOf[claimCandidate] = device.DeviceType.ID
	b.claimDevice[claimCandidate] = b.lookup(fleet.KindDevice, ref)
	// A Device needs a serial, a system UUID, or Fleet's explicit marker
	// that no hardware identity is recorded. Identity is never invented: a
	// device without a reviewed chassis serial is recorded as unidentified,
	// so it can be cabled, but it can never be enrolled as capacity. A
	// provider host ID is a provider's record, not missing identity, so that
	// Device is deferred until a chassis serial or system UUID is known.
	//
	// A device NetBox says is not installed yet is deferred too. Fleet keeps
	// identity immutable, so an unidentified Device written for a planned slot
	// could never become the machine that arrives with a serial, and would
	// hold the slot's claim against it. Only the claim is planned; the Device
	// follows once a reviewed chassis serial is recorded or the device is
	// installed. Nothing needs review meanwhile, so the record is Excluded
	// like a planned cable or feed, not Unresolved.
	if identity.Serial == "" {
		if m.SerialMeaning == netboxv1alpha1.SerialMeaningProviderHostID {
			b.record(source, netboxv1alpha1.RecordStateUnresolved, ReasonIdentityUnavailable,
				"the serial is a provider host ID, not a chassis serial; the DeviceClaim is planned and the Device is not created")
			return
		}
		if netbox.NotInstalled(device.Status) {
			message := "NetBox status is " + netbox.ChoiceValue(device.Status) + " and no reviewed chassis serial is recorded; the DeviceClaim is planned and the Device is created once a serial is recorded or the device is installed"
			if existing := b.existingByLabel(fleet.KindDevice, ref); existing != nil {
				message += "; Device " + existing.GetName() + " already exists and is left unchanged"
			}
			b.record(source, netboxv1alpha1.RecordStateExcluded, ReasonAwaitingIdentity, message)
			return
		}
		identity.Unidentified = true
		identity.UnidentifiedReason = UnidentifiedNoSerial
		if m.SerialMeaning == netboxv1alpha1.SerialMeaningUnknown && device.Serial != "" {
			identity.UnidentifiedReason = UnidentifiedSerialUnreviewed
		}
		spec.Identity = identity
	}
	if parts := b.parts[device.ID]; parts != nil {
		if parts.problem != "" {
			b.record(source, netboxv1alpha1.RecordStateUnresolved, ReasonComponentsInvalid,
				"the DeviceClaim is planned and the Device is not created, because its components cannot be recorded exactly: "+parts.problem)
			return
		}
		spec.Components = parts.components
		spec.InternalMappings = parts.mappings
		spec.Interfaces = parts.interfaces
	}
	note := ""
	if device.Role != nil && b.bmcRoles[device.Role.Slug] {
		endpoint, problem, retired := bmcEndpoint(device, b.bmcInterfaceIPs[device.ID], b.ips, b.bmcVRFs)
		kept := ""
		if retired {
			kept = appliedEndpoint(b.in.Existing[fleet.KindDevice], b.lookup(fleet.KindDevice, ref))
		}
		switch {
		case identity.Unidentified:
			note = "no BMC endpoint: a Device without hardware identity cannot record one"
		case kept != "":
			spec.BMC = &fleet.BMC{Endpoint: kept}
			note = "BMC endpoint " + kept + " left unchanged: " + problem
		case problem != "":
			note = "no BMC endpoint: " + problem
		default:
			spec.BMC = &fleet.BMC{Endpoint: endpoint}
		}
	}
	if parts := b.parts[device.ID]; parts != nil && parts.macNote != "" {
		note = strings.TrimPrefix(note+"; "+parts.macNote, "; ")
	}
	if device.Role != nil && b.bmcRoles[device.Role.Slug] && b.in.DeviceAddresses {
		var addressNote string
		spec.Addresses, addressNote = b.hostAddresses(device)
		if addressNote != "" {
			note = strings.TrimPrefix(note+"; "+addressNote, "; ")
		}
	}
	c := b.add(fleet.KindDevice, source, display, spec, ref, claimCandidate.Key())
	if note != "" && c.Action == ActionCreate {
		c.Message = note
	}
	b.deviceByID[device.ID] = c
	b.deviceTypeOf[c] = device.DeviceType.ID
}

// reconcile compares candidates with existing records of the same name and
// with existing records carrying the same correlation labels under another
// name.
func (b *builder) reconcile(include func(*Candidate) bool) {
	existing := map[string]*unstructured.Unstructured{}
	bySource := map[string]string{}
	for kind, items := range b.in.Existing {
		for i := range items {
			obj := &items[i]
			existing[kind+"/"+obj.GetName()] = obj
			if ref, ok := KeyOf(obj); ok {
				bySource[kind+"/"+ref.qualified()] = obj.GetName()
			}
		}
	}
	for _, c := range b.plan.Candidates {
		if c.Action != ActionCreate || !include(c) {
			continue
		}
		ref, _ := KeyOf(c.Object)
		current, ok := existing[c.Key()]
		switch held, isHeld := b.in.Held[c.Key()]; {
		case isHeld:
			c.Action, c.Reason, c.Message = ActionQuarantined, ReasonNameConflict, held
		case ok && current.GetDeletionTimestamp() != nil:
			c.Action, c.Reason, c.Message = ActionQuarantined, ReasonExistingDeleting, "a record with this name is being deleted; nothing is written"
		case ok:
			yieldDisplayName(current, c.Object)
			note := c.Message
			c.Action, c.Reason, c.Message = Compare(current, c.Object)
			if c.Action == ActionUpdate || c.Action == ActionUnchanged {
				c.ExistingUID = current.GetUID()
				c.ExistingRV = current.GetResourceVersion()
			}
			if c.Action == ActionUpdate && c.Kind == fleet.KindDevice {
				from, _, _ := unstructured.NestedString(current.Object, "spec", "bmc", "endpoint")
				to, _, _ := unstructured.NestedString(c.Object.Object, "spec", "bmc", "endpoint")
				if from != to {
					c.BMCChange = &EndpointChange{From: from, To: to}
				}
			}
			if note != "" && c.Action != ActionQuarantined {
				c.Message = strings.TrimPrefix(c.Message+"; "+note, "; ")
			}
		default:
			if other, found := bySource[c.Kind+"/"+ref.qualified()]; found && other != c.Name {
				c.Action, c.Reason = ActionQuarantined, ReasonSourceAlreadyRecorded
				c.Message = fmt.Sprintf("%s %q already carries this source record's labels; no duplicate is created", c.Kind, other)
			}
		}
	}
}

// Compare classifies an existing record with the candidate's name. A record is
// only ever written again if it carries this source's correlation labels and
// this controller's server-side apply ownership: anything else was written by
// another writer and is never adopted. A change to a field Fleet keeps
// immutable is quarantined before any write. Otherwise the record is Unchanged
// when the last applied digest and every applied value match, and Update when
// a field this controller owns differs. Fields and map-list items other
// managers added are not differences; see covers.
func Compare(current, candidate *unstructured.Unstructured) (Action, string, string) {
	if current.GetAnnotations()[AnnotationAppliedDigest] == UnconfirmedCreateDigest {
		return ActionQuarantined, "UnconfirmedCreate", "the original create was not confirmed; neither adoption nor release is authorized; operator review required"
	}
	want, _ := KeyOf(candidate)
	got, ok := KeyOf(current)
	if !ok || got != want {
		writer := "another writer"
		for key := range current.GetLabels() {
			if strings.HasSuffix(key, ".toolkit.fluxcd.io/name") {
				writer = "Flux"
			}
		}
		return ActionQuarantined, ReasonNameConflict, fmt.Sprintf("a record with this name exists from %s without this source's labels; it is never overwritten or adopted", writer)
	}
	if !AppliedBy(current, FieldManager) {
		return ActionQuarantined, ReasonNotApplyOwned, "the record carries this source's labels but was not server-side applied by " + FieldManager + "; it is never adopted"
	}
	if message := immutableChange(candidate.GetKind(), current, candidate); message != "" {
		return ActionQuarantined, ReasonImmutableChanged, message
	}
	lists := fleet.MapLists[candidate.GetKind()]
	if current.GetAnnotations()[AnnotationAppliedDigest] == candidate.GetAnnotations()[AnnotationAppliedDigest] &&
		covers(lists, ownedItems(current, FieldManager, lists), "spec", normalize(candidate.Object["spec"]), normalize(current.Object["spec"])) {
		return ActionUnchanged, ReasonUnchanged, ""
	}
	return ActionUpdate, ReasonOwnedFieldsChanged, "a field this controller owns differs from NetBox; it is re-applied"
}

// AppliedBy reports whether manager has server-side applied the record.
func AppliedBy(obj *unstructured.Unstructured, manager string) bool {
	for _, entry := range obj.GetManagedFields() {
		if entry.Manager == manager && entry.Operation == metav1.ManagedFieldsOperationApply && entry.Subresource == "" {
			return true
		}
	}
	return false
}

// immutableFields are the spec fields Fleet keeps immutable once written, with
// what a change in NetBox means.
var immutableFields = map[string][]struct{ field, message string }{
	fleet.KindDevice: {
		{"identity", "hardware identity changed in NetBox; Fleet keeps a Device's identity immutable, so a hardware swap is a new Device"},
		{"claimRef", "the Device's claim changed; Fleet keeps claimRef immutable, so replacement hardware is a new Device"},
	},
	fleet.KindDeviceType: {
		{"manufacturerRef", deviceTypeManufacturerMessage},
		{"model", deviceTypeModelMessage},
	},
	fleet.KindDeviceClaim: {
		{"placement", "placement changed in NetBox; Fleet keeps an installation's placement immutable, and a move needs an explicit handover"},
		{"lifecycle", "the claim's lifecycle changed; Fleet keeps it immutable"},
	},
}

func immutableChange(kind string, current, candidate *unstructured.Unstructured) string {
	want, got := normalize(candidate.Object["spec"]), normalize(current.Object["spec"])
	if kind == fleet.KindDevice {
		wanted, _ := want["identity"].(map[string]any)
		live, _ := got["identity"].(map[string]any)
		serial, _ := wanted["serial"].(string)
		if _, supplied := wanted["systemUUID"]; !supplied && serial != "" && externallyOwnedUUID(current) {
			delete(live, "systemUUID")
		}
	}
	for _, f := range immutableFields[kind] {
		if !reflect.DeepEqual(want[f.field], got[f.field]) {
			return f.message
		}
	}
	return ""
}

func externallyOwnedUUID(current *unstructured.Unstructured) bool {
	external := false
	for _, entry := range current.GetManagedFields() {
		if entry.Subresource != "" {
			continue
		}
		if entry.FieldsV1 == nil {
			return false
		}
		var fields map[string]any
		if err := json.Unmarshal(entry.FieldsV1.GetRawBytes(), &fields); err != nil {
			return false
		}
		_, owns, err := unstructured.NestedFieldNoCopy(fields, "f:spec", "f:identity", "f:systemUUID")
		if err != nil {
			return false
		}
		if !owns {
			continue
		}
		if entry.Manager == FieldManager || entry.Manager == "" {
			return false
		}
		external = true
	}
	return external
}

func normalize(v any) map[string]any {
	data, _ := json.Marshal(v)
	out := map[string]any{}
	_ = json.Unmarshal(data, &out)
	return out
}

// covers reports whether the live object at path holds everything this
// controller wants there, ignoring what other managers added. Objects compare
// field by field. Lists Fleet declares as map-lists compare item by item by
// their list-map keys, in any order: each wanted item must exist with the same
// key and be covered by the live item. A live item the candidate does not name
// is a difference only if this controller owns it, because applying without it
// is how a removal reaches Fleet; items only other managers own are theirs.
// Every other list, including sets, and every scalar must be equal.
//
// The applied digest is not trusted alone to prove the live items, so
// ownership is read from managed fields. owned holds, per map-list path, the keys of the items this
// controller's apply owns; nil means ownership is unknown, and then every
// unwanted live item is a difference, since re-applying is always safe.
func covers(lists map[string][]string, owned map[string]map[string]bool, path string, want, got map[string]any) bool {
	for key, w := range want {
		g, ok := got[key]
		if !ok {
			return false
		}
		at := path + "." + key
		wm, wIsMap := w.(map[string]any)
		gm, gIsMap := g.(map[string]any)
		if wIsMap && gIsMap {
			if !covers(lists, owned, at, wm, gm) {
				return false
			}
			continue
		}
		ws, wIsList := w.([]any)
		gs, gIsList := g.([]any)
		if keys := lists[at]; keys != nil && wIsList && gIsList {
			if !coversItems(keys, owned, at, ws, gs) {
				return false
			}
			continue
		}
		if !reflect.DeepEqual(w, g) {
			return false
		}
	}
	return true
}

// coversItems compares one map-list. Items inside it compare as objects with
// no map-lists of their own: Fleet declares none below another list. A list
// with an item missing a key field compares whole.
func coversItems(keys []string, owned map[string]map[string]bool, path string, want, got []any) bool {
	live := map[string]map[string]any{}
	for _, item := range got {
		m, ok := item.(map[string]any)
		key, keyed := itemKey(m, keys)
		if !ok || !keyed {
			return reflect.DeepEqual(want, got)
		}
		live[key] = m
	}
	wanted := map[string]bool{}
	for _, item := range want {
		m, ok := item.(map[string]any)
		key, keyed := itemKey(m, keys)
		if !ok || !keyed {
			return reflect.DeepEqual(want, got)
		}
		wanted[key] = true
		g, found := live[key]
		if !found || !covers(nil, nil, path+"[]", m, g) {
			return false
		}
	}
	for key := range live {
		if !wanted[key] && (owned == nil || owned[path][key]) {
			return false
		}
	}
	return true
}

// itemKey is a map-list item's key fields as canonical JSON, the form
// ownedItems reads from managed fields. It is false when a key field is
// missing.
func itemKey(item map[string]any, keys []string) (string, bool) {
	fields := map[string]any{}
	for _, k := range keys {
		v, ok := item[k]
		if !ok {
			return "", false
		}
		fields[k] = v
	}
	data, err := json.Marshal(fields)
	return string(data), err == nil
}

// ownedItems returns, for each map-list path, the keys of the items manager's
// server-side apply owns in obj, read from its managed fields (`k:{...}`
// entries under the list's `f:` path). It is nil when that entry is missing or
// unreadable, which callers treat as unknown ownership.
func ownedItems(obj *unstructured.Unstructured, manager string, lists map[string][]string) map[string]map[string]bool {
	var fields map[string]any
	for _, entry := range obj.GetManagedFields() {
		if entry.Manager != manager || entry.Operation != metav1.ManagedFieldsOperationApply || entry.Subresource != "" || entry.FieldsV1 == nil {
			continue
		}
		if err := json.Unmarshal(entry.FieldsV1.GetRawBytes(), &fields); err != nil {
			return nil
		}
	}
	if fields == nil {
		return nil
	}
	out := map[string]map[string]bool{}
	for path := range lists {
		node := fields
		for _, segment := range strings.Split(path, ".") {
			node, _ = node["f:"+segment].(map[string]any)
		}
		out[path] = map[string]bool{}
		for entry := range node {
			raw, ok := strings.CutPrefix(entry, "k:")
			if !ok {
				continue
			}
			var key map[string]any
			if err := json.Unmarshal([]byte(raw), &key); err != nil {
				return nil
			}
			data, err := json.Marshal(key)
			if err != nil {
				return nil
			}
			out[path][string(data)] = true
		}
	}
	return out
}

// collisions quarantines Device candidates whose identity facts match another
// Device, existing or planned. Matching is evidence for human adjudication,
// never a merge.
func (b *builder) collisions() {
	type device struct {
		name string
		spec fleet.DeviceSpec
		c    *Candidate
	}
	var all []device
	decode := func(obj *unstructured.Unstructured) fleet.DeviceSpec {
		var spec fleet.DeviceSpec
		data, _ := json.Marshal(obj.Object["spec"])
		_ = json.Unmarshal(data, &spec)
		return spec
	}
	planned := map[string]bool{}
	for _, c := range b.plan.Candidates {
		if c.Kind == fleet.KindDevice {
			planned[c.Name] = true
			all = append(all, device{name: c.Name, spec: decode(c.Object), c: c})
		}
	}
	for i := range b.in.Existing[fleet.KindDevice] {
		obj := &b.in.Existing[fleet.KindDevice][i]
		if !planned[obj.GetName()] {
			all = append(all, device{name: obj.GetName(), spec: decode(obj)})
		}
	}
	matches := func(a, o fleet.DeviceSpec) bool {
		eq := func(x, y string) bool { return x != "" && x == y }
		hostEq := func(x, y *fleet.ExternalReference) bool { return x != nil && y != nil && *x == *y }
		hostID := func(x *fleet.ExternalReference) string {
			if x == nil {
				return ""
			}
			return x.ID
		}
		return eq(a.Identity.Serial, o.Identity.Serial) || eq(a.Identity.SystemUUID, o.Identity.SystemUUID) ||
			eq(a.AssetTag, o.AssetTag) || hostEq(a.ProviderHostRef, o.ProviderHostRef) ||
			eq(hostID(a.ProviderHostRef), o.Identity.Serial) || eq(a.Identity.Serial, hostID(o.ProviderHostRef))
	}
	// A BMC endpoint is the path to enrollment and wiping, so two Devices,
	// planned or existing from any writer, may never share one.
	for i, a := range all {
		if a.c == nil || (a.c.Action != ActionCreate && a.c.Action != ActionUpdate) || a.spec.BMC == nil {
			continue
		}
		key, ok := endpointKey(a.spec.BMC.Endpoint)
		if !ok {
			continue
		}
		for j, o := range all {
			if i == j || o.spec.BMC == nil || o.name == a.name {
				continue
			}
			if other, ok := endpointKey(o.spec.BMC.Endpoint); !ok || other != key {
				continue
			}
			a.c.Action, a.c.Reason = ActionQuarantined, ReasonBMCCollision
			a.c.Message = fmt.Sprintf("Device %q and Device %q have the same BMC endpoint; neither is written with it until one is corrected", a.name, o.name)
			break
		}
	}
	for i, a := range all {
		if a.c == nil || a.c.Action != ActionCreate {
			continue
		}
		for j, o := range all {
			if i == j || !matches(a.spec, o.spec) {
				continue
			}
			a.c.Action, a.c.Reason = ActionQuarantined, ReasonIdentityCollision
			a.c.Message = fmt.Sprintf("serial, system UUID, asset tag or provider host ID matches Device %q; adjudicate before import", o.name)
			break
		}
	}
}

// propagate blocks creates whose dependencies will not exist, and keeps a
// source record's claim and device together.
func (b *builder) propagate() {
	usable := func(c *Candidate) bool {
		return c.Action == ActionCreate || c.Action == ActionUpdate || c.Action == ActionUnchanged
	}
	for changed := true; changed; {
		changed = false
		cohorts := map[string][]*Candidate{}
		for _, c := range b.plan.Candidates {
			if c.Kind != fleet.KindRack {
				cohorts[c.Source] = append(cohorts[c.Source], c)
			}
		}
		for _, c := range b.plan.Candidates {
			if c.Action != ActionCreate && c.Action != ActionUpdate {
				continue
			}
			for _, dep := range c.DependsOn {
				if d := b.byKey[dep]; d != nil && !usable(d) && !b.stands(c, d) {
					c.Action, c.Reason, c.Message = ActionUnresolved, ReasonDependencyBlocked, dep+" is not created: "+d.Reason
					changed = true
					break
				}
			}
			if c.Action != ActionCreate && c.Action != ActionUpdate {
				continue
			}
			for _, peer := range cohorts[c.Source] {
				if peer != c && !usable(peer) && !b.stands(c, peer) {
					c.Action, c.Reason, c.Message = ActionUnresolved, ReasonDependencyBlocked, peer.Key()+" from the same source record is blocked: "+peer.Reason
					changed = true
					break
				}
			}
		}
	}
}

// stands reports whether an existing Device may be written although its
// claim is not: the claim exists in Fleet and is unresolved only because it
// cannot name its DeviceType. The Device's claimRef names that stored claim,
// which Fleet keeps, so its other updates, such as a BMC endpoint, still apply.
func (b *builder) stands(c, claim *Candidate) bool {
	return c.Kind == fleet.KindDevice && c.ExistingUID != "" && claim.Kind == fleet.KindDeviceClaim && claim.Action == ActionUnresolved &&
		(claim.Reason == ReasonDeviceTypeUnavailable || claim.Reason == ReasonDeviceTypeHeightMismatch) && b.standing[claim.Key()]
}

// interims stages Device Updates that drop component IDs existing Cables
// still name, such as when components move from instance IDs to template IDs.
// Cables are applied after Devices, so applying the Device alone would leave
// those Cables naming missing components until they are applied. Instead the
// Device first gets an interim apply with both the new components and the old
// ones the Cables name, then the Cables, then the planned Device, which drops
// the old components. Only Cable Updates in this plan are waited for: an
// existing Cable this plan does not write cannot move, and is named in the
// Device's message instead. A Device whose interim would exceed Fleet's
// component limit is applied in one step, and its Cables name missing
// components until they are applied later in the same reconcile. With the
// physical profile, either case holds the Device, and so its Cables, instead.
func (b *builder) interims() {
	updating := map[string]bool{}
	for _, c := range b.plan.Candidates {
		if c.Kind == fleet.KindCable && c.Action == ActionUpdate {
			updating[c.Key()] = true
		}
	}
	// named maps Device name/component ID to the existing Cables naming it.
	named := map[string][]string{}
	for i := range b.in.Existing[fleet.KindCable] {
		cable := &b.in.Existing[fleet.KindCable][i]
		lanes, _, _ := unstructured.NestedSlice(cable.Object, "spec", "lanes")
		for _, lane := range lanes {
			for _, side := range []string{"a", "b"} {
				device, _, _ := unstructured.NestedString(asMap(lane), side, "deviceRef", "name")
				id, _, _ := unstructured.NestedString(asMap(lane), side, "componentID")
				if device != "" {
					named[device+"/"+id] = append(named[device+"/"+id], fleet.KindCable+"/"+cable.GetName())
				}
			}
		}
	}
	existing := map[string]*unstructured.Unstructured{}
	for i := range b.in.Existing[fleet.KindDevice] {
		existing[b.in.Existing[fleet.KindDevice][i].GetName()] = &b.in.Existing[fleet.KindDevice][i]
	}
	for _, c := range b.plan.Candidates {
		current := existing[c.Name]
		if c.Kind != fleet.KindDevice || c.Action != ActionUpdate || current == nil {
			continue
		}
		planned, _, _ := unstructured.NestedSlice(c.Object.Object, "spec", "components")
		kept := map[string]bool{}
		for _, comp := range planned {
			id, _ := asMap(comp)["id"].(string)
			kept[id] = true
		}
		var keep []any
		holders, stranded := map[string]bool{}, map[string]bool{}
		previous, _, _ := unstructured.NestedSlice(current.Object, "spec", "components")
		for _, comp := range previous {
			id, _ := asMap(comp)["id"].(string)
			if kept[id] {
				continue
			}
			waits := false
			for _, cable := range named[c.Name+"/"+id] {
				if updating[cable] {
					holders[cable], waits = true, true
				} else {
					stranded[cable] = true
				}
			}
			if waits {
				part, ok := retainedComponent(current, asMap(comp), id)
				if !ok {
					c.Action, c.Reason, c.Message = ActionUnresolved, ReasonDependencyBlocked, "cannot prove ownership of the component fields retained for a staged cable move"
					break
				}
				keep = append(keep, part)
			}
		}
		// The physical profile writes no Device that leaves a Cable naming a
		// component the Device lacks.
		physical := b.in.Snapshot.Physical != nil
		if len(stranded) > 0 {
			message := fmt.Sprintf("existing Cables %s, which this plan does not write, still name components this update removes", strings.Join(sortedKeys(stranded), ", "))
			if physical && c.Action == ActionUpdate {
				c.Action, c.Reason, c.Message = ActionUnresolved, physicalReason, message
			} else {
				c.Message = strings.TrimPrefix(c.Message+"; "+message, "; ")
			}
		}
		if len(keep) == 0 || c.Action != ActionUpdate {
			continue
		}
		if len(planned)+len(keep) > maxComponents {
			if physical {
				c.Action, c.Reason, c.Message = ActionUnresolved, physicalReason, "keeping the components its Cables name until they move would exceed Fleet's component limit, and the physical profile does not apply the Device in one step"
				continue
			}
			c.Message = strings.TrimPrefix(c.Message+"; "+"the Device is applied in one step: keeping the components its Cables name until they move would exceed Fleet's component limit", "; ")
			continue
		}
		interim := c.Object.DeepCopy()
		_ = unstructured.SetNestedSlice(interim.Object, append(append([]any{}, planned...), keep...), "spec", "components")
		// The interim records its own digest, so a Device left interim proves
		// what this controller applied to it, as the physical profile needs.
		annotations := interim.GetAnnotations()
		annotations[AnnotationAppliedDigest] = AppliedDigest(interim)
		interim.SetAnnotations(annotations)
		c.Interim, c.Holders = interim, sortedKeys(holders)
	}
}

// unwaited holds, under the physical profile, each staged Device that waits
// for a Cable propagate has since blocked, such as one whose other Device is
// held. Its interim would be applied on every pass while the Cable never
// moves. Holding a Device blocks its Cables, which can leave another staged
// Device waiting, so this repeats until nothing changes; each round clears
// at least one interim, so it ends. Without the profile the plan is kept.
func (b *builder) unwaited() {
	if b.in.Snapshot.Physical == nil {
		return
	}
	for changed := true; changed; {
		changed = false
		for _, c := range b.plan.Candidates {
			if c.Kind != fleet.KindDevice || c.Interim == nil {
				continue
			}
			var blocked []string
			for _, key := range c.Holders {
				if h := b.byKey[key]; h == nil || h.Action != ActionUpdate {
					blocked = append(blocked, key)
				}
			}
			if len(blocked) == 0 && c.Action == ActionUpdate {
				continue
			}
			c.Interim, c.Holders, changed = nil, nil, true
			if c.Action == ActionUpdate {
				c.Action, c.Reason = ActionUnresolved, physicalReason
				c.Message = "waits for " + strings.Join(blocked, ", ") + ", which this plan does not write; the physical profile does not apply the Device in one step"
			}
		}
		if changed {
			b.propagate()
		}
	}
}

func retainedComponent(current *unstructured.Unstructured, live map[string]any, id string) (map[string]any, bool) {
	selector, _ := json.Marshal(map[string]string{"id": id})
	var found bool
	var component map[string]any
	for _, entry := range current.GetManagedFields() {
		if entry.Manager != FieldManager || entry.Subresource != "" {
			continue
		}
		if found || entry.Operation != metav1.ManagedFieldsOperationApply || entry.APIVersion != current.GetAPIVersion() || entry.FieldsType != "FieldsV1" || entry.FieldsV1 == nil {
			return nil, false
		}
		found = true
		var fields map[string]any
		if json.Unmarshal(entry.FieldsV1.GetRawBytes(), &fields) != nil {
			return nil, false
		}
		item := asMap(asMap(asMap(fields["f:spec"])["f:components"])["k:"+string(selector)])
		if len(item) == 0 {
			return nil, false
		}
		for _, key := range []string{"id", "name", "type"} {
			if item["f:"+key] == nil {
				return nil, false
			}
		}
		value, ok := ownedValue(live, item)
		if !ok {
			return nil, false
		}
		component = asMap(value)
	}
	return component, component != nil
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (b *builder) retained() {
	present := map[string]bool{}
	for _, r := range b.in.Snapshot.Racks {
		present[TypeRack+"/"+strconv.FormatInt(r.ID, 10)] = true
	}
	for _, d := range b.in.Snapshot.Devices {
		present[TypeDevice+"/"+strconv.FormatInt(d.ID, 10)] = true
	}
	for _, f := range b.in.Snapshot.PowerFeeds {
		present[TypePowerFeed+"/"+strconv.FormatInt(f.ID, 10)] = true
	}
	for _, c := range b.in.Snapshot.Cables {
		present[TypeCable+"/"+strconv.FormatInt(c.ID, 10)] = true
	}
	for _, m := range b.in.Snapshot.Manufacturers {
		present[TypeManufacturer+"/"+strconv.FormatInt(m.ID, 10)] = true
	}
	for _, t := range b.in.Snapshot.DeviceTypes {
		present[TypeDeviceType+"/"+strconv.FormatInt(t.ID, 10)] = true
	}
	for _, kind := range fleet.WriteKinds {
		for i := range b.in.Existing[kind] {
			obj := &b.in.Existing[kind][i]
			ref, ok := KeyOf(obj)
			if !ok || ref.Source != b.in.System || present[ref.String()] {
				continue
			}
			b.plan.Retained = append(b.plan.Retained, Record{
				Source:  ref.String(),
				State:   netboxv1alpha1.RecordStateRetainedMissingSource,
				Reason:  ReasonMissingSource,
				Message: kind + "/" + obj.GetName() + " is retained; absence from NetBox never deletes, retires or frees a record",
			})
		}
	}
	sort.Slice(b.plan.Retained, func(i, j int) bool { return b.plan.Retained[i].Message < b.plan.Retained[j].Message })
}
