// SPDX-License-Identifier: AGPL-3.0-only

package netbox

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"time"
)

// Collections this reader supports. Only fields declared on the types below
// are retained; custom fields, config contexts, comments, URLs and any other
// response content are discarded at decode time.
const (
	CollectionSites       = "dcim/sites"
	CollectionLocations   = "dcim/locations"
	CollectionRacks       = "dcim/racks"
	CollectionDeviceTypes = "dcim/device-types"
	CollectionDevices     = "dcim/devices"
)

// Ref is a nested NetBox reference.
type Ref struct {
	ID int64 `json:"id"`
}

// SlugRef is a nested reference that carries a slug.
type SlugRef struct {
	ID   int64  `json:"id"`
	Slug string `json:"slug,omitempty"`
}

// NamedRef is a nested reference that carries a name.
type NamedRef struct {
	ID   int64  `json:"id"`
	Name string `json:"name,omitempty"`
}

// Decimal decodes a NetBox decimal that may be serialized as a number or a
// numeric string.
type Decimal float64

// UnmarshalJSON implements json.Unmarshaler.
func (d *Decimal) UnmarshalJSON(data []byte) error {
	data = bytes.Trim(data, `"`)
	value, err := strconv.ParseFloat(string(data), 64)
	if err != nil {
		return errors.New("invalid decimal")
	}
	*d = Decimal(value)
	return nil
}

// Site is a dcim/sites record.
type Site struct {
	ID   int64  `json:"id"`
	Name string `json:"name,omitempty"`
}

// Location is a dcim/locations record.
type Location struct {
	ID   int64  `json:"id"`
	Name string `json:"name,omitempty"`
	Site *Ref   `json:"site,omitempty"`
}

// Rack is a dcim/racks record.
type Rack struct {
	ID       int64    `json:"id"`
	Name     string   `json:"name,omitempty"`
	Site     *Ref     `json:"site,omitempty"`
	Location *Ref     `json:"location,omitempty"`
	UHeight  *Decimal `json:"u_height,omitempty"`
}

// DeviceType is a dcim/device-types record.
type DeviceType struct {
	ID           int64     `json:"id"`
	Model        string    `json:"model,omitempty"`
	Slug         string    `json:"slug,omitempty"`
	Manufacturer *NamedRef `json:"manufacturer,omitempty"`
	UHeight      *Decimal  `json:"u_height,omitempty"`
	IsFullDepth  *bool     `json:"is_full_depth,omitempty"`
}

// Device is a dcim/devices record. NetBox 4 names the role "role"; NetBox 3
// names it "device_role". Both decode into Role. Both read paths decode the
// same rows into it.
type Device struct {
	ID         int64    `json:"id"`
	Name       string   `json:"name,omitempty"`
	DeviceType *Ref     `json:"device_type,omitempty"`
	Role       *SlugRef `json:"role,omitempty"`
	Site       *Ref     `json:"site,omitempty"`
	Location   *Ref     `json:"location,omitempty"`
	Rack       *Ref     `json:"rack,omitempty"`
	Serial     string   `json:"serial,omitempty"`
	AssetTag   string   `json:"asset_tag,omitempty"`
	// Position is the lowest rack unit the device occupies, and Face the
	// rack face it is mounted on.
	Position *Decimal `json:"position,omitempty"`
	Face     *Choice  `json:"face,omitempty"`
	// OOBIP is the device's out-of-band management address.
	OOBIP *IPAddressRef `json:"oob_ip,omitempty"`
	// PrimaryIP4 and PrimaryIP6 are the device's primary addresses, by ID.
	// They are kept only on a device whose host addresses are read (see
	// Addresses.HostRoles), so every other device, and every device of a
	// source that reads no host addresses, retains what it did before the
	// fields existed and its snapshot digest does not move.
	PrimaryIP4 *Ref `json:"primary_ip4,omitempty"`
	PrimaryIP6 *Ref `json:"primary_ip6,omitempty"`
	// Status is kept only when it says the device is not installed yet (see
	// NotInstalled), the one case the plan reads it for. Any other status is
	// dropped, so a source whose devices are all installed retains exactly
	// what it did before the field existed and its snapshot digest does not
	// move.
	Status *Choice `json:"status,omitempty"`
}

