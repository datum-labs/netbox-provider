# Runbook

This runbook covers NetBoxSource conditions that need an operator. The
[design](../architecture/design.md) explains the rules behind them. Examples
use placeholder names; substitute your own namespace and source.

Every condition and record outcome is in the source's status:

```sh
kubectl -n <namespace> get netboxsource <source> -o yaml
```

`status.records` lists at most 100 records, conflicts first. The controller
logs every planned record with the same fields, so a whole plan can be read
from its logs.

## A release is pending

**Signs.** `Applied` and `Ready` are `Unknown` with reason `ReleasePending`,
and `status.pendingReleases` lists one or more records. Each listed record's
row in `status.records` is `Quarantined/NameConflict` with a message saying
its fields are not yet released.

**What happened.** In Create mode, the controller applied a new record, and
another writer created a record with the same name between the controller's
observation and its apply. Server-side apply has no create-only precondition,
so the apply merged into the other writer's record. The controller then tried
to release its fields by applying an empty configuration, and that apply
failed. Until a release succeeds, the record carries the controller's labels,
annotations and any fields only the controller set.

**What the controller does.** It retries the release on every Create-mode
reconcile, about once a minute while a release is pending. Each retry is
preconditioned on the UID recorded in `status.pendingReleases`, so it never
touches a different record that later takes the name. While the entry is
listed, the record is held as `Quarantined/NameConflict`: it is never planned
as `Unchanged` or `Update`, and nothing else is applied to it. The entry is
removed when the release succeeds, when the record is deleted or replaced by
one with another UID, or when the controller no longer owns any field on it.
After that the record is the other writer's and stays
`Quarantined/NameConflict` because it lacks the controller's labels.

In Observe mode the controller makes no writes, so entries wait, still held,
until the source is back in Create mode.

While 100 releases are pending, nothing is created.

**What to do.**

1. Read the last failure for each entry in
   `status.pendingReleases[].message`. Failures that clear on their own, such
   as an unavailable or overloaded API server, need nothing more.
2. If the failure persists, for example a denied `patch`, fix its cause. The
   controller's identity needs `patch` on the record's kind to release it.
3. Do not delete the NetBoxSource's status or edit
   `status.pendingReleases` by hand. Removing an entry before its release
   succeeds lets the next reconcile plan the other writer's record as the
   controller's own.
4. Once the list is empty, decide which record to keep, as for any
   `NameConflict`. The controller never adopts the other writer's record.

The controller records an entry in status immediately after the failed
release. If that status write also fails, the controller logs an error naming
the record's kind, name and UID, and writes nothing more in that reconcile.
The entry is written again with the reconcile's final status update. If both
writes fail, search the logs for `recording a pending release failed` and
release the named record by hand: remove the controller's labels and
annotations prefixed `netbox.miloapis.com/` and any field only the controller
set, using a server-side apply with field manager `netbox-provider` and an
empty configuration preconditioned on the logged UID.

## Cable references are undelivered or Devices stay interim

**Signs.** `CableReferencesDelivered` is `False`, with one of two reasons.

- `UndeliveredReferences`: `status.undeliveredCableReferences` is above zero,
  and the message names the first Cables, Devices and component IDs.
- `InterimDevices`: `status.interimDeviceCount` is above zero, and
  `status.interimDevices` lists the Devices with the Cables they wait for.

