# How netbox-provider uses Fleet

This controller uses Fleet's inventory API exactly as an operator would. Fleet
has no concept of it or of NetBox, and nothing in a Fleet record's spec says
where the record came from. Who wrote a record comes from Milo audit logs, and
when from `metadata.creationTimestamp`.

The schema is Fleet's target inventory schema from
[datum-cloud/fleet#106](https://github.com/datum-cloud/fleet/pull/106) at
`5b60656759033b61674ee202a9ad94f4d49f4a64`, vendored in
[test/fleet](../../test/fleet/README.md).

## Fleet dependencies

| Change | Status | Why this controller needs it |
| --- | --- | --- |
| [datum-cloud/fleet#105](https://github.com/datum-cloud/fleet/pull/105) | Merged | Makes record-authorship metadata optional, so records without it are admitted. |
| [datum-cloud/fleet#106](https://github.com/datum-cloud/fleet/pull/106) | Merged | The target schema: removes record-authorship metadata, component source references and Fleet's NetBox import support. A Device's identity needs a serial or system UUID. |
| [datum-cloud/fleet#101](https://github.com/datum-cloud/fleet/pull/101) | Merged | The importer role below. |
| [datum-cloud/fleet#134](https://github.com/datum-cloud/fleet/pull/134) | Merged | Adds `patch` to the importer role on every inventory kind, for server-side apply. |
| [datum-cloud/fleet#110](https://github.com/datum-cloud/fleet/pull/110) | Merged | `identity.unidentified` and `identity.unidentifiedReason`: a Device with no recorded hardware identity. A Fleet deployment without it rejects such Devices, so they are quarantined and their cables blocked. |
| [datum-cloud/fleet#373](https://github.com/datum-cloud/fleet/pull/373) | Merged into `feat/manual-inventory-records` | A Cable end's `breakoutLane`. A Fleet deployment without it prunes the field: a cable on a breakout lane then lands as a whole-port end, a NetBox cable joining two lanes of one port is rejected as one termination used twice, and those Cables are re-applied on every reconcile. |
| [datum-cloud/fleet#682](https://github.com/datum-cloud/fleet/pull/682) | Merged into `main`, not yet in a release | A DeviceClaim names its DeviceType in `deviceTypeRef` and its serial in `expectedSerial`, replacing `expectedIdentity`. Fleet's admission refuses a claim whose DeviceType does not exist or, for `RackUnits` placement, records another height. A Fleet deployment without it requires `expectedIdentity`. Before any write, a source in `Create` mode reads the DeviceClaim schema Fleet serves; until it has `deviceTypeRef` and no `expectedIdentity`, the source writes nothing and reports `ClaimSchemaUnqualified`. |
| [datum-cloud/fleet#1114](https://github.com/datum-cloud/fleet/pull/1114) | Merged into `main`, not yet in a release | A Device's `spec.addresses`, its host addresses: at most 32, keyed by canonical CIDR `address`, each with its `family`, optional `interface` and `primary`. A Fleet deployment without it refuses an apply that sets the field. The same read as the DeviceClaim check says whether Fleet serves the field; until it does, no addresses are planned and everything else is written as before. |
| [datum-cloud/fleet#1132](https://github.com/datum-cloud/fleet/pull/1132) | Merged into `main`, not yet in a release | A Device's `status.observedSpec`, the generation and digest of the spec its conditions were computed against, written by BMC discovery. This controller writes no Device status, so nothing it writes changes; the schema it serves needs its own pin. |

The DeviceClaim check reads Fleet's project OpenAPI v3 document for
`fleet.datumapis.com/v1alpha1`, which every authenticated caller may read. It
is separate from the [physical schema pin](physical-reconciliation.md), which
covers only Device, Cable and PowerFeed, so it moves no pin. It needs an
`https` Fleet endpoint; the manager does not start without one.

A Fleet deployment older than #105 requires authorship metadata that this
controller does not send, so its creates are rejected. That is a definite
rejection: the record is quarantined with the API message and nothing is
written.

## What it writes

Racks, PowerFeeds, Manufacturers and DeviceTypes (Fleet's hardware catalog,
datum-cloud/fleet#107), DeviceClaims with their `deviceTypeRef` and
`expectedSerial`, Devices with their components, internal mappings and
`deviceTypeRef`, and Cables, with only the physical facts in the
[design](design.md#mapping-netbox-to-fleet). Components are physical ports
and parts only: a breakout lane is not one, and a cable on it names its port
and `breakoutLane` (see [Breakout lanes](design.md#breakout-lanes)). A Device carries the MACs NetBox
records on its physical interfaces in `spec.interfaces[].macAddress`, as
expected facts for discovery to compare. A Device in a role the mapping
lists also gets `spec.bmc.endpoint` from the address on its NetBox BMC
interface, or else from its out-of-band IP. That copy is interim: Fleet assigns out-of-band BMC addresses to Networking/IPAM, and
datum-cloud/fleet#132 tracks replacing it with a reference to an IPAM-issued
address. A Device in such a role also gets its host addresses in
`spec.addresses`, the active NetBox addresses on its interfaces other than
its management addresses (the out-of-band IP, `mgmt_only` and BMC
interfaces, and BMC VRFs, in any VRF) and any other device's management IP, once Fleet serves that field. Fleet keeps them mutable, so a
renumbering in NetBox is an ordinary update.

Every write is a server-side apply as field manager `netbox-provider`, never
forced, holding only those fields and this controller's labels and
annotations (see [Writes](design.md#writes-server-side-apply)). It creates
missing records and updates the fields it owns; other writers' fields are
kept, and a field another writer owns is a quarantined conflict. It never
writes Facilities, Sites, status, `reportedPlacement`, `MachineCapacity` or
`deviceRef`, and never deletes a record. A Device's spec holds what NetBox
expects; its status belongs to Fleet discovery (datum-cloud/fleet#130), which
reports what the BMC finds. This controller never sends status, so another
writer's status is never changed, and is never drift.

Fleet requires a Device to have a serial or system UUID, or to say explicitly
that it has no recorded hardware identity. The controller writes the serial
only when the mapping says it is a chassis serial and NetBox has one.
Otherwise it writes `identity.unidentified: true` with one of two fixed reasons
(no serial in the source, or a serial not reviewed as a chassis serial), never
a host name, and never a serial, system UUID or BMC beside it. Its claim
expects no serial. A marked Device can be cabled but never enrolled as
capacity. A serial reviewed as a provider host ID is the provider's record,
not missing identity, so that Device is deferred and only its claim is
created. A device NetBox says is not installed yet, with no reviewed chassis
serial, is deferred the same way, so no marked Device holds a planned slot's
claim against the machine that arrives; see
[Devices that are not installed yet](design.md#devices-that-are-not-installed-yet).
The Device is later created against the existing claim, whose
`expectedSerial` Fleet lets this controller update. envtest proves the vendored CRD admits the marker and rejects it with
a serial, without a reason, set false, or with a BMC.

For a serial-only import, Fleet may also hold a system UUID owned by another
field manager. The planner excludes only that UUID from the immutable-field
comparison; it never copies it into an apply or claims ownership. A different
serial or any other identity change still quarantines the Device. Missing or
shared UUID ownership is not sufficient to enable this exception.

## Correlation is this controller's metadata

Fleet ignores labels and annotations, so the link to NetBox lives there, under
this controller's own `netbox.miloapis.com` prefix, with the NetBox name under
the well-known `kubernetes.io/display-name` key:

| Key | Kind | Value |
| --- | --- | --- |
| `netbox.miloapis.com/source` | label | The NetBoxSource's `sourceID` |
| `netbox.miloapis.com/type` | label | The NetBox collection with `/` written as `.`, for example `dcim.devices` |
| `netbox.miloapis.com/id` | label | The NetBox record ID |
| `netbox.miloapis.com/snapshot-digest` | annotation | sha256 of the NetBox read the record came from |
| `netbox.miloapis.com/mapping-revision` | annotation | The NetBoxMapping revision |
| `netbox.miloapis.com/observed-at` | annotation | When that read started |
| `kubernetes.io/display-name` | annotation | The NetBox name, for tools that show this Kubernetes annotation rather than `spec.displayName`. Not on a Device |

The display name is the NetBox object's name: a rack's or power feed's name, a
device's name on its DeviceClaim, a device type's model or a manufacturer's
name. A Device carries no display name, neither this annotation nor
`spec.displayName`: Fleet shows a Device by its identity and placement. An
unnamed device's claim is named by its manufacturer, model and NetBox ID, the
way NetBox shows it. A
cable carries its NetBox label, or else `<device>:<port> ↔ <device>:<port>`
from its ends, with a power feed's name for a feed end. Control characters
become spaces, and a name longer than 253 bytes is cut on a character boundary
and ends in `…`. Fleet's own `spec.displayName` is unchanged. The display name
is part of the applied digest, so a NetBox rename re-applies it. If another
manager owns the annotation, this controller leaves it out of its apply and
never conflicts over it.

The three labels identify the NetBox record completely, so no separate
reference string is written. A record without matching labels was not written
by this controller: it is never adopted, and it is quarantined if it
conflicts. Duplicate detection also compares Fleet's own identity fields:
serial, system UUID, asset tag and provider host ID.

Names follow Fleet's convention for inventory records: a random ten-character
ID of lowercase Crockford base32 starting with a letter, such as
`k7m2x9q4ab`. A name carries nothing about NetBox. The record is found again
only by its labels, so a record keeps its name, including one named before
names were random. A new name is reserved in the NetBoxSource's status before
the record is created, so a create whose outcome is unknown is retried under
the same name. See [Record names](design.md#record-names).

## The importer role

The controller's Milo identity needs, in the provider project, `get` and
`list` on the physical kinds and `create` and `patch` on the kinds it writes.
Server-side apply needs both: `create` for a record's first apply and `patch`
for later ones. #101 adds `config/components/inventory/roles/importer.yaml` to
`config/milo`:

```yaml
apiVersion: iam.miloapis.com/v1alpha1
kind: Role
metadata:
  name: fleet.datumapis.com-inventory-importer
  annotations:
    kubernetes.io/display-name: Fleet Inventory Importer
    kubernetes.io/description: Create physical inventory records from an external source without changing or deleting existing ones
spec:
  launchStage: Alpha
  inheritedRoles:
    - name: fleet.datumapis.com-inventory-viewer
  includedPermissions:
    - fleet.datumapis.com/sites.create
    - fleet.datumapis.com/deviceclaims.create
    - fleet.datumapis.com/devices.create
    - fleet.datumapis.com/facilities.create
    - fleet.datumapis.com/racks.create
    - fleet.datumapis.com/cables.create
    - fleet.datumapis.com/powerfeeds.create
```

The role inherits the viewer role and adds `create` on all seven physical
kinds. datum-cloud/fleet#134 adds `patch` on every inventory kind, for
server-side apply; the role still grants no `update`, `delete` or status
verbs, so it can add and adjust records but never remove them. The YAML above
is the role as #101 introduced it. This controller uses `create` and `patch`
on Racks, PowerFeeds, Manufacturers, DeviceTypes, DeviceClaims, Devices and
Cables only; it never writes Facilities or Sites, even though the role would
allow it.

This controller's own kinds stay on the cluster it runs on and are not
registered in Milo, so Fleet needs no ProtectedResources for them.