// IPAddressRef is a nested ipam/ip-addresses reference. NetBox's nested form
// carries no VRF, so the full record is read from ipam/ip-addresses.
type IPAddressRef struct {
	ID      int64  `json:"id,omitempty"`
	Address string `json:"address,omitempty"`
}

// IPAddress is an ipam/ip-addresses record. VRF is nil in the global table.
// AssignedObjectType and AssignedObjectID name what the address is assigned
// to, such as dcim.interface and an interface ID, and Status is NetBox's
// status of the address, such as active. The three are kept on a record read
// as the address of a BMC interface or as an active host address. An
// out-of-band IP record read as neither keeps Status only when it says the
// address is retired (see RetiredAddress), so a source whose out-of-band IPs
// are all in service keeps its snapshot digest.
type IPAddress struct {
	ID                 int64   `json:"id"`
	Address            string  `json:"address,omitempty"`
	VRF                *Ref    `json:"vrf,omitempty"`
	AssignedObjectType string  `json:"assigned_object_type,omitempty"`
	AssignedObjectID   int64   `json:"assigned_object_id,omitempty"`
	Status             *Choice `json:"status,omitempty"`
}

// ObjectTypeInterface is the NetBox object type of a dcim/interfaces record.
const ObjectTypeInterface = "dcim.interface"

