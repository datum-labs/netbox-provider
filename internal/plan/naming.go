// SPDX-License-Identifier: AGPL-3.0-only

package plan

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"go.miloapis.com/netbox-provider/internal/fleet"
)

// Record names are random Fleet inventory IDs, never derived from NetBox. A
// candidate's name is, in order:
//
//  1. the name of the existing record of its kind that carries this source
//     record's correlation labels, so a record keeps its name for good;
//  2. the name reserved for it earlier, in NetBoxSource status, so a create
//     whose response was lost reuses its name instead of duplicating;
//  3. otherwise a new ID from Input.NewName, which the controller reserves
//     in status before any Fleet write.
//
// The labels are how a record is found again; its name says nothing about it.
// Two existing records of one kind with the same labels quarantine the
// candidate: neither is chosen.

// ReasonNameReservationLimit defers a create whose new name does not fit in
// the bounded reservation list. It is written on a later reconcile, once the
// records created before it are observed and their reservations dropped.
const ReasonNameReservationLimit = "NameReservationLimit"

// ReasonNameUnavailable is a candidate for which no unused name was minted.
const ReasonNameUnavailable = "NameUnavailable"

// mintAttempts bounds retries when a new ID collides with a name in use.
const mintAttempts = 64

// Reservation is a name this controller chose for one source record and kind
// before the record is known to exist in Fleet.
type Reservation struct {
	// Kind is the Fleet kind.
	Kind string
	// Source is the source record key within the source, such as
	// dcim/devices/12.
	Source string
	// Name is the Fleet record name.
	Name string
}

// resolution is a resolved name, and why the candidate cannot be written
// when it cannot.
type resolution struct {
	name             string
	minted           bool
	reason, message  string
	quarantine, fail bool
}

// lookup returns the name a source record of a kind already has: its
// existing record's, or its reservation. It never mints. It returns "" when
// the record has neither, or when two existing records claim it.
func (b *builder) lookup(kind string, ref SourceKey) string {
	if names := b.labelled[kind+"/"+ref.qualified()]; len(names) > 0 {
		if len(names) > 1 {
			return ""
		}
		return names[0]
	}
	return b.reserved[kind+"/"+ref.String()]
}

// name resolves a candidate's name, minting one when the record has none.
// The result is memoized, so a reference resolved before the candidate is
// added is the candidate's name.
func (b *builder) name(kind string, ref SourceKey) resolution {
	key := kind + "/" + ref.qualified()
	if r, ok := b.names[key]; ok {
		return r
	}
	var r resolution
	switch names := b.labelled[key]; {
	case len(names) > 1:
		r = resolution{
			name: names[0], quarantine: true, reason: ReasonSourceAlreadyRecorded,
			message: fmt.Sprintf("%s records %s already carry this source record's labels; none is written and no other is created until one remains", kind, strings.Join(names, ", ")),
		}
	case len(names) == 1:
		r = resolution{name: names[0]}
	case b.reserved[kind+"/"+ref.String()] != "":
		r = resolution{name: b.reserved[kind+"/"+ref.String()]}
	default:
		r = b.mint(kind)
	}
	b.names[key] = r
	if r.minted {
		b.mintedFor[kind+"/"+r.name] = Reservation{Kind: kind, Source: ref.String(), Name: r.name}
	}
	return r
}

// mint draws a new ID that no existing record of the kind, reservation or
// other name of this plan uses.
func (b *builder) mint(kind string) resolution {
	newName := b.in.NewName
	if newName == nil {
		newName = fleet.NewID
	}
	for range mintAttempts {
		name := newName()
		if name == "" || b.used[kind+"/"+name] {
			continue
		}
		b.used[kind+"/"+name] = true
		return resolution{name: name, minted: true}
	}
	return resolution{fail: true, reason: ReasonNameUnavailable, message: "no unused record name could be generated"}
}