**What happened.** Component IDs moved, for example after a template rename
in NetBox (see the
[design](../architecture/design.md#component-ids)). A Device whose Cables must
move with it is applied with an interim that keeps the old IDs, then its
Cables, then the planned Device.

- An interim Device's Cable rewrite did not land: its outcome is unknown, or
  Fleet rejected it and it is quarantined. Until it lands, the Device lists
  each moved, cabled component twice, under the old and the new ID.
- An undelivered reference is a Cable that this plan does not write. It still
  names an ID the Device dropped: the Cable is retained after it left NetBox,
  its medium is no longer reviewed, or another writer owns it.

**What the controller does.** It retries an interim Device's Cable on every
reconcile, and drops the old IDs in the same reconcile that writes the Cable.
It never rewrites a Cable it does not plan, so an undelivered reference stays
until the Cable is fixed.

**What to do.**

1. For an interim Device, read the `status.records` row of each Cable in
   `waitingFor`. Fix what blocks it, such as an apply conflict or a missing
   `patch` permission. Outcomes that are only unknown clear on a later
   reconcile.
2. An interim Device with an empty `waitingFor` had its planned apply fail.
   If its `status.records` row is `Quarantined/Rejected`, and Fleet's message
   says a component's `name` and `type` are required, another writer owns a
   field on the component entry the move drops, such as an `assetTag`. Ask
   that writer to move the field to the new component ID, or release it. The
   next reconcile then removes the old entry. Until then the Device stays
   quarantined and `Ready` is `False`. After the first reconcile it is no
   longer listed as interim, so the interim alert below does not fire for
   it.
3. For an undelivered reference, decide what the Cable should be. Restore it
   in NetBox, or review its medium, so the controller writes it again. If
   another writer owns it, update it there to the component ID the Device
   now has.
4. Do not edit the Device's components by hand. The next Create-mode apply
   restores what NetBox records.

**Suggested alerts.** This repository ships no alert rules. These expressions
use the controller's gauges. Make each window longer than the source's
`spec.interval` (default 30 minutes), so a Device that the next reconcile
completes does not fire:

```promql
# A Device stayed interim across more than one reconcile interval.
min_over_time(netbox_provider_interim_devices[45m]) > 0

# A Cable names a component its Device no longer has.
min_over_time(netbox_provider_undelivered_cable_references[45m]) > 0
```

## Records wait for a name reservation

**Signs.** Records are `Unresolved` with reason `NameReservationLimit`, and
`status.reservedNames` holds 2,000 entries.

**What it means.** Each record this controller creates is named with a
random ID reserved in `status.reservedNames` before it is written; see
[Record names](../architecture/design.md#record-names). At most 2,000 names
are reserved at once. A large first import creates up to that many records,
and the rest wait. Each reservation is dropped once its record is observed,
so the next reconcile, a minute later, creates the next batch. This clears on
its own; nothing needs to be done while the count of created records grows.

**When it does not clear.** A reservation is never dropped because its record
is absent, so a create whose outcome was unknown is never duplicated. A record
that is never created, for example one NetBox removed before it was written,
keeps its reservation. If the list stays full while nothing is created:

1. Put the source in `Observe` mode, and make sure no other importer runs for
   its `sourceID`.
2. For each entry, look for a Fleet record of its `kind` with its `name` in the
   target namespace. A record that exists must keep its entry until the
   controller observes it with this source's labels; if it exists without
   them, another writer has the name and the source record is quarantined as
   `NameConflict`.
3. Remove only entries whose record does not exist and whose source record
   NetBox no longer has, or that the plan no longer creates, by editing the
   status subresource. Removing the entry of a create whose outcome is unknown
   can duplicate the record.
4. Set `mode: Create` again.

## Review a BMC endpoint change

Fleet sends a Device's credentials and power commands to its BMC endpoint, so
every change this controller writes leaves a record. Each applied change
records a `BMCEndpointChanged` Event on the NetBoxSource, naming the Device,
its NetBox record, and the old and new endpoint (`none` when there was or is
no endpoint):

```sh
kubectl -n <namespace> events --for netboxsource/<source> | grep BMCEndpointChanged
```

The controller also logs `BMC endpoint changed` with `name`, `source`, `from`
and `to`, which outlasts the Event's retention. A first write is not a change
and records nothing. If the new endpoint is not the BMC you expect, correct
the address in NetBox; the next reconcile writes it back and records that
change too.

## Import planned slots

**Signs.** A device's row in `status.records` is `Excluded/AwaitingIdentity`,
and its DeviceClaim is `Created`, `Unchanged` or `Updated`.

**What happened.** NetBox says the device is not installed yet (status
`planned` or `staged`) and records no reviewed chassis serial. The controller
records the planned slot as a DeviceClaim and does not create a Device. This
is not a fault and does not need review. The
[design](../architecture/design.md#devices-that-are-not-installed-yet) has
the rule.

**To import a planned slot** that the mapping lists as `Excluded` because it
is not installed:

1. In the mapping, change the device from `classification: Excluded` to
   `Physical`, with the `serialMeaning` and `placement` you would review for
   the installed machine. Set a new `revision`.
2. Read the plan in `Observe` mode. The claim is `Create` and the device's
   record is `Excluded/AwaitingIdentity`. Check the placement: Fleet keeps a
   claim's placement immutable, so a slot that may still move is better left
   `Excluded` until its position is settled.
3. Leave the device in NetBox as it is. When its serial is recorded, or its
   status becomes installed, the next reconcile creates the Device against
   the same claim. Nothing in the mapping changes at arrival.

A serial recorded in NetBox before delivery creates the Device at once, with
that serial. If the Device must not exist before the machine is on site, keep
the device `Excluded` until then.

**A placeholder Device already exists.** If the device was imported while
planned by an earlier release, an unidentified Device is bound to the claim,
and the record's message names it. The controller never deletes it. When a
serial is later recorded, the Device is `Quarantined/ImmutableChanged`. Fleet
keeps identity immutable, so the placeholder has to be removed in Fleet by
whoever owns that inventory before the identified Device can be created;
the next reconcile then creates it.

## A claim has no DeviceType

**Signs.** A device's DeviceClaim is `Unresolved/DeviceTypeUnavailable` or
`Unresolved/DeviceTypeHeightMismatch`. A Device not yet in Fleet is
`Unresolved/DependencyBlocked`; a Device already in Fleet is still updated.

**What happened.** Fleet requires every DeviceClaim to name its DeviceType,
and the controller has not written one for the device's NetBox type. The
claim's message names the DeviceType or Manufacturer that is not written and
its reason, such as `ModelKeyCollision`, `CatalogDuplicate` or
`CanonicalNameInvalid`, or the DeviceType that is missing, being deleted or
records another height than the claim's rack units. Fleet would refuse such a
claim, so it is not sent. A claim already in Fleet keeps the type it names.

**To resolve it**, fix the cause the message names in NetBox, or settle the
duplicate in Fleet as the [design](../architecture/design.md#hardware-catalog)
describes. The next reconcile writes the DeviceType, then the claim and the
Device, both naming it.

**Fleet does not serve the reference yet.** A source in `Create` mode reports
`Applied=Unknown` and `Ready=False` with reason `ClaimSchemaUnqualified` and
`physical Fleet claim schema predates deviceTypeRef; deploy Fleet with fleet#682 first`.
It has written nothing. Deploy a Fleet with datum-cloud/fleet#682; the source
checks again at the poll interval and proceeds. To see what Fleet serves, save
the document as in step 1 of
[Requalify after a Fleet schema change](#requalify-after-a-fleet-schema-change);
the publisher's `-served` output ends with a `claim` line.

**After Fleet requires the reference.** Claims written before Fleet required
`deviceTypeRef` have none. Each is an `Update` on the next reconcile, which
adds the reference in place; nothing needs to be done. A claim Fleet's
admission still refuses, for a reason the plan could not see, is
`Quarantined/Rejected` with Fleet's message.

## Requalify after a Fleet schema change

**Signs.** A source in project OpenAPI mode holds with `physical Fleet schema
unqualified`, or `check-schema-access --project-openapi-v3` reports an
inventory pin mismatch.

**What happened.** Fleet now serves a Device, Cable or PowerFeed schema that
the configured `physicalFleetSchemaSHA256` does not describe.

**To requalify:**

1. Save the document Fleet serves, read-only, with the manager's project
   kubeconfig:
   `kubectl --kubeconfig <project-kubeconfig> get --raw /openapi/v3/apis/fleet.datumapis.com/v1alpha1 > served.json`.
2. From a checkout of the release you run, print its digests:
   `(cd test/fleet/openapi && go run . -served /absolute/path/to/served.json)`.
3. Find the combined digest among the
   [reviewed pins](../../test/fleet/README.md#later-fleet-schema-pins). If it
   is there, set `physicalFleetSchemaSHA256` to it. If it is not, the schema
   needs review and a release that adds its pin; never configure an observed
   digest that no release lists, because the manager refuses it.

## Observe the shared pinned-site source

One source can be pinned to between 1 and 64 NetBox sites. The pinned sites
must be exactly the sites in the source's `spec.scope.siteIDs`, in any order.

Run this only after a reviewed image containing the command is already running.
Use independently reviewed source, mapping and schema pins, not values derived
automatically from this observation. Leave the existing Create source, its
site mappings and operator configuration intact. In particular, **do not set
the operator's single-site physical profile**. No token or kubeconfig is an
argument; the process resolves both clients and the referenced Secret inside
the existing manager container.

```sh
kubectl -n "$MANAGER_NAMESPACE" exec deploy/netbox-provider-manager -c manager -- \
  /netbox-provider observe-shared-physical --config=/etc/netbox-provider/manager/config.yaml \
  --namespace="$SOURCE_NAMESPACE" --source="$SOURCE_NAME" --source-uid="$SOURCE_UID" \
  --source-id="$SOURCE_ID" --source-url="$SOURCE_URL" --target-namespace="$TARGET_NAMESPACE" \
  --site-ids="$SITE_IDS" --mapping-revision="$MAPPING_REVISION" \
  --source-schema="$NETBOX_SCHEMA_SHA256" --fleet-schema="$PROJECT_SCHEMA_SHA256"
```

`$SITE_IDS` is every site ID of the source scope, comma-separated, such as
`1,2,3`. A list that leaves out a scoped site, names a site outside the
scope, repeats a site or is empty is rejected before any read.

The command qualifies project OpenAPI without a CRD fallback. It reads the
served schema as the shared write does: it fails where the write would hold for
an unqualified DeviceClaim, and plans Device addresses exactly when Fleet
serves them, so a converged source reports no address updates. It qualifies
and checks NetBox rows separately for each site, rejecting overlapping local
IDs. Only after every site succeeds does it read catalog and referenced data for
the union and run the production planner once against the whole Fleet namespace.
A row in one site that fails qualification fails the observation for every
site; there is no per-site result.
This keeps identity collisions, dependencies and missing records source-wide.
Pending releases remain held. No status, release, inventory or lease is written.
Only aggregate candidate actions, non-candidate source records and retained
records are reported. Exit zero means the comparison completed, not that every
candidate is eligible. Failure yields no partial plan. The existing controller
can continue ordinary Create independently; `writes=0` describes the command only.

**Enablement is not implemented by this command.** Record the image revision,
reviewed pin references, exit status and aggregate summary. Do not enable from
counts alone. A separate provider and staging review must preserve the single
writer and ordinary import, retain exact inputs before effects, evaluate holds
and recompute against fresh UIDs/resource versions (including after conflicts).
Reobserve after an authorized apply to verify convergence; do not infer it from
this diagnostic. Do not create a second source or grant broader permissions.

### Enable or stop shared physical reconciliation

The manager has a separate, default-off `fleet.sharedPhysicalWrite` option.
No overlay enables it. Its presence routes the existing source through one
combined plan for ordinary creates, ordinary updates and physical fields;
it is not a second controller. A mismatch on the configured source key or
source ID holds that source rather than falling back to ordinary Create.

1. Obtain provider review and separately review the staging configuration.
   Run `observe-shared-physical` under the deployed identity, using the exact
   source, every mapped site and independently reviewed schema pins. Review
   held and retained records, not just update counts. Check for pending
   releases: the qualified shared writer spends an entire pass retrying only
   those releases. It re-reads ownership and checks the recorded Fleet UID;
   a replacement is never patched. A fresh observation is required before
   any forward apply. Do not clear status by hand or switch to ordinary Create
   to drain the queue.
   Repeat Observe with this release: earlier enrichment-only counts did not
   authorize ordinary creates. The new `creates` count covers baseline records;
   physical fields are added only after an existing binding is qualified.
   The `updates` count includes ordinary changes to qualified Devices, Cables
   and PowerFeeds, such as Cables moving onto a breakout lane of their port.
   Earlier releases held these as `PhysicalProjectionUnqualified`.
   A Device an earlier release left interim records the planned digest over
   its interim components, so shared mode cannot prove it: it stays held as
   `PhysicalProjectionUnqualified` and needs review. Ordinary Create does not
   release it either while it or its Cables carry physical fields this
   controller applied, because ordinary Create holds those records too.
2. Verify there is exactly one writer deployment for this inventory and all
   revisions use the same leader-election namespace and Lease. Retain its
   existing source, `Create` mode, `Operator` writer, service account, mounted
   project kubeconfig and field manager. Drain any independent writer first;
   the Lease cannot fence a different installation using a different lock.
3. In that manager's config set `fleet.physicalFleetSchemaMode: ProjectOpenAPIV3`,
   `fleet.physicalFleetSchemaSHA256` and `fleet.physicalSchemaSHA256` to the
   qualified pins. Leave `fleet.physicalSourceID` unset (single-site profile).
   Set `fleet.sharedPhysicalWrite` with **all** of: `namespace` (same as
   `--namespace`), `name`, `uid`, `generation`, `sourceID`, `url`, `target`,
   `sites` (every numeric site ID of the source scope), `mappingRevision` and `mappingResourceVersion`
   (opaque string). Pin the live source generation and mapping version you
   reviewed; do not resolve them dynamically in the manifest. Restart under
   the existing lease. A changed mapping or source requires renewed review.
   The manager refuses to start when `sites` is empty, repeats a site, holds
   an ID that is not positive or lists more than 64 sites.
4. Check `status.lastObservation`, `SharedPhysicalAuthority`, `Applied` and
   `Ready`. Before SSA the manager retains the snapshot digest, mapping
   revision and authority digest. It rechecks source and mapping versions
   before effects and uses observed Fleet UIDs and resource versions for
   updates. A second complete read must verify each successful write against
   the same UID and find no remaining creates or updates. Rerun independent
   Observe to confirm convergence and review all remaining holds. Unknown
   is not success, nor is inventory convergence evidence of free capacity.
5. To stop: suspend the source and drain the manager, verifying the old
   leader has stopped before removing the option or rolling the binary back.
   Suspension cannot cancel an already submitted API request. If a create
   raced another writer, the in-flight reconcile still attempts to release
   its own fields at the UID and version returned by that apply. A failed
   release stays on the original source; suspended reconciles do not retry it.
   To recover, keep shared mode configured, requalify every pinned site and the
   mapping, and review and pin the resumed source generation under the same
   Lease. Resuming authorizes normal shared writes after cleanup and a fresh
   plan; keep it suspended if those writes are not approved. Inspect Fleet
   and pending releases read-only. Do **not** delete or reverse-apply inventory.
   Keep the source suspended or in Observe while reviewing the ordinary plan:
   omitting previously owned fields in SSA can remove them. Resume ordinary
   Create only after that change is explicitly accepted; do not clear holds,
   change identity, or start an overlapping writer as a rollback shortcut.

### Add a site

Add a site to the existing source. Do not create a second source for it: the
[design](../architecture/design.md#safety-rules-and-how-they-are-enforced)
has the reason.

> [!IMPORTANT]
> All sites of the source share one plan. From step 3 until step 6 takes
> effect, **every** write for the source is held, including writes for the
> sites already imported. Once the new site is pinned, a row in it that fails
> qualification holds every site, not only the new one.

1. Deploy an image that accepts the number of sites you will pin. An image
   that accepts only two sites holds the source for as long as a third is
   pinned.
2. Check that the Fleet Site and Facility for the new site already exist. The
   controller creates neither, and maps the NetBox site only to the Facility.
   A site whose Facility is missing leaves its records `Unresolved`.
3. Edit the mapping in one change: add the `facilities[]` entry that maps the
   new NetBox site to its Facility, add a `devices[]` entry for each device
   to import, and set a new `revision`. Writes are held from this edit: the
   mapping no longer has the pinned revision or resource version.
4. Add the site ID to the source's `spec.scope.siteIDs`. The pinned sites no
   longer match the scope, so the source stays held, with
   `Applied=Unknown` and the message
   `shared write authority does not match source`. Nothing is written,
   retained or removed while it is held.
5. Run [`observe-shared-physical`](#observe-the-shared-pinned-site-source)
   with every site ID in `--site-ids` and the new `--mapping-revision`.
   Review the summary. `creates` should cover only the new site's records,
   plus any DeviceType or Manufacturer no existing site uses. A type or
   manufacturer an existing site already uses is not created again.
   `retained` should not grow. An `updates` count means an existing site
   changed in NetBox while held; review it as you would any update. A
   failure names no site: fix the NetBox rows or the mapping for the new
   site and run it again.
6. Re-pin `fleet.sharedPhysicalWrite` in the manager config: `sites` (every
   site ID), `generation` (the source's new `metadata.generation`),
   `mappingRevision` and `mappingResourceVersion`. All four changed. Restart
   under the existing Lease.
7. Verify as in step 4 of
   [the enable procedure](#enable-or-stop-shared-physical-reconciliation):
   `Applied=True`, and the records of the earlier sites keep their UIDs. Run
   `observe-shared-physical` again and expect `creates=0 updates=0`.

**To roll back before step 6**, take the site ID out of the scope and restore
the mapping. The source generation and the mapping resource version have
still changed, so re-pin `generation`, `mappingRevision` and
`mappingResourceVersion` for the earlier sites and restart. Nothing was
written for the new site.

**To roll back after step 6**, take the site ID out of the scope, observe and
re-pin the earlier sites in the same way. The new site's records stay in
Fleet and are reported as `RetainedMissingSource`. The controller never
deletes them; whoever owns that inventory removes them in Fleet if they must
go. Do not point a second source at the site instead.