// UnmarshalJSON accepts both role field names and null strings.
func (d *Device) UnmarshalJSON(data []byte) error {
	type plain Device
	var decoded struct {
		plain
		Name       *string  `json:"name"`
		AssetTag   *string  `json:"asset_tag"`
		Serial     *string  `json:"serial"`
		DeviceRole *SlugRef `json:"device_role"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*d = Device(decoded.plain)
	d.Name, d.AssetTag, d.Serial = deref(decoded.Name), deref(decoded.AssetTag), deref(decoded.Serial)
	if d.Role == nil {
		d.Role = decoded.DeviceRole
	}
	if !NotInstalled(d.Status) {
		d.Status = nil
	}
	return nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// Snapshot is one complete, sequential read of the supported collections. It
// is not a transactional database snapshot: counts are checked per
// collection, but content can change between collections.
type Snapshot struct {
	Physical    *PhysicalObservation `json:"physical,omitempty"`
	ObservedAt  time.Time            `json:"-"`
	Sites       []Site               `json:"sites"`
	Locations   []Location           `json:"locations"`
	Racks       []Rack               `json:"racks"`
	DeviceTypes []DeviceType         `json:"deviceTypes"`
	Devices     []Device             `json:"devices"`
	// Components holds each component collection's records, keyed by
	// collection.
	Components  map[string][]Component `json:"components"`
	Cables      []Cable                `json:"cables"`
	PowerPanels []PowerPanel           `json:"powerPanels"`
	PowerFeeds  []PowerFeed            `json:"powerFeeds"`
	// IPAddresses are the devices' out-of-band IP records, the records of
	// the addresses on the interfaces the scope names as BMC interfaces, and
	// the active addresses on any interface of a device whose host addresses
	// are read.
	IPAddresses []IPAddress `json:"ipAddresses"`
	// Manufacturers and Templates are read only for the device types the
	// scoped devices use. Templates are keyed by collection.
	Manufacturers []Manufacturer                 `json:"manufacturers"`
	Templates     map[string][]ComponentTemplate `json:"templates"`
}

// Digest is the sha256 of the canonical JSON of the retained fields.
func (s *Snapshot) Digest() string {
	data, _ := json.Marshal(s)
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Counts returns the number of records per collection.
func (s *Snapshot) Counts() map[string]int32 {
	counts := map[string]int32{
		CollectionSites:         int32(len(s.Sites)),
		CollectionLocations:     int32(len(s.Locations)),
		CollectionRacks:         int32(len(s.Racks)),
		CollectionDeviceTypes:   int32(len(s.DeviceTypes)),
		CollectionDevices:       int32(len(s.Devices)),
		CollectionCables:        int32(len(s.Cables)),
		CollectionPowerPanels:   int32(len(s.PowerPanels)),
		CollectionPowerFeeds:    int32(len(s.PowerFeeds)),
		CollectionIPAddresses:   int32(len(s.IPAddresses)),
		CollectionManufacturers: int32(len(s.Manufacturers)),
	}
	for _, collection := range TemplateCollections {
		counts[collection] = int32(len(s.Templates[collection]))
	}
	for _, collection := range ComponentCollections {
		counts[collection] = int32(len(s.Components[collection]))
	}
	return counts
}

// Scope narrows a snapshot to NetBox sites.
type Scope struct {
	PhysicalProfile bool
	SchemaSHA256    string
	SiteIDs         []int64
	// BMCInterfaceNames are the exact names of the interfaces whose
	// addresses are read as BMC addresses.
	BMCInterfaceNames []string
	// HostAddressRoles are the device roles, by slug, whose host addresses
	// are read: the active addresses on every interface of such a device,
	// and its primary IPv4 and IPv6 references. No other device's interface
	// addresses are read, beyond its BMC interfaces.
	HostAddressRoles []string
}

// Addresses names the interface addresses a snapshot reads beyond the
// devices' out-of-band IPs, as Scope.BMCInterfaceNames and
// Scope.HostAddressRoles do.
type Addresses struct {
	BMCInterfaceNames []string
	HostRoles         []string
}

func (s Scope) filter(key string) url.Values {
	if len(s.SiteIDs) == 0 {
		return nil
	}
	values := url.Values{}
	for _, id := range s.SiteIDs {
		values.Add(key, strconv.FormatInt(id, 10))
	}
	return values
}

// Reader reads snapshots. *Client implements it.
type Reader interface {
	Snapshot(ctx context.Context, scope Scope, now time.Time) (*Snapshot, error)
}

// Snapshot reads every supported collection, sequentially. Any failure
// returns an error and no snapshot.
func (c *Client) Snapshot(ctx context.Context, scope Scope, now time.Time) (*Snapshot, error) {
	snapshot, err := c.readScope(ctx, scope, now, nil)
	if err != nil {
		return nil, err
	}
	return c.readReferenced(ctx, snapshot, Addresses{BMCInterfaceNames: scope.BMCInterfaceNames, HostRoles: scope.HostAddressRoles})
}

// MaxPinnedSites is the most sites one pinned observation reads. It equals
// the most site IDs a NetBoxSource scope holds.
const MaxPinnedSites = 64

// ValidPinnedSites reports whether sites is a list ObserveSites reads: one to
// MaxPinnedSites site IDs, each positive and none repeated.
func ValidPinnedSites(sites []int64) bool {
	if len(sites) == 0 || len(sites) > MaxPinnedSites {
		return false
	}
	seen := map[int64]bool{}
	for _, site := range sites {
		if site <= 0 || seen[site] {
			return false
		}
		seen[site] = true
	}
	return true
}

// ObserveSites qualifies the partition of each pinned site independently, in
// the order given, but reads shared catalog and referenced records once. A
// partition that fails returns an error and no snapshot, whichever site it
// is. addresses names the interface addresses read, as Scope does. The shared
// observation and the shared write both read through it.
func (c *Client) ObserveSites(ctx context.Context, sites []int64, pin string, addresses Addresses, now time.Time) (*Snapshot, error) {
	if !ValidPinnedSites(sites) {
		return nil, errProfile
	}
	seen := map[string]map[int64]bool{}
	var combined *Snapshot
	for _, site := range sites {
		part, err := c.readScope(ctx, Scope{SiteIDs: []int64{site}, SchemaSHA256: pin, PhysicalProfile: true}, now, seen)
		if err != nil {
			return nil, err
		}
		devices := map[int64]bool{}
		for _, device := range part.Devices {
			devices[device.ID] = true
		}
		for _, rows := range part.Components {
			for _, row := range rows {
				if row.Device == nil || !devices[row.Device.ID] {
					return nil, errPhysical
				}
			}
		}
		if combined == nil {
			combined = part
			continue
		}
		combined.Sites = append(combined.Sites, part.Sites...)
		combined.Locations = append(combined.Locations, part.Locations...)
		combined.Racks = append(combined.Racks, part.Racks...)
		combined.Devices = append(combined.Devices, part.Devices...)
		combined.Cables = append(combined.Cables, part.Cables...)
		combined.PowerPanels = append(combined.PowerPanels, part.PowerPanels...)
		combined.PowerFeeds = append(combined.PowerFeeds, part.PowerFeeds...)
		for collection, rows := range part.Components {
			combined.Components[collection] = append(combined.Components[collection], rows...)
		}
		// A read of several sites has no one site. Nothing outside this
		// package reads the field.
		combined.Physical.Site = 0
		maps.Copy(combined.Physical.Components, part.Physical.Components)
		maps.Copy(combined.Physical.Cables, part.Physical.Cables)
		maps.Copy(combined.Physical.Feeds, part.Physical.Feeds)
	}
	raw, err := c.List(ctx, CollectionDeviceTypes, nil)
	if err != nil {
		return nil, err
	}
	combined.DeviceTypes, err = decodeAll[DeviceType](raw)
	if err != nil {
		return nil, err
	}
	return c.readReferenced(ctx, combined, addresses)
}

func (c *Client) readScope(ctx context.Context, scope Scope, now time.Time, seen map[string]map[int64]bool) (*Snapshot, error) {
	snapshot := &Snapshot{ObservedAt: now.UTC().Truncate(time.Second), Components: map[string][]Component{}, Templates: map[string][]ComponentTemplate{}}
	var projection *physicalRead
	if scope.PhysicalProfile {
		var err error
		projection, err = c.qualifyPhysical(ctx, scope)
		if err != nil {
			return nil, err
		}
	}
	steps := []struct {
		collection string
		filter     url.Values
		decode     func([]json.RawMessage) error
	}{
		{CollectionSites, scope.filter("id"), func(raw []json.RawMessage) (err error) { snapshot.Sites, err = decodeAll[Site](raw); return }},
		{CollectionLocations, scope.filter("site_id"), func(raw []json.RawMessage) (err error) {
			snapshot.Locations, err = decodeAll[Location](raw)
			return
		}},
		{CollectionRacks, scope.filter("site_id"), func(raw []json.RawMessage) (err error) { snapshot.Racks, err = decodeAll[Rack](raw); return }},
		{CollectionDeviceTypes, nil, func(raw []json.RawMessage) (err error) {
			snapshot.DeviceTypes, err = decodeAll[DeviceType](raw)
			return
		}},
		{CollectionDevices, scope.filter("site_id"), func(raw []json.RawMessage) (err error) {
			snapshot.Devices, err = decodeAll[Device](raw)
			return
		}},
	}
	for _, collection := range ComponentCollections {
		steps = append(steps, struct {
			collection string
			filter     url.Values
			decode     func([]json.RawMessage) error
		}{collection, scope.filter("site_id"), func(raw []json.RawMessage) (err error) {
			snapshot.Components[collection], err = decodeAll[Component](raw)
			return
		}})
	}
	steps = append(steps, []struct {
		collection string
		filter     url.Values
		decode     func([]json.RawMessage) error
	}{
		{CollectionPowerPanels, scope.filter("site_id"), func(raw []json.RawMessage) (err error) {
			snapshot.PowerPanels, err = decodeAll[PowerPanel](raw)
			return
		}},
		{CollectionPowerFeeds, scope.filter("site_id"), func(raw []json.RawMessage) (err error) {
			snapshot.PowerFeeds, err = decodeAll[PowerFeed](raw)
			return
		}},
		{CollectionCables, scope.filter("site_id"), func(raw []json.RawMessage) (err error) { snapshot.Cables, err = decodeAll[Cable](raw); return }},
	}...)
	for _, step := range steps {
		if seen != nil && step.collection == CollectionDeviceTypes {
			continue
		}
		raw, err := c.List(ctx, step.collection, step.filter)
		if err != nil {
			return nil, err
		}
		if seen != nil {
			ids := seen[step.collection]
			if ids == nil {
				ids = map[int64]bool{}
				seen[step.collection] = ids
			}
			for _, row := range raw {
				id := referenceID(row)
				if id <= 0 || ids[id] || len(ids) >= c.limits.Records {
					return nil, errPhysical
				}
				ids[id] = true
			}
		}
		if err := step.decode(raw); err != nil {
			return nil, fmt.Errorf("%s: %w", step.collection, err)
		}
		if projection != nil {
			if err := projection.collect(step.collection, raw); err != nil {
				return nil, err
			}
		}
	}
	if projection != nil {
		var err error
		snapshot.Physical, err = projection.finish(snapshot)
		if err != nil {
			return nil, err
		}
	}
	return snapshot, nil
}

func (c *Client) readReferenced(ctx context.Context, snapshot *Snapshot, addresses Addresses) (*Snapshot, error) {
	// Records the scoped devices refer to are read by ID, a bounded number
	// per request: their out-of-band IPs, the addresses on their BMC
	// interfaces, the addresses on the interfaces of the devices whose host
	// addresses are read, and the manufacturers and component templates of
	// the device types they use.
	var ipIDs, interfaceIDs, hostIDs, typeIDs, manufacturerIDs []string
	if len(addresses.BMCInterfaceNames) > 0 {
		for _, i := range snapshot.Components[CollectionInterfaces] {
			if slices.Contains(addresses.BMCInterfaceNames, i.Name) {
				interfaceIDs = append(interfaceIDs, strconv.FormatInt(i.ID, 10))
			}
		}
	}
	hosts := map[int64]bool{}
	usedType, usedManufacturer := map[int64]bool{}, map[int64]bool{}
	for i := range snapshot.Devices {
		d := &snapshot.Devices[i]
		if d.Role != nil && slices.Contains(addresses.HostRoles, d.Role.Slug) {
			hosts[d.ID] = true
			hostIDs = append(hostIDs, strconv.FormatInt(d.ID, 10))
		} else {
			d.PrimaryIP4, d.PrimaryIP6 = nil, nil
		}
		if d.OOBIP != nil && d.OOBIP.ID > 0 {
			ipIDs = append(ipIDs, strconv.FormatInt(d.OOBIP.ID, 10))
		}
		if d.DeviceType != nil && !usedType[d.DeviceType.ID] {
			usedType[d.DeviceType.ID] = true
			typeIDs = append(typeIDs, strconv.FormatInt(d.DeviceType.ID, 10))
		}
	}
	for _, t := range snapshot.DeviceTypes {
		if usedType[t.ID] && t.Manufacturer != nil && !usedManufacturer[t.Manufacturer.ID] {
			usedManufacturer[t.Manufacturer.ID] = true
			manufacturerIDs = append(manufacturerIDs, strconv.FormatInt(t.Manufacturer.ID, 10))
		}
	}
	var err error
	if snapshot.IPAddresses, err = listByID[IPAddress](ctx, c, CollectionIPAddresses, "id", ipIDs); err != nil {
		return nil, err
	}
	// An out-of-band IP record keeps its address, its VRF and a retired
	// status, so a source that names no BMC interface and whose out-of-band
	// IPs are in service retains exactly what it did before.
	for i := range snapshot.IPAddresses {
		ip := &snapshot.IPAddresses[i]
		ip.AssignedObjectType, ip.AssignedObjectID = "", 0
		if !RetiredAddress(ip.Status) {
			ip.Status = nil
		}
	}
	onInterfaces, err := listByID[IPAddress](ctx, c, CollectionIPAddresses, "interface_id", interfaceIDs)
	if err != nil {
		return nil, err
	}
	// NetBox's device_id filter selects the addresses assigned to the
	// device's interfaces, physical or not, so a bond's or a VLAN's address
	// is read too. One read covers idBatch devices.
	onHosts, err := listByID[IPAddress](ctx, c, CollectionIPAddresses, "device_id", hostIDs)
	if err != nil {
		return nil, err
	}
	// An interface keeps its mgmt_only flag only on a device whose host
	// addresses are read, so no other interface's flag moves the digest.
	hostInterfaces := map[int64]bool{}
	for collection, rows := range snapshot.Components {
		for i := range rows {
			row := &rows[i]
			if collection == CollectionInterfaces && row.Device != nil && hosts[row.Device.ID] {
				hostInterfaces[row.ID] = true
			} else {
				row.MgmtOnly = false
			}
		}
	}
	// Only an active address is a host address, so a host address in any
	// other status is not retained and a change among those statuses does
	// not move the digest. Neither does an address on an interface the
	// snapshot does not hold, such as another member's of a virtual chassis.
	for _, ip := range onHosts {
		if ip.AssignedObjectType == ObjectTypeInterface && hostInterfaces[ip.AssignedObjectID] && ActiveAddress(ip.Status) {
			onInterfaces = append(onInterfaces, ip)
		}
	}
	if len(onInterfaces) > 0 {
		// An out-of-band IP is often also the address on the BMC interface
		// or a host address. Each record is kept once, with its interface,
		// in ID order, so the digest does not depend on which read returned
		// it.
		byID := map[int64]IPAddress{}
		for _, ip := range snapshot.IPAddresses {
			byID[ip.ID] = ip
		}
		for _, ip := range onInterfaces {
			byID[ip.ID] = ip
		}
		snapshot.IPAddresses = slices.SortedFunc(maps.Values(byID), func(a, b IPAddress) int { return cmp.Compare(a.ID, b.ID) })
	}
	if snapshot.Manufacturers, err = listByID[Manufacturer](ctx, c, CollectionManufacturers, "id", manufacturerIDs); err != nil {
		return nil, err
	}
	for _, collection := range TemplateCollections {
		if snapshot.Templates[collection], err = listByID[ComponentTemplate](ctx, c, collection, "device_type_id", typeIDs); err != nil {
			return nil, err
		}
	}
	return snapshot, nil
}

// idBatch bounds the IDs in one request.
const idBatch = 100

// listByID reads the records of a collection whose key matches one of ids,
// idBatch IDs per read. No IDs reads nothing.
func listByID[T any](ctx context.Context, c *Client, collection, key string, ids []string) ([]T, error) {
	out := []T{}
	for start := 0; start < len(ids); start += idBatch {
		raw, err := c.List(ctx, collection, url.Values{key: ids[start:min(start+idBatch, len(ids))]})
		if err != nil {
			return nil, err
		}
		batch, err := decodeAll[T](raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", collection, err)
		}
		out = append(out, batch...)
	}
	return out, nil
}

func decodeAll[T any](raw []json.RawMessage) ([]T, error) {
	out := make([]T, 0, len(raw))
	for _, item := range raw {
		var record T
		if err := json.Unmarshal(item, &record); err != nil {
			return nil, errors.New("record has an unexpected field type")
		}
		out = append(out, record)
	}
	return out, nil
}
