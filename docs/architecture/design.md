# netbox-provider design

`netbox-provider` is a standalone Kubernetes controller that reads physical
inventory from a NetBox instance and creates the matching Fleet inventory
records. It is the only component that knows NetBox exists. Fleet sees
ordinary `Manual` operator records; correlation lives in this controller's own
labels and annotations, which Fleet ignores.

The contracts below are **implemented and tested against a synthetic NetBox and
the vendored Fleet CRD**. They have not run against a real NetBox, a Milo
control plane, or deployed Fleet. Anything described as proposed is not
implemented.

## Sources

| Input | Revision |
| --- | --- |
| Template | `milo-os/controller-template` at `a832499` (kubebuilder v4) |
| Fleet inventory schema | `datum-cloud/fleet` branch `feat/manual-inventory-records` at `919fbd78`, vendored in [test/fleet](../../test/fleet/README.md) |
| Import semantics | Fleet's offline importer `hack/netbox_inventory.py` and `docs/operations/netbox-physical-import.md` at the same revision |
| Earlier scaffold | The read-only Go CLI that previously occupied this directory |

## Boundaries

```text
              controller's own API server                      Milo provider project (Fleet's home)
 ┌────────────────────────────────────────────┐            ┌──────────────────────────────────────┐
 │ NetBoxSource ── tokenSecretRef ─► Secret    │   list     │ Facility (operator-owned, read only) │
 │      │                                      │ ─────────► │ Rack, DeviceClaim, Device            │
 │      └── mappingRef ─► NetBoxMapping        │   create   │   (created only, never changed)      │
 └────────────────────────────────────────────┘ ─────────► └──────────────────────────────────────┘
        │ GET only, bounded, same-origin
        ▼
     NetBox REST API
```

- The controller's own kinds and the NetBox token Secret live on the API server
  named by `kubeconfigPath` (in-cluster by default). Fleet records live on the
  API server named by `fleet.kubeconfigPath`, normally the Milo provider project
  control plane. The token never leaves the controller's own API server, and
  Fleet's project does not need to serve this controller's CRDs.
- The controller never reads or writes `MachineCapacity`, its `deviceRef`, any
  `metal.datumapis.com` resource, networking, IPAM, routing, or service policy.
  Local RBAC is namespaced to `netbox-provider-system` and covers only this
  controller's kinds and Secrets; Fleet access is Milo IAM in the provider
  project: `get` and `list` on Facility, Rack, PowerFeed, Manufacturer,
  DeviceType, DeviceClaim, Device and Cable, `create` and `patch` on all but
  Facility, and nothing else in
  Fleet's group. See [config/README.md](../../config/README.md).
- Fleet has no code that refers to this controller, and the controller needs
  no Fleet API change; see [how it uses Fleet](fleet-contract.md). Its only
  Fleet dependency is a role that grants `create` and `patch` on the kinds it
  writes.

## API: `netbox.miloapis.com/v1alpha1`

The group follows the template's `<name>.miloapis.com` convention. No existing
`milo-os` service uses it; the archived `inventory.miloapis.com` and Fleet's
`fleet.datumapis.com` were avoided. Kind names were chosen to say what they are
for and to avoid the template's `Resource` example and Milo's existing kinds.

### NetBoxSource

One NetBox instance connected to one Fleet namespace.

| Field | Meaning |
| --- | --- |
| `url` | HTTPS installation root, optional path prefix, no `/api`, credentials, query or fragment. CEL-validated and validated again by the reader. |
| `sourceID` | Operator-assigned stable identifier, written as the `netbox.miloapis.com/source` label. Immutable, because every record is found again by it. Not a hostname. |
| `tokenSecretRef` | `{name, key}`; key defaults to `token`. Same namespace as the source. |
| `authScheme` | `Bearer` (NetBox v2 tokens, default) or `Token` (legacy v1). |
| `scope.siteIDs` | Optional site filter, sent to NetBox and required to survive pagination. |
| `mappingRef` | The `NetBoxMapping` in the same namespace. |
| `target` | `{namespace, writer}`. The namespace is immutable; `writer` accepts only `Operator`. |
| `mode` | `Observe` (default) or `Create`. |
| `interval` | Re-read period, 1m to 24h, default 30m. |
| `suspend` | Stops reads and writes. |