// indexNames records the names in use and the existing records carrying this
// source's labels, by kind.
func (b *builder) indexNames() {
	for kind, items := range b.in.Existing {
		for i := range items {
			obj := &items[i]
			b.used[kind+"/"+obj.GetName()] = true
			if ref, ok := KeyOf(obj); ok && ref.Source == b.in.System {
				key := kind + "/" + ref.qualified()
				b.labelled[key] = append(b.labelled[key], obj.GetName())
			}
		}
	}
	for key := range b.labelled {
		// One record listed twice is still one record.
		b.labelled[key] = slices.Compact(slices.Sorted(slices.Values(b.labelled[key])))
	}
	for _, r := range b.in.Reserved {
		b.used[r.Kind+"/"+r.Name] = true
		if b.reserved[r.Kind+"/"+r.Source] == "" {
			b.reserved[r.Kind+"/"+r.Source] = r.Name
		}
	}
}

// limitMinted defers the creates that would mint a name beyond the room left
// in the reservation list, in plan order, and splits the minted names into
// those to reserve and provisional ones. A provisional name belongs to a
// candidate this plan does not create; it is not reserved and may differ on
// the next plan.
func (b *builder) limitMinted() {
	room := -1
	if b.in.ReservationLimit > 0 {
		room = max(b.in.ReservationLimit-len(b.in.Reserved), 0)
	}
	for _, c := range b.plan.Candidates {
		if _, minted := b.mintedFor[c.Key()]; !minted || c.Action != ActionCreate || room < 0 {
			continue
		}
		if room == 0 {
			c.Action, c.Reason = ActionUnresolved, ReasonNameReservationLimit
			c.Message = fmt.Sprintf("deferred: at most %d record names are reserved at once; it is created once earlier creates are observed", b.in.ReservationLimit)
			continue
		}
		room--
	}
}

// splitMinted fills Plan.Minted and Plan.Provisional once actions are final.
func (b *builder) splitMinted() {
	for _, c := range b.plan.Candidates {
		r, ok := b.mintedFor[c.Key()]
		if !ok {
			continue
		}
		if c.Action == ActionCreate {
			b.plan.Minted = append(b.plan.Minted, r)
		} else {
			b.plan.Provisional = append(b.plan.Provisional, r)
		}
	}
	SortReservations(b.plan.Minted)
	SortReservations(b.plan.Provisional)
}

// SortReservations orders reservations by kind, source and name.
func SortReservations(r []Reservation) {
	sort.Slice(r, func(i, j int) bool {
		if r[i].Kind != r[j].Kind {
			return r[i].Kind < r[j].Kind
		}
		if r[i].Source != r[j].Source {
			return r[i].Source < r[j].Source
		}
		return r[i].Name < r[j].Name
	})
}

// Unobserved returns the reservations whose record is not yet observed: no
// existing record of the reservation's kind has its name and this source's
// labels for its source record. Absence alone never drops a reservation, so
// a create whose outcome is unknown keeps its name. The result is sorted.
func Unobserved(reserved []Reservation, system string, existing Existing) []Reservation {
	observed := map[string]bool{}
	for kind, items := range existing {
		for i := range items {
			if ref, ok := KeyOf(&items[i]); ok && ref.Source == system {
				observed[kind+"/"+ref.String()+"/"+items[i].GetName()] = true
			}
		}
	}
	var out []Reservation
	for _, r := range reserved {
		if !observed[r.Kind+"/"+r.Source+"/"+r.Name] {
			out = append(out, r)
		}
	}
	SortReservations(out)
	return out
}

// MergeReservations returns reserved with added, one entry per kind and
// source record, sorted. An earlier reservation wins.
func MergeReservations(reserved, added []Reservation) []Reservation {
	seen := map[string]bool{}
	var out []Reservation
	for _, r := range append(append([]Reservation{}, reserved...), added...) {
		if key := r.Kind + "/" + r.Source; !seen[key] {
			seen[key] = true
			out = append(out, r)
		}
	}
	SortReservations(out)
	return out
}

// existingByLabel returns the existing record of a kind carrying ref's labels,
// or nil when there is none or more than one.
func (b *builder) existingByLabel(kind string, ref SourceKey) *unstructured.Unstructured {
	names := b.labelled[kind+"/"+ref.qualified()]
	if len(names) != 1 {
		return nil
	}
	for i := range b.in.Existing[kind] {
		if obj := &b.in.Existing[kind][i]; obj.GetName() == names[0] {
			return obj
		}
	}
	return nil
}