Status holds `ConfigurationResolved`, `SourceObserved`, `FleetObserved`,
`Applied`, `CableReferencesDelivered` and `Ready` conditions; the last
observation's snapshot digest, observation time, mapping revision and
collection counts; plan counts; up to 100 notable records, conflicts first;
and the [Cable references](#cable-references) the last reconcile left
undelivered, with up to 100 Devices left interim; and up to 2,000
[reserved record names](#record-names). Status never contains serials, asset
tags, tokens, or response bodies.

### NetBoxMapping

The reviewed interpretation of a source. Nothing is imported without it.

| Field | Meaning |
| --- | --- |
| `revision` | Reviewed mapping identifier, written as the `netbox.miloapis.com/mapping-revision` annotation. |
| `facilities[]` | `{sourceType: Site\|Location, sourceID, facilityRef}`: maps NetBox premises to an **existing** Fleet Facility. A mapped location wins over its site. |
| `devices[]` | Per-device decisions keyed by NetBox ID: `classification` (`Physical` or `Excluded` with a reason), `serialMeaning` (`Chassis`, `ProviderHostID` or `Unknown`), and `placement` (`Facility`, `RackMembership` or `RackUnits`). |
| `cableMedia[]` | `{cableTypes, medium}`: the reviewed medium (`Copper`, `Fiber` or `Unknown`) of data cables by NetBox cable type. |
| `untypedCableMedium` | The medium of data cables with no NetBox cable type. Unset leaves them `Unresolved`. |
| `bmc.roleSlugs` | NetBox device roles whose BMC interface address or out-of-band IP is a Redfish BMC. Devices with a chassis serial in these roles get `spec.bmc.endpoint`, and every Device in these roles gets its host addresses. Unset writes no BMC and no host addresses, and reads no host addresses. |
| `bmc.interfaceNames` | Exact NetBox interface names of a device's BMC port, such as `IPMI1`. The IPv4 address on such an interface is used ahead of the out-of-band IP. Unset uses only the out-of-band IP, and reads and retains exactly what it did before the setting existed. An address on an interface of one of these names is never a host address, whatever the interface's type, so a LAG, bridge or virtual interface that BMC discovery does not read is still a management port here. |
| `bmc.vrfIDs` | NetBox VRFs whose BMC addresses may be used. The global table is always usable; any other VRF is not. These are the management VRFs, so an address in one of them is never a host address, on any interface, and neither is its IP in any other VRF or in the global table, on any server. Any other address may be a host address in the global table or in a VRF not listed here. |
| `exclusions[]` | Role-slug exclusions with a reason, for example hosted VMs recorded in DCIM. Exclusions win over device decisions. |

CEL enforces the combinations: excluded devices need a reason; physical devices
need a serial meaning and placement; `providerSystem` is required for, and only
for, `ProviderHostID`. `RackUnits` asserts an occupied footprint only from
NetBox's own whole-unit position, face and device-type height; without all
three the device is `Unresolved`, never placed by inference.

## Reconcile flow

1. **Resolve configuration.** Read the mapping (cached, watched) and the token
   Secret (an uncached `get`). Secrets are watched as metadata only, in the
   manager's namespace, with annotations and labels dropped before caching, so
   no token is ever cached: kubectl's client-side apply copies a Secret's data
   into its `last-applied-configuration` annotation. A change to a Secret
   requeues a source whose `tokenSecretRef` names it only when the token it
   now holds differs from the one that source's last reconcile resolved for
   its current generation. The watch reads the token with an uncached `get`
   to compare, and only when a source names the Secret. So a change to its
   labels or annotations reads nothing from NetBox, and a change to any other
   Secret requeues nothing. Only a sha256 of each source's last token is kept,
   in memory; it never reaches status or logs. A Secret the watch cannot read,
   or a deleted one, requeues every source that names it. Resyncs, which carry
   no change, are ignored. A missing mapping, Secret, or key, or an empty or
   whitespace token, sets `ConfigurationResolved=False`, makes no NetBox
   request, and is re-checked every minute as well as on the watch.
2. **Read NetBox.** One sequential, complete read of sites, locations, racks,
   device types, devices, their components, power panels and feeds, cables,
   the devices' out-of-band IP records, the address records on the
   interfaces `bmc.interfaceNames` lists, and the active address records on
   any interface of a device in a `bmc.roleSlugs` role, read with NetBox's
   `device_id` filter for up to 100 devices per request. No other interface's
   addresses are read. Each collection read is bounded
   by the source's [read limits](#read-limits). Any failure discards the whole read and sets
   `SourceObserved=Unknown` and `Ready=Unknown`; nothing is planned or written.
   A `401` or `403` is different: retrying the same token cannot succeed, and
   NetBox installations commonly ban addresses after repeated rejections. It
   sets `ConfigurationResolved=False` and `Ready=False` with reason
   `TokenRejected` and is retried after the source's interval or one hour,
   whichever is longer, never through the error backoff. Rotating the token
   takes effect at once: the Secret watch requeues the source, and a token
   that differs from the rejected one is sent without waiting. The rejected
   token is not sent again before its retry time, whatever requeued the
   source, unless the source's spec changed. Only a sha256 of it is kept, in
   memory; it never reaches status or logs, and a restarted controller tries
   it once more.
3. **Read Fleet.** List Facility, Rack, PowerFeed, DeviceClaim, Device and Cable in the target
   namespace through an uncached client. Any failure sets `FleetObserved=Unknown`
   and `Ready=Unknown`.
4. **Retry pending releases, only in Create mode.** Each record in
   `status.pendingReleases` is read and its release is applied again, as
   described in [Writes](#writes-server-side-apply). Those still pending, and
   those released now, are held as `Quarantined/NameConflict` in this plan.
   In `Observe` mode they are held without a retry.
5. **Plan.** `internal/plan.Build` is a pure function of the snapshot, mapping
   and Fleet state. Every candidate is `Create`, `Update`, `Unchanged`,
   `Quarantined` or `Unresolved`. There is no adoption or delete action.
6. **Apply, only in Create mode.** First write status naming the snapshot digest
   and mapping revision the writes come from, and reserving the names of the
   records to be created (see [Record names](#record-names)). If that write
   fails, nothing is written to Fleet. Then apply racks, power feeds,
   claims, devices and cables, each after what it references, as described in
   [Writes](#writes-server-side-apply). A definite rejection quarantines the
   record. Any other error makes the outcome unknown: `Applied=Unknown`,
   `Ready=Unknown`, and no further Fleet writes are made that pass, including
   unrelated updates and staged finalization. An unverified pending release
   also stops later releases and plan writes. The next reconcile reads NetBox,
   lists Fleet and builds a new plan; it never replays the old payload.
   In `Observe` mode, `Applied=False` with
   reason `ObserveOnly` and counts of what would be created and updated, and
   no write call is made.
7. **Summarize.** `Ready=True` only when configuration, NetBox and Fleet were
   all observed completely and nothing is quarantined or unresolved. `Ready`
   describes this import, never the readiness of a Fleet record or of hardware.
   `CableReferencesDelivered` reports the Cables and Devices described in
   [Cable references](#cable-references). It does not change `Ready`.

Following the template's reconcile-error rules, transient NetBox and Fleet
failures return an error (retried with backoff from 30 seconds up to 30
minutes), configuration the user must fix
is a condition plus a poll or watch, and an invalid URL that passed admission is
a terminal error.

## Mapping NetBox to Fleet

| NetBox | Fleet | Rule |
| --- | --- | --- |
| site, location | existing `Facility` | Only through `facilities[]`. The controller never creates Facilities: premises identity is operator-owned and a site name is not proof of premises. A missing or deleting Facility leaves dependents `Unresolved`. |
| rack | `Rack` | `facilityRef` from the rack's mapped location, else its mapped site. `heightUnits` only when integral and 1 to 100. |
| device | `DeviceClaim` + `Device` | Only devices listed as `Physical`. The claim is `lifecycle: Installation` with `Facility`, `RackMembership` or `RackUnits` placement; only `RackUnits` writes position, height and face. It names the device's DeviceType in `deviceTypeRef`; see [`deviceTypeRef`](#devicetyperef). The device binds to the claim, carries `topologyAuthority: Cable`, the model shape, the asset tag as `assetTag`, and its components. A device that is not installed yet and has no reviewed chassis serial gets only its claim; see [Devices that are not installed yet](#devices-that-are-not-installed-yet). |
| component | `Device.spec.components[]`, `internalMappings[]` | Interfaces, power ports and outlets, console and console server ports, front and rear ports, modules, inventory items and device bays, with the ID of the component template it was made from, or `<collection>-<NetBox ID>` when there is none (see [Component IDs](#component-ids)), and the NetBox port type as `connector`. Virtual, LAG and bridge interfaces are networking, not components, and so is a breakout lane (see [Breakout lanes](#breakout-lanes)). A rear port needs a position count. Each front port position maps to its rear port position (NetBox 4.5 and later list one mapping per position; older NetBox records one), and outlets map to the inlet that feeds them. If any component or path cannot be recorded exactly, or there are more than 256, the Device is `Unresolved/ComponentsInvalid`: a Device's components are written in one apply, so a partial list is never recorded. |
| interface MAC | `Device.spec.interfaces[].macAddress` | The MAC NetBox expects on each physical interface (not virtual, LAG, bridge or a breakout lane), as `{name, macAddress}` with the interface's component name. Read from the interface's `primary_mac_address` (NetBox 4.2 and later), else its legacy `mac_address`; no other request is made. Written in Fleet's form, a lowercase colon-separated EUI-48. A MAC is expected evidence for discovery to compare, never identity, so one that cannot be written exactly is left empty, the Device is still written, and its plan message names the interfaces: a value that is not an EUI-48 unicast address (including all zeros and multicast), an interface name over Fleet's 63 characters or shared with another interface, and a MAC NetBox records on more than one interface anywhere in the snapshot, which is left empty on every one. Fleet rejects a MAC recorded twice on a Device, and discovery could not tell which port a shared MAC names. A device with more than Fleet's 32 interfaces with a MAC writes none. No MAC is invented, derived or written when NetBox records none. A MAC another writer recorded in `unmappedMACAddresses`, or on another interface name, makes Fleet reject the apply, which is quarantined with Fleet's message. |
| power feed | `PowerFeed` | `facilityRef` from its power panel's mapped location or site; `rackRef` when NetBox names a rack; supply type, voltage, current and phase; one `output` power outlet termination. A planned feed is excluded. The panel is not written: it has no Fleet kind, and an external reference would be a source field. |
| cable | `Cable` | One lane between two planned endpoints: a component of a created Device or a feed output. An end on a breakout lane names the lane's port with `breakoutLane` set; see [Breakout lanes](#breakout-lanes). An endpoint on a device without a created Device, outside the scope, logical, or a circuit leaves the cable `Unresolved`. Power cables must join an outlet and an inlet and console cables two console components; their medium follows. Data cables take the reviewed medium of their NetBox type. Planned cables are excluded; cables with several terminations per side and multi-position endpoints are not imported, because cable lanes are never inferred. |
| host addresses | `Device.spec.addresses[]` | Only for roles listed in `bmc.roleSlugs`, whether or not the Device has hardware identity, and only once Fleet serves the field (see [Host addresses](#host-addresses)). Each NetBox address with status `active` assigned to any interface of the device, including a LAG, bridge or virtual interface, since a host's address often sits on a bond or a VLAN, as `{address, family, interface, primary}`. Management addresses are never written here: the device's out-of-band IP, every address on an interface NetBox marks `mgmt_only`, every address on an interface named in `bmc.interfaceNames` whatever its type, any other record on the device of one of those IPs, every address in a VRF listed in `bmc.vrfIDs`, any other record on the device of one of those IPs, whatever its prefix length or VRF, and every record of a management IP of any other device in the snapshot, server or not, whatever its prefix length or VRF. A management IP of another device is the out-of-band IP of any device, an address on a `bmc.interfaceNames` interface of any device, or a server's address on a `mgmt_only` interface or in a `bmc.vrfIDs` VRF; a non-server's other interface addresses are not read, so one is excluded only when it is also one of those. Any other address in the global table or in a VRF not listed may be a host address. `family` comes from the address, `interface` is the NetBox interface name (left out when longer than Fleet's 63 characters), and `primary` marks the address NetBox names as the device's `primary_ip4` or `primary_ip6`. The address is written in canonical CIDR form with its prefix length; one without a prefix length, with a zone, IPv4-mapped, unspecified, loopback, multicast, link-local, in `0.0.0.0/8` or `240.0.0.0/4`, or the network or broadcast address of an IPv4 subnet larger than /31 (or the subnet-router address of an IPv6 subnet larger than /127) is left out, as is an address NetBox records more than once on the device, which Fleet would refuse, and an IP NetBox records on more than one server in the snapshot, counted from every record of it on a server interface before any of these exclusions, which is written to none of them: it may be shared, such as a virtual IP, or one record may be wrong, and showing it to one customer as their server's own would mislead. Sorted IPv4 first, then by address and prefix length. A device with more than Fleet's 32 writes none rather than a truncated list. What is left out is named in the Device's plan message. An address's NetBox role is not read. |
| BMC interface address, else out-of-band IP | `Device.spec.bmc.endpoint` | **Interim.** Fleet's design assigns out-of-band BMC addresses to Networking/IPAM; datum-cloud/fleet#132 tracks replacing this copied endpoint with a reference to an IPAM-issued address, and datum-cloud/fleet#130 tracks discovering hardware details from the BMC. Only for roles listed in `bmc.roleSlugs` and Devices with a chassis serial, never on an unidentified Device. The address is the one IPv4 address NetBox assigns to an interface the mapping names in `bmc.interfaceNames`. A LAG, bridge or virtual interface is not a port and is never matched, and an address NetBox marks `deprecated` or `reserved` is not counted. An address's NetBox role, such as anycast or VIP, is not read. NetBox's out-of-band IP is used when the device has no such interface or the interface has no IPv4 address in use, because sites record a BMC address in either place and the interface is the more specific fact: it names the port. Two or more IPv4 addresses on the named interfaces, or one that cannot be used, write no BMC and do not fall back, so a NetBox error is reported instead of hidden behind the other field. An out-of-band IP NetBox marks `deprecated` or `reserved` is not used either: those statuses say the address is retired or held for later, while NetBox's other statuses, `active`, `dhcp` and `slaac`, are addresses in use. When the only candidate address is retired, the plan message says so and a BMC endpoint this controller already applied is left unchanged, so Fleet neither moves to a retired address nor loses the one it uses before an operator records the replacement. Either address comes from the `ipam/ip-addresses` record, read for its VRF: an address in a VRF the mapping does not list in `bmc.vrfIDs` is never treated as global. Written as `https://<IPv4>:443`, the literal form Fleet's Redfish executor accepts, with NetBox's prefix length dropped. IPv6, `0.0.0.0/8`, `240.0.0.0/4` (including `255.255.255.255`), loopback, link-local and multicast addresses write no BMC, and the Device is still created with the reason in its plan message. A Device whose endpoint matches another Device's, planned or existing from any writer, is `Quarantined/BMCEndpointCollision`, naming both. Endpoints are compared by host and port, with the scheme's default port filled in, IP literals canonicalized (including IPv4-mapped IPv6) and the path ignored. A hostname endpoint on another writer's Device is compared only with the same hostname, never resolved: the planner is a pure function, DNS answers vary between resolvers and over time, and a lookup would make the plan neither reproducible nor authoritative. Quarantining every Device whenever any other writer recorded a hostname would block the namespace's BMC imports on records unrelated to them. This controller itself writes only IP literals. A switch's or PDU's management address is not a BMC, so roles are listed explicitly. |
| device type | `identity.model`, `manufacturer`, `modelShape` | A device without a model is `Unresolved`; Fleet requires one. |
| serial | depends on `serialMeaning` | `Chassis` with a value: `identity.serial` and the claim's `expectedSerial`. `Unknown`, or `Chassis` with an empty serial: no serial is written, and the Device carries Fleet's `identity.unidentified: true` with a fixed reason. `ProviderHostID`: the DeviceClaim is created and the Device is `Unresolved/IdentityUnavailable`. No serial written and NetBox status `planned` or `staged`: the DeviceClaim is created and the Device is `Excluded/AwaitingIdentity` instead of unidentified. Identity is never invented. |
| record identity | labels `netbox.miloapis.com/{source,type,id}` | Correlation is this controller's metadata, not a Fleet field. See [how it uses Fleet](fleet-contract.md#correlation-is-this-controllers-metadata). |

Fleet records carry no authorship or source fields: who wrote a record comes
from Milo audit logs, and when from `metadata.creationTimestamp`. The link to
NetBox is only this controller's metadata. The three labels identify the
NetBox record; annotations record the snapshot digest, mapping revision,
observation time and, on every kind but Device, the NetBox name as
`kubernetes.io/display-name`. No separate reference string is written,
because nothing would read it. Example, a Device and its claim:

```yaml
metadata:
  name: k7m2x9q4ab
  labels:
    netbox.miloapis.com/source: example-netbox
    netbox.miloapis.com/type: dcim.devices
    netbox.miloapis.com/id: "1000"
  annotations:
    netbox.miloapis.com/snapshot-digest: sha256:...
    netbox.miloapis.com/mapping-revision: example-reviewed-1
    netbox.miloapis.com/observed-at: "2026-01-02T03:04:05Z"
spec:
  claimRef: {name: q2w3e4r5t6}
  identity: {manufacturer: Example Vendor, model: Example 1U Server, serial: SYNTH-CHASSIS-0001}
  assetTag: SYNTH-ASSET-0001
  modelShape: {heightUnits: 1, fullDepth: true}
  topologyAuthority: Cable
---
metadata:
  name: q2w3e4r5t6
  labels: {netbox.miloapis.com/source: example-netbox, netbox.miloapis.com/type: dcim.devices, netbox.miloapis.com/id: "1000"}
  annotations:
    kubernetes.io/display-name: example-server-a
spec:
  displayName: example-server-a
  ...
```

### Record names

Fleet names every inventory record with a random, meaningless ID: ten
characters of lowercase Crockford base32 (no `i`, `l`, `o` or `u`), the first
a letter, such as `k7m2x9q4ab`. This controller names the records it creates
the same way, drawn from a cryptographic random source. A name says nothing
about NetBox; the record is found again only by its three labels. NetBox
renames never rename Fleet records.

A planned record's name, and every reference to it from another planned
record, is resolved in this order:

1. **The existing record.** The record of that kind in the target namespace
   that carries this source record's labels keeps its name, whatever it is.
   Records this controller named before names were random keep theirs; there
   is no migration. If two or more records of one kind carry the same labels,
   the source record is `Quarantined/SourceAlreadyRecorded`, naming them, and
   neither is written nor a third created.
2. **A reserved name.** The name an earlier reconcile reserved for that kind
   and source record in `status.reservedNames`.
3. **A new ID.** Otherwise a new ID is drawn, retried if it equals the name of
   any record of that kind, any reservation, or any other name in the plan.

A record without this controller's labels is never adopted. Its name is
simply taken: a new ID never equals it. Only a reserved name another writer
took before this controller's create landed is a conflict, and that record is
`Quarantined/NameConflict` as before.

**Reservations.** A random name cannot be computed again, so it is written
down before it is used. In Create mode the new names a plan creates records
under are added to `status.reservedNames` (kind, source record key and name)
in the same optimistic-concurrency status write that already precedes every
Fleet write, on both the per-source and the shared pinned-site path. If that
write fails, nothing reaches Fleet. A later reconcile reads the reservations
back, so a create whose outcome was unknown, such as a lost response, is
retried under the same name, or is found by its labels if it landed, and is
never created twice. A reservation is dropped only once a record of its kind
with its name and this source's labels is observed, never because its record
is absent. Entries are sorted by kind, source record and name.

The list is bounded at 2,000 entries, about 160 KiB of status. A Create-mode
plan draws new names only while the list has room; further creates, and what
depends on them, are `Unresolved/NameReservationLimit` and the source is
re-read after a minute, once the records created before them are observed and
their reservations dropped. A large first import therefore lands over several
reconciles. A reservation whose record is never created, for example because
NetBox drops the record before it is written, stays until an operator removes
it from status.

The shared path's verification plan, built from the Fleet state read after
its writes, resolves every name from the records just written, the
reservations, or the names the first plan previewed for records it did not
write. It never draws a new name; if it would, the source holds and is
re-read.

`Observe` mode writes nothing, so it reserves nothing: the names it shows for
records it would create are a preview and change from one reconcile to the
next. A record's name is fixed when its first Create-mode plan reserves it.

**One writer per source.** Only one importer may run for a sourceID: the
manager runs one leader, and a source maps one NetBox to one Fleet namespace.
Two writers for one source would each draw a name for the same record, and
neither sees the other's reservation until its record is observed, so both
could create it. The labels would then show the duplicate, quarantined as
`SourceAlreadyRecorded`, but a duplicate would already exist.

**Devices have no display name.** Fleet shows a Device by its identity and
placement, not by a name, so a Device carries neither
`kubernetes.io/display-name` nor `spec.displayName`. Its DeviceClaim keeps the
NetBox device's name, and so do Racks, PowerFeeds, Cables, Manufacturers and
DeviceTypes. A Cable's derived display name still uses the NetBox device
name for its ends. A Device this controller applied a display name to before
loses it on its next apply, as one `Update`; one another manager owns is left
alone.

Circuits, power panels, operational Sites, service associations and
`reportedPlacement` are **not imported**. Fleet's earlier offline importer
(`hack/netbox_inventory.py`, removed by datum-cloud/fleet#106) is the reference
for component IDs, internal mappings and cable endpoints.

### Devices that are not installed yet

A DeviceClaim is a planned slot: the expected manufacturer and model at a
placement. A Device is a machine. Fleet keeps a Device's identity immutable,
and an unidentified Device can never gain a serial. So an unidentified Device
written for a slot whose machine has not arrived would hold the claim for
good, and the machine that arrives with a serial could not be recorded
against it.

The rule, for every role:

| NetBox status | Reviewed chassis serial | Planned |
| --- | --- | --- |
| `planned` or `staged` | none | DeviceClaim only. The device's record is `Excluded/AwaitingIdentity`. |
| `planned` or `staged` | recorded | DeviceClaim and Device, with the serial. |
| any other, or none | none | DeviceClaim and unidentified Device, as before. |
| any other, or none | recorded | DeviceClaim and Device, with the serial. |

"No reviewed chassis serial" is the same test that marks a Device
unidentified: `serialMeaning: Chassis` with an empty serial, or
`serialMeaning: Unknown`. A `ProviderHostID` device stays
`Unresolved/IdentityUnavailable` whatever its status.

Decisions:

- **One reading of "not installed".** `planned`, and for a device `staged`,
  mean not installed. Devices, cables and power feeds use the same test. Every
  other status is installed equipment, including `offline`, `failed`,
  `inventory` and `decommissioning`, so nothing that was imported before as an
  unidentified Device stops being planned. The physical profile's stricter
  rule is separate and unchanged: it reads physical facts (lengths, colors,
  labels, power draw) only from a device whose status is `active`.
- **A recorded serial is written, installed or not.** A reviewed chassis
  serial is real identity, so withholding it would not protect anything this
  controller is responsible for, and a Device with a serial is the machine
  that will occupy the slot. The cost is that a serial NetBox records before
  delivery creates the Device before the machine is on site. A consumer that
  reads "an identified Device at the claim" as arrival should not have serials
  entered in NetBox ahead of delivery, or should keep such a device `Excluded`
  in the mapping until it arrives.
- **`Excluded`, not `Unresolved`.** Nothing needs review while a slot waits
  for its machine, so the record does not make the source `ReviewRequired`. A
  planned cable or feed is `Excluded/NotInstalled` for the same reason. The
  reason is its own, `AwaitingIdentity`, because the claim is still written.
- **Only the not-installed status is retained.** The reader keeps a device's
  status only when it is `planned` or `staged`, the one case the plan reads.
  A source whose devices are all installed retains what it did before, and
  its snapshot digest does not move. The digest of a source with a planned or
  staged device moves once with this change, and again whenever such a
  status changes. The digest is not pinned anywhere; it is reported in status
  and written as an annotation with the next write, and it never by itself
  makes a record an `Update`.

A claim-only device has no Device, so a cable to one of its components is
`Unresolved/EndpointUnavailable`, no BMC is written, and its device type is
still created in the catalog.

What happens next:

- **A reviewed serial is recorded** (with any status). The claim is updated
  with `expectedSerial`, and the Device is created with that serial against
  the same claim. Fleet keeps a claim's placement immutable, not its expected
  serial, so this is an ordinary update.
- **The device becomes installed with no serial.** The claim is unchanged and
  an unidentified Device is created, as for any installed device.
- **The device moves before it is installed.** A changed placement on an
  existing claim is `Quarantined/ImmutableChanged`, as for any claim.
- **A placeholder already exists.** An unidentified Device this controller
  wrote for the device before this rule is never deleted or rewritten. While
  the device is not installed the record's message names it. When a serial
  is recorded, the Device is `Quarantined/ImmutableChanged`, because the
  serial cannot be written onto it. See the
  [runbook](../operations/runbook.md#import-planned-slots).

### Component IDs

Fleet joins a Device's components to its DeviceType's component templates by
`id`. A component made from a template therefore carries that template's ID,
such as `interface-templates-12`, and the DeviceType's template IDs never
change for it. NetBox records no link from a component to its template; it
makes components from templates by name. So a component takes a template's ID
only when:

- exactly one template on its NetBox device's type has the same NetBox name
  and the same Fleet component type (an interface template for a network port,
  a power port template for a power inlet, and so on);
- no other component of the device matches that same template; and
- no module installed it, since a device type's templates never describe a
  module's components.

Every other component keeps its instance ID, `<collection>-<NetBox ID>`, such
as `interfaces-34`: a component added by hand, one whose name no longer
matches, one a module installed, one matched by more than one template, and
every component that matches a template another component also matches.

IDs stay unique within a Device. A template ID is given to at most one
component. Instance IDs are unique because NetBox IDs are unique within a
collection. A template ID never equals an instance ID, because no template
collection has the name of a component collection, so their
`<collection>-` prefixes differ. Internal mappings and cable endpoints name
the final IDs. Feed endpoints stay `output`.

Matching uses the device type's templates as the snapshot records them, whether
or not the DeviceType is written in the same plan, so a component's ID does not
change when its DeviceType is quarantined. Virtual, LAG and bridge interface
templates are not templates in Fleet and match nothing.

**Moving existing records to template IDs.** Devices applied while every
component had its instance ID are updated to the new IDs, and so are the Cables
that name them. Fleet accepts this: a Device's `components` is a list keyed by
`id`, so applying the new list as the same field manager removes the old
entries, nothing makes components or cable endpoints immutable, and Fleet does
not check a Cable's endpoints against its Devices at admission. Devices are
applied before Cables, so applying the new Device alone would leave its Cables
naming components it no longer has until they are applied. To avoid that, the
Device is applied in two steps within one reconcile:

1. An interim Device with the new components and the old components that
   existing Cables name, with the new internal mappings.
2. The Cables, which move to the new IDs.
3. The planned Device, which removes the old components. It is applied only
   once every Cable it waits for is written.

So no Cable names a component its Device lacks at any point. During the
reconcile, a Device being moved briefly lists both the old and new entries of
its cabled components, so the staff UI can show those ports twice until
step 3. If a Cable it waits for is not written, for example because its outcome
is unknown or it is quarantined, the Device keeps the interim components and
says which Cable it waits for. The next reconcile that writes the Cable
removes them. Only Cable Updates in the same plan are waited for: an existing
Cable this plan does not write, such as one retained after it left NetBox,
cannot move, so the Device's message names it and it is left naming the old
ID. A Device whose interim would exceed Fleet's 256 components is applied in
one step; its Cables then name missing components until they are applied
later in the same reconcile. Both cases appear in status and metrics; see
[Cable references](#cable-references).

After the move, the next reconcile writes nothing: the planned Device and
Cables match what was applied.

**Template edits move component IDs.** Matching is by name, at snapshot time,
and NetBox does not rename a device's components when their template is
renamed. So an edit to a device type's templates changes the IDs of components
that already exist, on the next reconcile:

- Renaming a template, deleting it, or adding a second template with the same
  name and Fleet type makes its components fall back to their instance IDs.
- Undoing that, or adding a template that matches a component that had none,
  moves them to the template ID.
- A component renamed in NetBox to match, or stop matching, a template moves
  the same way.

Each affected Device gets one Update in the plan, with only the moved
components changed. The DeviceType's templates and the Cables that name a
moved component are Updates in the same plan. The move uses the same staged
cutover as the move to template IDs: the Device's interim keeps the old ID
while its Cables move, and the planned Device drops it once they are written.
So within one reconcile the Device is applied twice, the Cable once, and the
DeviceType once when its templates changed (a component renamed in NetBox
leaves it unchanged). No Cable names a component its Device lacks after any
write, with one exception: a Device whose interim would exceed Fleet's 256
components is applied in one step, as described above, and its Cables name
missing components until they are applied later in the same reconcile. The
next reconcile writes nothing. Nothing flips back on later
reconciles: the IDs change again only when the templates or component names
change again in NetBox. The plan test
`TestTemplateChangesMoveComponentIDsInOneDeviceUpdate` and the envtest
`moves one component between its template and instance IDs with one Device
update each way` count these writes in both directions for a template
renamed, deleted and restored, and a component renamed in NetBox, and the
plan test also for a second template with the same name. Both check for
Cables naming missing components after every write.

A moved component is a new Fleet component entry, because its ID is the
entry's key. Fields another writer set on the old entry, such as an
operator's `assetTag`, are not carried to the new ID. While that writer owns
a field there, the move cannot finish. The planned Device drops the old
entry, and server-side apply would keep it with only the other writer's
fields. But Fleet requires a component's `name` and `type`, so it rejects
the apply. The Device is then `Quarantined/Rejected` with Fleet's message,
and the interim stays. The old entry keeps its `name`, `type` and the other
writer's field, and the new entry sits beside it. Every Cable names a
component the Device has, since the Cable moved after the interim. The
controller never removes the other writer's field.

- On the reconcile that staged the move, the Device is listed in
  `status.interimDevices` with an empty `waitingFor`.
- Later reconciles apply the planned Device in one step, because no Cable
  names the old ID any more. Each is rejected the same way. The Device stays
  `Quarantined/Rejected`, `Ready` is `False`, and the Device is no longer
  listed as interim.
- Once the other writer releases its field, the next reconcile removes the
  old entry.

The envtest `keeps another writer's field on the old component entry, and is
quarantined until that writer lets go` covers this.

### Breakout lanes

Fleet records physical ports only: the cages a device type lists, plus the
management port. A breakout lane is a logical interface the device's
configuration exposes on one of those ports, so it is not a component. A cable
on a lane is recorded on the port, with the lane number as the Cable end's
`breakoutLane`.

NetBox has no breakout concept. An interface's `parent` is meant for
subinterfaces, is optional, and carries no lane number. Its `type` is a speed
and media choice that a cage's own ports share with lanes. A lane is not a
module and sits in no bay. The one NetBox signal is the device type, which
lists the port and not the lane. So a lane is recognized by a naming rule per
manufacturer, confirmed against the device type's interface templates. The
rules are kept in one table, keyed by NetBox manufacturer slug:

| Manufacturer slug | Rule |
| --- | --- |
| `arista` | `Ethernet<N>/<L>`, for L from 2 to 8, is lane L of the port `Ethernet<N>/1` |

No rule applies to any other manufacturer: every interface of their devices is
imported as before. For a listed manufacturer, an interface is a lane only when
all of these hold:

- its name matches the rule;
- the device type has an interface template with the port's name and none with
  the interface's own name;
- the device has exactly one interface with the port's name and one with the
  lane's name;
- neither is a virtual, LAG or bridge interface, nor installed by a module.

Any other interface keeps being imported, with its instance ID. A device type
that lists `Ethernet<N>/1` and not `Ethernet<N>/2` says the cage has one port,
so an interface named `Ethernet<N>/2` on such a device is always read as a
lane.

A lane is left out of the Device's `components` and `interfaces`, so its MAC
is not expected either. A cable end on a lane names the port's component, with
its final ID, and `breakoutLane: L`. A cable end on the port's own interface is
lane 1 when another installed cable ends on one of the port's lanes, and
occupies the whole port, with no `breakoutLane`, otherwise. A lane interface
with no cable does not make the port broken out: the lane number describes the
cable, not the port's configuration. A planned cable is not installed and does
not count.

```yaml
lanes:
  - id: lane-1
    a:
      deviceRef: {name: k7m2x9q4ab}
      componentID: interface-templates-12
      position: 1
      breakoutLane: 2
    b: {deviceRef: {name: q2w3e4r5t6}, componentID: interfaces-34, position: 1}
```

Fleet rejects a Cable whose two ends occupy the same termination: the same
component and position, unless both name different lanes. Two ends of one
NetBox cable on one port always name different lanes, because each lane number
is one interface, lane 1 is the port's own interface, and a NetBox interface
takes one cable. Two NetBox cables on different lanes of a port become two
Cables whose ends name the same port and different lanes.

**Records written before lanes were recognized.** Those Devices hold a
component for each lane, with its instance ID, and their Cables name those
components. On the next reconcile the planned Device drops the lane
components and the Cables move to the port with their lane. This is the
staged move in [Component IDs](#component-ids): the Device's interim keeps
the lane components that existing Cables name, the Cables are applied, and the
planned Device then drops them. A lane with no Cable is dropped by the first
apply. Server-side apply removes every lane component entry this controller
alone applied, and the lane's `interfaces` entry with it; nothing of them is
left. A field another writer set on a lane component keeps that entry, as for
any moved component, and a Cable this plan does not write keeps naming the
lane component and is reported as an undelivered reference. The next
reconcile writes nothing. The shared physical writer makes the same move; a
moved Cable keeps the physical fields this controller applied, such as its
length, when NetBox still reports them. It holds the Device instead of
leaving a Cable it does not write naming a lane component (see
[physical reconciliation](physical-reconciliation.md)).

### Cable references

Two outcomes of the staged move leave work for a later reconcile or for an
operator. The controller reports both in status and as Prometheus gauges
labelled with the source's `resource_namespace` and `resource_name`.

- **Undelivered Cable references.** A Fleet Cable this plan does not write,
  from any writer, names a component that one of this source's planned
  Devices does not have once the reconcile's writes land. Examples are a
  Cable retained after it left NetBox, or one whose medium is no longer
  reviewed. The reference stays undelivered on every later reconcile until
  the Cable is written or changed, even though the Device no longer changes.
  `status.undeliveredCableReferences` counts the endpoints, and so does the
  gauge `netbox_provider_undelivered_cable_references`.
- **Interim Devices.** A Device whose interim was applied, and whose planned
  apply was not, because a Cable it waits for was not written or the planned
  apply itself failed. It holds both the old and new IDs of its moved
  components. `status.interimDevices` lists up to 100 of them, sorted by
  name. Each entry has the Device's name and source record, the Cables it
  waits for (up to 16), its message, and `since`, the time a reconcile first
  left it interim. `since` carries over while it stays interim.
  `status.interimDeviceCount` counts all of them, `interimDevicesTruncated`
  marks an omission, and the gauge is `netbox_provider_interim_devices`.

`CableReferencesDelivered` summarizes both:

| Status | Reason | When |
| --- | --- | --- |
| `False` | `UndeliveredReferences` | Any undelivered Cable reference. The message gives the count and the first three as `Cable/<name> -> Device/<name> component <id>`, and also names the interim Devices, if any. |
| `False` | `InterimDevices` | Any interim Device and no undelivered reference. The message gives the count and the first three Device names. |
| `Unknown` | `ApplyUncertain` | Neither, but some writes have an unknown outcome. |
| `Unknown` | `NotAttempted` | No complete NetBox or Fleet observation, or unresolved configuration. Status and gauges keep their last values. |
| `True` | `Delivered` | Neither. |

In `Observe` mode nothing is written. The condition then assumes every planned
write lands, so it previews the undelivered references a switch to `Create`
would leave, and no Device is interim. Deleting a NetBoxSource removes its
gauge series. The [runbook](../operations/runbook.md#cable-references-are-undelivered-or-devices-stay-interim)
covers what to do and suggests alerts.

## Hardware catalog

Fleet's hardware catalog (datum-cloud/fleet#107) records Manufacturers and
DeviceTypes. The controller imports the catalog entries of the devices it
imports, never the whole NetBox catalog: a device type is imported only when
a device in the source's scope uses it and the mapping classifies that device
as `Physical`, and a manufacturer only when one of those types names it. Their
manufacturers and component templates are read by ID for those types, so
the read stays bounded by the source's scope. There is no whole-catalog
option.

| NetBox | Fleet | Rule |
| --- | --- | --- |
| manufacturer | `Manufacturer` | `canonicalName` and `displayName` are NetBox's name. A name Fleet would reject (not printable ASCII, longer than 253 characters, starting with something other than a letter or digit, or ending in a space) is `Unresolved/CanonicalNameInvalid`; it is never altered to fit. `aliases` are not written: NetBox has no reviewed source for them. Two NetBox manufacturers with the same name ignoring case are both `Quarantined/CanonicalNameCollision`. |
| device type | `DeviceType` | `manufacturerRef` names the controller's Manufacturer. `model` is the model key below. `displayName` is NetBox's model. `modelShape` comes from `u_height` and `is_full_depth`, each left out when NetBox records none. Two types of one manufacturer with the same key are both `Quarantined/ModelKeyCollision`, naming them. A type whose manufacturer or model changes in NetBox is `Quarantined/ImmutableChanged`: Fleet keeps both immutable. |
| component templates | `DeviceType.spec.componentTemplates[]` | Interface, power port and outlet, console and console server port, front and rear port, module bay, device bay and inventory item templates, with the same type and connector vocabulary as installed components and IDs `<collection>-<NetBox ID>`, such as `interface-templates-12`. Virtual, LAG and bridge interface templates are not components. A rear port template needs a position count. If any template cannot be recorded exactly, or there are more than 256, the type is `Unresolved/TemplatesInvalid`. |
| device's type | `Device.spec.deviceTypeRef`, `DeviceClaim.spec.deviceTypeRef` | Set on every created Device, identified or unidentified, and on every claim, including a claim-only device's. A device whose type is not written gets neither. See below. |

**Model key.** The key is the type's NetBox slug, or its model when it has no
slug, lowercased, with every run of characters other than ASCII letters and
digits replaced by one hyphen, and hyphens trimmed. `example_1u` and
`Example 1U` both become `example-1u`. Non-ASCII letters are separators, so
they never produce characters Fleet rejects. A type whose key is empty or
longer than 253 characters is `Unresolved/ModelKeyInvalid`.

**`deviceTypeRef`.** Fleet requires every DeviceClaim to name a DeviceType in
its namespace, and its admission refuses a claim create, or a change of the
reference, when that DeviceType does not exist, is being deleted, or, for
`RackUnits` placement, records a height other than the claim's. Fleet matches
an arriving Device to its slot by comparing the two references, so a claim
names the type its Device names. Fleet lets a Device gain a reference but never
lose or change one; a claim's reference can change.
- A claim names its existing Device's reference, or else the DeviceType this
  plan writes for the device's NetBox type, or else the reference the stored
  claim already has, so a claim is not stranded when its NetBox type stops
  being written. A claim that names a planned DeviceType depends on it, so
  the type is applied first.
- When the claim is created or its reference changes, Fleet's admission checks
  it, so the plan checks it first against the DeviceType it knows, planned or
  stored. A type that does not exist or is being deleted makes the claim
  `Unresolved/DeviceTypeUnavailable`; a `RackUnits` height other than the
  type's recorded `modelShape.heightUnits` makes it
  `Unresolved/DeviceTypeHeightMismatch`. Nothing is sent that Fleet would
  refuse. A stored claim that keeps its reference is not checked again, as
  Fleet does not check it either.
- A device whose type is not written (unresolved, quarantined, or its
  manufacturer is), and whose claim names no type yet, gets no claim and no
  new Device: the claim is `Unresolved/DeviceTypeUnavailable`, naming why the
  type is not written, and a Device not yet in Fleet is
  `Unresolved/DependencyBlocked`. Both are written once the type is.
- A Device already in Fleet is still updated while its claim cannot be
  written for its type: its claimRef names the stored claim, which Fleet
  keeps, so a BMC endpoint or other NetBox change still reaches it. Only the
  claim is unresolved. It gains no reference while its type is not written.
- A Device that already has a reference keeps it in every apply, even when its
  type stops being written, since removing it would be rejected. Its claim
  keeps naming the same type.
- A Device whose NetBox type changes keeps its reference and is
  `Quarantined/ImmutableChanged`: the controller never rebinds it. Its claim
  keeps naming the Device's type. A type change that also changes the
  Device's manufacturer or model is quarantined for the identity change first.
  A claim-only device follows NetBox: its claim is updated to name the new
  type once that type is written.
- A claim written before Fleet required a reference has none, and Fleet no
  longer stores its old `expectedIdentity`. The reference is a field this
  controller owns and the live claim lacks, so the claim is an `Update` and the
  reference is applied in place on the next reconcile, through Fleet's
  admission check. Nothing else blocks the repair: placement and lifecycle are
  unchanged, and the claim is still this controller's apply.
- The controller never writes a DeviceType's `class` or a Device's
  `function`; staff set them in Fleet. Applies hold only the fields above, so
  a `class` another writer set is kept, owned by that writer, and is not
  drift.
- No source writes until Fleet serves this claim. Before any write, a source
  in `Create` mode reads the DeviceClaim schema in Fleet's project OpenAPI
  document. While it lacks `deviceTypeRef` or still has `expectedIdentity`,
  as before datum-cloud/fleet#682, the source writes nothing, `Applied` is
  `Unknown/ClaimSchemaUnqualified` and `Ready` is `False`, and it checks again
  at the poll interval. There is no fallback to the old claim shape.
- Records are applied Manufacturers first, then DeviceTypes, then
  DeviceClaims, then Devices.

**Other writers.** Fleet cannot enforce uniqueness across objects, so the
controller checks, on every reconcile, whether or not its own record already
exists. A Manufacturer from another writer whose canonical name or one of
whose aliases equals the controller's canonical name ignoring case, or a
DeviceType from another writer for the same manufacturer (matched the same
way) and model key, with both models normalized by the same model-key rule,
quarantines the controller's record as `Quarantined/CatalogDuplicate`, naming
both records, so a human decides which to keep. Nothing more is applied to the
controller's record while it is quarantined, a Device keeps a reference it
already has, and neither record is changed or deleted. Two NetBox
manufacturers whose names differ only in case are both
`Quarantined/CanonicalNameCollision`.

## Writes: server-side apply

Every Fleet write is a server-side apply as field manager `netbox-provider`,
never forced. The applied configuration holds only the spec fields mapped from
NetBox and this controller's `netbox.miloapis.com/*` labels and annotations,
so `managedFields` records exactly those as owned by `netbox-provider`. Status
is never sent, and nothing else is: other writers, such as an operator or a
future collector writing device status (datum-cloud/fleet#130), keep their
fields.

A Device's spec and status have different owners. `netbox-provider` owns the
spec fields it maps: what NetBox expects, such as identity, components, the
BMC endpoint and expected MACs. Fleet discovery owns `Device.status`: what the
BMC reports, compared against that spec. Applies go to the main resource and
never carry `status`, so with Fleet's status subresource the API server keeps
status, and its managed fields, exactly as its writer left them. Drift
compares only `spec` and labels, so a status written by anyone is never a
reason to apply. System UUIDs and TLS pins are discovery's to report in
status; this controller never writes them to spec. envtest shows a status
another manager applied is unchanged byte for byte by a create that lands on
its Device, by a spec update, and by a no-op reconcile.

| Existing record | Outcome |
| --- | --- |
| None | `Create`: the first apply creates it. Server-side apply has no create-only precondition, so if another writer creates the name between observation and apply, the apply merges into that record. The controller detects this from the other manager in the response, immediately applies an empty configuration preconditioned on that record's UID, which removes every field only it owned (its labels, annotations and any spec field the other writer did not set), and quarantines it as `NameConflict`. Fields the other writer set identically stay theirs. If that release fails, the record still carries this controller's labels and ownership, so the controller records it in `status.pendingReleases` with its UID before any further write, and every later Create-mode reconcile retries the release and holds the record as `Quarantined/NameConflict`, never `Unchanged` or `Update`, until it succeeds. Meanwhile `Applied` and `Ready` are `Unknown` with reason `ReleasePending`; see the [runbook](../operations/runbook.md#a-release-is-pending). A conflicting field fails the apply before anything is written. |
| Same name without this source's labels | Only possible for a reserved name another writer took first. `Quarantined/NameConflict`; never written. |
| This source's labels, but not applied by `netbox-provider` | `Quarantined/NotApplyOwned`; never adopted. |
| Applied by `netbox-provider`, and an immutable field would change | `Quarantined/ImmutableChanged`; no call is made. A Device's `identity` and `claimRef`, and a claim's `placement` and `lifecycle`, are immutable in Fleet; for example, "hardware identity changed in NetBox; ... a hardware swap is a new Device". A record is never deleted and recreated. Other rejections Fleet makes are quarantined with its message. |
| Applied by `netbox-provider`, last applied digest and values equal | `Unchanged`; nothing is sent. |
| Applied by `netbox-provider`, otherwise | `Update`: apply with both the UID and resourceVersion observed during planning. A stale revision or replacement stops this pass. A field ownership conflict is `Quarantined/ApplyConflict`, naming the manager and field paths. |

The final Device update uses the resourceVersion returned by its successful
interim update, not a fresh GET that would authorize an old payload against a
newer revision. An interim alone is not counted as an updated Device. Release
applies also require both UID and resourceVersion: the create response supplies
them for immediate release; a pending release rechecks UID and ownership on a
fresh read before attempting the release at that version. These update guards
do not grant create authority for physical projection onto absent records.

Legacy create uses two non-forced applies because applying an absent name is
not create-only. The first carries `unconfirmed-create` instead of the final
applied digest. Only its immediate response can authorize the second apply:
it must carry UID, resourceVersion, readable managed fields, and this manager's
ownership of the provisional digest without a foreign writer. Confirmation
uses that exact UID and version. A definite conflict permits one fresh read
and one retry at the observed version only if the UID, provisional marker,
and its ownership still match and only status-related changes are visible.
Status-subresource writers do not own the main resource. An uncertain result
never permits this retry. The confirmation response must show the final digest and
the provider's ownership of that annotation. Only then is the record counted as created
and usable by dependents. A verified raced merge follows the release path;
missing ownership evidence never authorizes release. If a crash or incomplete
reply leaves the provisional digest in Fleet, subsequent reconciles quarantine
the record rather than infer who created it, even when it looks solely ours.
This can strand a rightful create for operator review; there is no automatic
adoption or cleanup, new journal, or retrospective proof for legacy records.
Do not mix old and new Create-mode writers: old binaries treat the provisional
marker as ordinary drift. Before rollback, deny and drain all writers, inventory
provisional records for operator review, and keep older binaries read-only.
A pending release whose read lacks identity or readable ownership remains
pending and stops the pass, including other queued releases.

Shared-mode drift fences forward writes, not compensation for a verified
foreign merge at the exact UID and resourceVersion just returned. If that
release fails, an optimistic status patch merges the obligation onto the
same source UID without publishing a stale plan. Recovery requires an
unsuspended source and all original shared-mode qualification checks. Each
retry uses fresh Fleet identity and ownership; the release-only pass ends
before forward planning can use its now-stale inventory. Generation and
mapping resourceVersion remain hard authority pins: requalification after
edits is intentional, including after resuming a suspended source.

**Recovering an `UnconfirmedCreate`:** Put the source in Observe, stop and
drain any other Create-mode writers, and record the target's UID, version,
source key and blocked dependents. Check the Fleet API audit history for the
original request and object UID; a matching name, spec or managed-fields entry
does not distinguish creation from a merge into a pre-existing record. Do not
clear the marker, synthesize a digest, or delete the object to unblock the
source. If the audit evidence is missing or ambiguous, keep it quarantined.
With conclusive evidence, have the Fleet resource owner authorize a separate
repair or ownership handover for that exact UID. Reconcile in Observe and
verify the repaired record and its dependents before restoring Create.

A claim and its Device move together: if either is blocked, the other is not
written either.

**Steady state makes no apply calls.** Each written record carries the
`netbox.miloapis.com/applied-digest` annotation, the sha256 of the labels,
spec and `kubernetes.io/display-name` annotation last applied. A record is
`Unchanged`, and is not sent, when that digest matches the plan's and every
planned spec value is present and equal. The
digest catches fields this controller stopped mapping, whose removal needs an
apply; the value check catches drift. Applying anyway would be a no-op, but it
would cost one request per record each interval and refresh the observation
annotations, which would then no longer say which observation the owned
fields came from. A field another writer forced away is seen as drift, and its
re-apply conflicts and is quarantined.

**Other managers' fields and items are not drift.** The value check ignores
what other managers added, because server-side apply keeps it through every
apply this controller makes. Objects compare field by field. Lists that Fleet's
CRD declares as map-lists (`x-kubernetes-list-type: map`, listed with their
keys in `fleet.MapLists`) compare item by item by their keys, in any order.
Each item this controller plans must exist with the same key, and its planned
fields must be present and equal. Extra fields on that item, such as a layout
writer's `face` and `layout` on a DeviceType's component templates or an
operator's `assetTag` on a Device component, are other managers' fields.
Atomic lists, sets and scalars must still be equal.

A live item the plan does not name is drift only if this controller owns it,
read from the `k:{...}` entries of its server-side apply in the record's
managed fields. An item only other managers own is theirs and is never
compared. An item this controller owns is drift, because applying without it
is how a removal in NetBox reaches Fleet. A Device's interim apply during the
move to template IDs (see **Migration** below) records the interim's own
digest, so a Device it left differs from the plan by its digest as well as by
the old components it keeps, which must still go once their Cables move. When this
controller's managed fields are missing or unreadable, ownership is unknown
and every extra item is drift, since re-applying is always safe. A test checks
`fleet.MapLists` against the vendored CRD, so a new map-list in Fleet's schema
fails the suite until it is listed.

**Migration.** Because owned fields follow NetBox, a record this controller
applied gains what later versions map:

- Devices applied before components, internal mappings, BMC endpoints or
  expected MACs were imported get them through an `Update`, and the cables to
  their new components are then created.
- Devices applied while every component had its instance ID move to template
  IDs, with their Cables, as described in
  [Component IDs](#component-ids).
- Devices applied with a component for each breakout lane drop them, and
  their Cables move to the port with `breakoutLane`, as described in
  [Breakout lanes](#breakout-lanes).
- Turning on `bmc` for a mapping whose Devices already exist, or fixing an
  address later, updates those Devices' `spec.bmc`, which Fleet does not keep
  immutable. This applies only to Devices `netbox-provider` applied: a Device
  another writer applied stays `Quarantined/NotApplyOwned` and never gets a
  BMC endpoint from this controller.
- Records written before writes were server-side applies (by `Create`) are not
  owned by `netbox-provider`, and stay `Quarantined/NotApplyOwned` until an
  operator removes them or transfers their ownership.

### BMC endpoint changes

Fleet sends a Device's credentials and power commands to its BMC endpoint, so
each applied change to it leaves a record an operator can read. A Device
Update whose endpoint differs from the live one, including one added or
removed, records a `BMCEndpointChanged` Event on the NetBoxSource and logs
`BMC endpoint changed`, both naming the Device, its NetBox record and the old
and new endpoint ([runbook](../operations/runbook.md#review-a-bmc-endpoint-change)).
A first write is not a change. The Event is on the NetBoxSource, not the
Device, because the Device is on Fleet's API server, where the importer role
grants no Events and this controller asks for no Fleet change.

## Read limits

A NetBoxSource's `spec.readLimits` bounds each collection read. A read that
exceeds a bound fails as a whole, and nothing is planned from it.

| Field | Default | Bounds |
| --- | --- | --- |
| `maxRecordsPerCollection` | 20000 | 1 to 1000000. The page bound scales with it at 200 records per page, never below 1000 pages. |
| `maxMiBPerCollection` | 64 | 1 to 4096. Each page is still bounded at 4 MiB. |
| `collectionTimeout` | 2m | 10s to 30m, for each collection. Each request is also bounded at 30 seconds. |

The timeout bounds each collection, not the whole snapshot, so a NetBox with
many large collections can complete a snapshot that would not fit in one
fixed budget.

## Safety rules and how they are enforced

| Rule | Enforcement | Test |
| --- | --- | --- |
| Observe by default; writes need explicit opt-in | CRD default `mode: Observe`; apply only runs in `Create` | `observes only by default`, `defaults to observe-only` |
| Writes are non-forced server-side applies | The reconciler only calls `Apply` with field manager `netbox-provider`; tests wrap the Fleet client and fail on create, update, non-apply patch, delete, any status write, a forced apply, or another field manager | every reconcile spec |
| Another writer's fields are kept, never taken | An apply conflict is `Quarantined/ApplyConflict`, naming the manager and field paths; other managers' fields survive applies | `keeps another manager's field`, `quarantines a conflict with another manager` |
| Other managers' fields and items on map-lists are not drift | Map-list items compare by key; an unplanned item is drift only when this controller's managed fields own it | `TestOtherWritersFieldsOnMapListItemsAreUnchanged`, `TestOwnedFieldOnAMapListItemStillUpdatesBesideOtherWritersFields`, `TestUnwantedItemThisControllerOwnsUpdatesButAnotherWritersItemDoesNot`, `TestExtraItemsCountAsDriftWhenOwnershipIsUnknown`, `TestAtomicListsStayStrict`, `keeps the old components while a Cable that names them is not written`, `TestMapListsMatchTheVendoredCRD`, `are not drift: a reconcile after another manager adds layout fields writes nothing and keeps them`, `still removes an item NetBox dropped, and keeps an item only another manager owns` |
| Immutable fields stay immutable | A Device's identity or claim, or a claim's placement or lifecycle, that changes in NetBox is `Quarantined/ImmutableChanged` before any call | `quarantines a change to an immutable field`, `TestImmutableChangesAreQuarantined` |
| Catalog records are never duplicated or rebound | A Manufacturer or DeviceType that another writer's record already describes is `Quarantined/CatalogDuplicate`; colliding model keys and canonical names are quarantined; a Device keeps its `deviceTypeRef` and is quarantined if NetBox moves it to another type | `TestOperatorWrittenCatalogRecordsAreNeverAdopted`, `TestDuplicatesAppearingAfterOursQuarantineOurs`, `TestManufacturersDifferingOnlyInCaseAreQuarantined`, `TestModelKeyCollisionsAreQuarantined`, `TestImmutableCatalogChangesAreQuarantined`, `TestDeviceTypeRefsAreAddedLaterAndNeverRemoved`, `writes a device's claim and Device only once their type is written` |
| A claim names its Device's DeviceType, written first | Every claim carries `deviceTypeRef` and depends on the DeviceType; a device whose type is not written is `Unresolved/DeviceTypeUnavailable`, and an existing Device is still updated; a stored claim keeps its reference; a claim Fleet would refuse for its type is unresolved before any write; a claim stored without a reference is updated in place; a `class` another writer set is kept | `TestCatalogRecordsAndDeviceTypeRefs`, `TestClaimWithoutADeviceFollowsItsNetBoxType`, `TestStoredClaimKeepsItsTypeWhenTheTypeStopsBeingWritten`, `TestExistingDeviceIsWrittenWhileItsClaimCannotNameAType`, `TestClaimMustFitTheTypeFleetChecks`, `TestStoredClaimWithoutATypeIsNeverRewrittenWithoutOne`, `TestQualification`, `writes nothing while Fleet serves a DeviceClaim that cannot name its DeviceType`, `holds the shared pinned-site source while Fleet serves a DeviceClaim that cannot name its DeviceType, then repairs its claims in place`, `names the DeviceType its Device names, and is applied after that DeviceType`, `repairs, in place, claims and Devices written before Fleet required a claim to name its DeviceType`, `keeps a class another writer set on a DeviceType it writes` |
| A create that lands on another writer's record is undone | The controller releases its fields at once; a failed release is recorded in `status.pendingReleases`, retried on every Create-mode reconcile, and its record stays `Quarantined/NameConflict` with `Ready=Unknown` until the release succeeds | `releases every field it applied to a record another writer created, and adopts nothing`, `retries a failed release on later reconciles and holds the record until it succeeds` |
| Status is never written and never drift | Applies never carry `status` and go only to the main resource; drift compares only spec and labels | `is kept byte for byte, and is not drift, on a no-op reconcile`, `is kept byte for byte when the Device's spec is updated`, `is kept byte for byte when a create lands on a Device another writer made`, `TestStatusAnotherWriterOwnsIsNeverDrift` |
| Expected MACs are never ambiguous or invented | Only NetBox's MAC on a physical interface, normalized; an invalid, oversized or repeated MAC is left empty and noted | `TestExpectedMACs`, `TestMoreMACsThanFleetAllowsWritesNone`, `TestExpectedMACsFollowNetBox`, `TestInterfaceMACPrefersThePrimaryMACAddress`, `are written in Fleet's form, and a MAC NetBox records twice is removed from both interfaces` |
| Host addresses are a server's own and never silently cut | Only active addresses on a server's interfaces, never the out-of-band IP, a `mgmt_only` or named BMC interface's of any type, or one in a BMC VRF, in canonical CIDR form; nor any device's management IP, including a BMC VRF's, on any server in any VRF; an IP on two servers counted before any exclusion; an invalid or repeated address, another device's management IP, or one on another server too, is left out and noted; more than Fleet's 32 writes none; nothing is planned until Fleet serves the field; a change is an update | `TestHostAddresses`, `TestNamedBMCInterfaceOfAnyTypeHoldsNoHostAddress`, `TestAddressOnTwoServersIsOnNeither`, `TestAddressOnTwoServersIsCountedBeforeAnyExclusion`, `TestManagementAddressOfAnotherDeviceIsOnNoServer`, `TestMoreHostAddressesThanFleetAllowsWritesNone`, `TestNoHostAddressesUntilFleetServesThem`, `TestHostAddressesFollowNetBox`, `TestSnapshotReadsActiveHostAddressesOfNamedRoles`, `TestDeviceAddressesInDocument`, `are written to a Fleet that serves them, which admits them as written`, `are not written to a Fleet that does not serve them, and are written once it does` |
| Credential custom fields never cross | Custom fields are not decoded; nothing logs raw records | `never reach the snapshot, its digest input, the plan, Fleet, status or logs`, `TestSnapshotAllowlistsFieldsAndIsStable` |
| No two Devices share a BMC endpoint | A planned endpoint equal to another planned or existing Device's, from any writer, quarantines it | `TestDevicesNeverShareABMCEndpoint` |
| Records not written by this controller are never adopted | A record without matching correlation labels is never correlated, even with an identical spec; a new name never equals its name, and a reserved name it took is `Quarantined/NameConflict`, with Flux labels named in the message | `never adopts an identical record that lacks this controller's labels`, `rejects an existing name from another writer`, `TestSameNameWithoutOurLabelsIsNeverAdopted` |
| Equal records are no-ops; owned fields follow NetBox | Correlated by labels and this controller's apply ownership; unchanged digest and values send nothing, differences are `Update`. Records it did not apply are `Quarantined/NotApplyOwned` | `then is a no-op`, `TestOwnedFieldChangeIsUpdated`, `TestRecordNotAppliedByThisControllerIsNeverAdopted` |
| A template edit moves component IDs once, with no dangling Cable | One Device Update per affected Device, staged through its interim; its Cables and DeviceType are updated in the same plan; the next plan writes nothing | `TestTemplateChangesMoveComponentIDsInOneDeviceUpdate`, `moves one component between its template and instance IDs with one Device update each way` |
| Inventory records physical ports only | A breakout lane, recognized only by its manufacturer's naming rule and its device type's templates, is not a component; a cable on it names its port and `breakoutLane`; a lane component already applied is dropped through the staged move | `TestBreakoutLanesAreNotComponents`, `TestCablesOnABrokenOutPortNameThePortAndLane`, `TestPlannedLaneCablesDoNotBreakOutAPort`, `TestOtherManufacturersKeepEveryInterface`, `TestLaneComponentsMoveToTheirPortOnTheNextReconcile`, `records the switch's ports only, and its Cables on the port with their lanes, which Fleet admits`, `drops lane components already recorded and moves their Cables to the port on the next reconcile` |
| Undelivered Cable references and interim Devices are visible | `CableReferencesDelivered`, `status.undeliveredCableReferences`, `status.interimDevices` and two gauges, recomputed from Fleet on every reconcile | `TestUndeliveredReferences`, `is True with zero gauges when every Cable names components its Device has`, `lists a Device left interim by a blocked Cable write, and recovers once the Cable lands`, `reports a Cable this plan does not write that names a component its Device dropped, on every reconcile`, `previews the undelivered references Create mode would leave, writing nothing`, `reports no interim Device for a staged move, since nothing is applied`, `caps interimDevices at 100 and waitingFor at 16, keeps the full count, and the status write succeeds`, `drops a deleted source's series` |
| Identity collisions are quarantined | Serial, system UUID, asset tag, provider host ID, or provider host ID versus serial matching another Device | `quarantines an identity collision`, `TestIdentityCollisionsAreQuarantined` |
| No duplicate of a source record already in Fleet | A record carrying the labels keeps its name; two carrying them are `Quarantined/SourceAlreadyRecorded` and no third is created | `TestExistingRecordKeepsItsNameWhateverItIs`, `TestSourceLabelledTwiceIsNotDuplicated`, `quarantines a source record two labelled records claim, and creates no third` |
| Names are random and written down before use | New names are Fleet IDs from crypto/rand, reserved in `status.reservedNames` by the status write before any Fleet write; a failed status write writes nothing; an unknown create is retried under its reserved name or found by its labels; a reservation is dropped only once its record is observed; the list is bounded and further creates wait; the shared path's verification plan mints nothing | `TestNewIDHasFleetsForm`, `TestReservedNameIsReusedAndNotMintedAgain`, `TestMintedNameAvoidsNamesInUse`, `TestReservationLimitDefersCreatesAndTheirDependents`, `TestReservationsAreDroppedOnlyOnceObserved`, `TestRebuildAfterWritesMintsNothing`, `names every record with a new Fleet ID reserved in status before it is written`, `reuses the reserved name after a create that did not reach Fleet`, `finds a record whose create response was lost by its labels`, `writes nothing to Fleet when the status write that reserves the names fails`, `reserves and verifies the names of a shared pinned-site write without minting again` |
| A Device has no display name | No `kubernetes.io/display-name` or `spec.displayName` on a Device; one applied before is removed by one update; its claim and every other kind keep the NetBox name | `TestEveryWrittenKindCarriesItsNetBoxName`, `TestDeviceDisplayNameAppliedBeforeIsRemoved`, `removes the display name it applied to a Device before Devices lost theirs, and keeps a Rack's` |
| No invented identity | A Device without a reviewed chassis serial carries the unidentified marker, never a serial; a provider-hosted server is `Unresolved/IdentityUnavailable` with its claim still created | `records a device without a chassis serial as unidentified`, `TestDeviceWithoutSerialIsRecordedAsUnidentified`, `admits the unidentified marker only without serial, system UUID or BMC` |
| A planned slot has no placeholder Device | A device NetBox marks `planned` or `staged` with no reviewed chassis serial is `Excluded/AwaitingIdentity` with its claim still created; its Device is created on arrival against that claim | `TestDeviceNotInstalledWithoutIdentityIsClaimOnly`, `TestClaimOnlyDeviceGainsItsDeviceOnArrival`, `plans only the claim of a device that is not installed and has no serial, and its Device on arrival`, `plans only the claim of a planned device in the third pinned site, and its Device once it is installed with a serial` |
| One source reads every pinned site, in one plan | The shared physical path reads 1 to 64 pinned sites, which must be exactly the sites of `spec.scope.siteIDs`; each site is qualified on its own and one failure fails the whole read; a scope and pins that differ hold the source with no write; the manager refuses to start on an empty or repeated site list | `TestObserveSitesReadsEveryPinnedSiteAndTheCatalogOnce`, `TestObserveSitesRejectsAnInvalidSiteList`, `TestSharedWriteProfileIsCheckedAtStartup`, `observes three pinned sites of an ordinary Create source without marking another site's records missing`, `holds a source whose pinned sites are not exactly its scope, and writes nothing`, `adds a third site to a converged source: holds every site until re-pinned, then creates only the new site's records and shares the catalog` |
| Claim and device stay together; dependents of blocked records are blocked | Fixed-point propagation in the plan; skipped dependents at apply time | plan and reconcile specs |
| Never delete on omission | No delete code path; missing sources are reported `RetainedMissingSource` | `never deletes records whose source disappears`, `TestOmittedSourceRecordsAreRetained` |
| A rejected token is not retried quickly | `401`/`403` is `TokenRejected` with a requeue of at least an hour; status writes do not trigger reconciles; a Secret event that leaves the token unchanged does not resend it | `does not retry a rejected token for at least an hour`, `is not sent again for the same generation until its retry time, and a new token is`, `does not resend a rejected token when the Secret changes but its token does not`, `TestErrorsNeverReturnPartialRecordsOrBodies` |
| A rotated token takes effect at once, and tokens are never cached | Secrets are watched as metadata only, without annotations; a change requeues only the sources that name the Secret, and only when its token changed; resyncs are ignored | `picks up a rotated token without a spec edit or waiting for the interval`, `enqueues nothing for a Secret no source references, nor for a metadata edit that keeps the token, and the source when its token changes`, `lists and watches Secrets only as metadata, never as typed Secrets`, `ignores Secret resyncs, which carry no change`, `caches Secret metadata only, without annotations or data` |
| Uncertainty is Unknown | NetBox, Fleet and ambiguous create failures set Unknown conditions | `reports NetBox failures as Unknown`, `reports Fleet read failures as Unknown` |
| Generated records pass Fleet admission | envtest installs the vendored Fleet CRD and creates every fixture candidate | `admits every candidate the fixture plan creates` |

Deleting a NetBoxSource leaves every Fleet record in place; there is no
finalizer. Two sources must not share a `sourceID` unless they read the same
NetBox instance: same names with different content are quarantined, not merged.

**A new site joins the existing source; it does not get its own.** The shared
physical path was first written for exactly two sites. That number came from
the first deployment, not from the design: each site is already read and
qualified on its own, and the plan is already built once for the whole
namespace. It now takes 1 to 64 pinned sites, the most a source scope holds.
One site is allowed so a source can start with one and grow.

A second NetBoxSource per site was rejected. Every record is found again by
its labels, which carry the `sourceID`, the NetBox collection and the NetBox
ID, and a name never changes. A second source with its own `sourceID` would
record the
manufacturers and device types both sites share a second time, so the
catalog would fork into duplicates or quarantined records, and its racks,
claims and devices would carry names that cannot later be merged into the
first source without deleting and recreating them, which this controller
never does. A second source with the same `sourceID` would instead see the
other source's records as missing from NetBox, and identity collisions and
dependencies would no longer be checked across sites.

The cost of one source is coupling. All pinned sites share one plan and one
authority, so a scope, mapping or generation that no longer matches the pins
holds every site until it is reviewed and pinned again, and a row in one site
that fails qualification fails the read for all of them. The
[runbook](../operations/runbook.md#add-a-site) has the procedure.

## NetBox reader

Salvaged from the earlier scaffold and generalized to scoped collections:

- GET only, Authorization header only, `Accept: application/json`; redirects
  refused; no cookie jar; 30 second request timeout; 2 minute read timeout;
  TLS verification never disabled.
- Installation roots may carry a path prefix; `/api` suffixes, credentials,
  queries, fragments, encoded paths and `..` are refused.
- Offset pagination with `limit=200&ordering=id`. Each `next` link must keep
  the scheme, host and exact collection path; may only carry `limit`, `offset`,
  `ordering=id`, and the scope filter; and must keep the scope filter unchanged.
- Per collection: 4 MiB per page, 64 MiB total, 1,000 pages, 20,000 records.
  Pagination cycles, duplicate or non-positive IDs, an empty non-final page, a
  changing `count`, or a total that differs from `count` fail the collection.
- Only allowlisted fields are decoded; custom fields, config contexts,
  comments, URLs and every other field are dropped at decode time. Errors carry
  no response bodies or tokens.
- Custom fields are never requested, decoded, kept, logged or put in the
  snapshot digest. NetBox returns them on every device whether asked or not,
  and they can hold credentials, such as a BMC password in an `oob_password`
  field. The typed decode has no field for them, so they are discarded with
  the raw record, and nothing logs a raw record or response body. A test
  serves a synthetic `oob_password` and checks that it reaches none of the
  decoded snapshot, the digest input, the plan, the Fleet records, the
  NetBoxSource status or the controller's logs.
- No automatic retry inside a read; the controller's backoff retries the whole
  read.

A snapshot is a sequential read, not a transactional NetBox snapshot. Its
digest is the sha256 of the canonical JSON of the retained fields, so a re-read
of unchanged data yields the same digest. A device's status is a retained
field only when it is `planned` or `staged`; see
[Devices that are not installed yet](#devices-that-are-not-installed-yet).

## Host addresses

A server's host addresses let Fleet show a customer the addresses of the
machine behind their Machine. They are facts NetBox records, not evidence of
the hardware, so Fleet keeps `Device.spec.addresses` mutable and this
controller is its only writer: a renumbering, a new primary or an address
leaving `active` in NetBox updates the Device and never quarantines it.

- **Only once Fleet serves the field.** Every reconcile reads the schema Fleet
  serves, the same read as the DeviceClaim check, and plans addresses only
  when the Device spec there has `addresses` with every field written. A
  Fleet without it refuses a server-side apply that sets the field, so the
  server's Device would not be written at all. A source in `Observe` mode
  that cannot read the schema previews without addresses; one in `Create`
  mode holds, as it does for the claim check. The physical profile's Device
  schema pins are separate; the `host-addresses` pins cover Fleet with the
  field, from datum-cloud/fleet#1114 on.
- **Only active addresses are retained.** A host address in any other status
  is dropped at read, so a change among those statuses does not move the
  snapshot digest. A source that lists no `bmc.roleSlugs` reads no host
  address and keeps no device's primary IP references, so its digest does
  not move. A source with servers whose interfaces carry active addresses
  moves its digest once with this change, and again when such an address or
  a server's primary IP changes. An out-of-band IP that is also an active host
  address on its device is kept once, with its interface and status.
- **Management addresses never reach the customer.** Fleet copies every host
  address onto the customer's Machine without filtering, so this controller
  leaves out every address the mapping or NetBox marks as management: the
  out-of-band IP, an address on an interface NetBox marks `mgmt_only`, an
  address on an interface named in `bmc.interfaceNames` of any type, an
  address in a VRF listed in `bmc.vrfIDs`, and any other record of one of
  those IPs. The VRF rule is an exclusion: any other address in the global
  table or in a VRF not listed is allowed. An explicit allowlist of host-address
  VRFs would be stricter, but it would be a second list for operators to keep
  in step with every data VRF, while the mapping already names the management
  VRFs. The `mgmt_only` flag is retained only on an interface of a server in a
  `bmc.roleSlugs` role, and only when set, so a source that reads no host
  addresses keeps its digest. A source that does moves its digest once when a
  server's interface is marked `mgmt_only`, and again when such a flag
  changes.
- **A management IP is excluded on every server.** The excluded IPs are
  collected across the snapshot, not per device, and matched on the bare IP:
  a server's out-of-band IP, `mgmt_only` address or BMC VRF address recorded
  on another server's data interface, or a switch's or PDU's out-of-band IP or named BMC
  interface address recorded on a server's, would otherwise show that
  server's customer another device's management network. The server that
  loses such an address carries a note naming it. A non-server's `mgmt_only`
  addresses are not read, since reading them would move the digest of every
  source on a flag no server uses; one is excluded only when it is also that
  device's out-of-band IP or on a named BMC interface.
- **A management VRF's IP is management in every VRF.** NetBox treats VRFs
  as separate address spaces, and this controller once did too: an address
  in a VRF listed in `bmc.vrfIDs` was left out, but the same IP in another
  VRF or the global table, on the same or another server, could be a host
  address. That exception is withdrawn for management VRFs. An IP in a BMC
  VRF joins the management IPs and is matched on the bare IP like the
  others, so the same IP anywhere else is left out too, with a note on a
  server it does not belong to. A data VRF that reuses a management VRF's
  IP loses that host address; showing a customer an address that is also a
  BMC's would expose the management network, and a missing host address is
  named in the plan message where an operator can fix the record.
- **An IP on two servers is on neither.** The same IP recorded on more than
  one server in the snapshot, whatever its prefix length or VRF, is written to
  none of them, with a note on each server's plan, like an address repeated
  on one server. The servers are counted from every record of the IP on a
  server interface that the snapshot keeps, before any record is left out as
  management, inactive or invalid, so one server's left-out record of an IP
  still keeps it off every other server. The snapshot drops a server's
  inactive addresses at read, except on a named BMC interface, so those are
  not counted.

## Consuming Fleet types

Fleet's Go types are in `internal/api/inventory/v1alpha1` and cannot be
imported, and Fleet publishes no API module. Inventing a module path for Fleet
was ruled out. The controller instead:

- uses `unstructured` objects for every Fleet API call;
- keeps a minimal mirror of only the fields it writes or compares in
  `internal/fleet`, with no NetBox knowledge; and
- vendors Fleet's CRD verbatim in `test/fleet/crds`, with its source commit and
  sha256 recorded and checked by a test, so envtest proves admission.

Drift is caught in two ways: a mirror field that Fleet's schema rejects fails
the admission spec, and a field the server would prune fails the
stored-equals-candidate comparison in the same spec. If Fleet later publishes a
separate API module, `internal/fleet` can be replaced by it without changing
the plan logic.

## Configuration

`NetBoxSourceOperator` keeps the template's metrics and webhook server settings
and adds:

```yaml
fleet:
  kubeconfigPath: ""         # Milo provider project control plane
```

## Template decisions

Generated with the template's `hack/rename.sh --service-name netbox-provider
--api-group netbox.miloapis.com --kind NetBoxSource`, then:

- Removed the Remix UI, its tasks and image publishing; the example `Resource`
  kind and controller; webhooks, cert-manager, and the webhook Service (CEL
  covers validation); the one-shot `hack/rename.sh` and the `.claude`
  initialization hook, whose marker the template's `.gitignore` excludes so
  every clone would re-prompt; and `CODEOWNERS`, whose `@milo-os/platform`
  team does not apply to a `datum-labs` repository.
- Repaired rename fallout: the script's lowercase `resource` substitution
  rewrote every kustomize `resources:` key and RBAC resource list.
- Applied the Fleet defaults from `SetDefaults_NetBoxSourceOperator`, because the
  template's `task generate` never regenerates `zz_generated.defaults.go` (its
  package lacks a `+k8s:defaulter-gen` tag) and only the checked-in file runs.
- Kept the template's module path rule (`go.miloapis.com/netbox-provider`),
  Taskfile, lint configuration, instrumentation adoption test, and `ci-basic`
  workflow. Images and bundles publish to `ghcr.io/datum-labs`.
- Replaced the template's deployment tree (PDB, metrics auth roles, webhook
  Service, controller-gen ClusterRole, dev overlay, samples) with Fleet's
  layout: `config/base/{crd,manager}`, `config/overlays/management-plane`,
  `config/standalone`, `build/manager.Dockerfile`, and Fleet's bundle
  publishing. Differences are recorded in [config/README.md](../../config/README.md).
- `task standalone:deploy` installs the vendored Fleet CRDs into the local kind
  cluster before the standalone root.

## Decisions

- One deployment writes to one Milo provider project. `fleet.kubeconfigPath`
  is set per deployment, not per NetBoxSource. Serving another provider project
  means another deployment. Revisit only when one deployment needs to serve
  several projects.
- The controller's Milo identity is bound to a role with `get` and `list` on
  the physical kinds and `create` and `patch` on the kinds it writes, scoped to
  the provider project: Fleet's `fleet.datumapis.com-inventory-importer` role,
  which grants `create` and `patch` since datum-cloud/fleet#134; see
  [the importer role](fleet-contract.md#the-importer-role).

## Open questions

- Is `go.miloapis.com/netbox-provider` resolvable for a `datum-labs`
  repository, or should the module path follow the repository?
- Should a NetBoxSource accept a custom CA bundle for internally signed NetBox
  certificates?
