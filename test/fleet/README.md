# Vendored Fleet inventory CRDs

`crds/fleet.datumapis.com.yaml` is a verbatim copy of Fleet's
`config/components/inventory/crds/fleet.datumapis.com.yaml`. It is used by
tests and the local dev cluster, never deployed by this repository. Fleet
stays the owner of the schema.

| Field | Value |
| --- | --- |
| Source repository | `datum-cloud/fleet` |
| Fleet commit | `888a5ee95bf069de36405acd0b70a2fb26a309d4` on `main`, the merge of [datum-cloud/fleet#1132](https://github.com/datum-cloud/fleet/pull/1132), not yet in a release tag |
| Last commit touching the file | `6966466ae68cc681c1bdb04d4ac738fa1575a9f4` |
| Git blob | `04b66ba000a1e384b93a15cdc99bd3ef8a5a5190` |
| sha256 | `a284fd8720f515e95f5fc278fb700581da9ff575ecb0d1e46a045f7b500535e7` |

A Device lists its host addresses in `spec.addresses`, which this controller
writes, as since datum-cloud/fleet#1114. Device status also records, in
`observedSpec`, the spec its conditions were computed against, which this
controller does not write. A DeviceClaim names its
DeviceType in `deviceTypeRef` and its serial in `expectedSerial`, as since
datum-cloud/fleet#682; earlier releases require `expectedIdentity` instead.
Fleet's admission check that the DeviceType exists is a webhook, which envtest
does not run. The same file is vendored as
[`openapi/fleet-main-888a5ee9.yaml`](openapi/fleet-main-888a5ee9.yaml), the
`observed-spec` manifest below, so the pins built from it stay put when this
fixture is next re-vendored.

`openapi/fleet-v0.0.4.yaml` is the same file from Fleet release
[`v0.0.4`](https://github.com/datum-cloud/fleet/releases/tag/v0.0.4)
(`09844f3e38c8a3c5226e1472a843a48271eee5d6`; last commit touching it
`f856a32f9565e62e2a9dcba7ca744ed7d34ac627`), sha256
`e513be4600bdb69bdbcd25ed46851e1822b10278dd3de63da3e79951c5695846`, also
verbatim. The project OpenAPI pins below are built from it, and a disposable
envtest server installs it to show that claims written under it are repaired
after Fleet moves to the current schema.

Fleet's Device CRD enables the status subresource and declares only the fields
BMC discovery writes there. The envtest suite reads this file and, in memory
only, lets `Device.status` keep unknown fields, so its tests can show that a
status another writer filled survives this controller's applies. The file
itself stays verbatim.

The envtest suite checks the sha256, so re-vendoring must update this table and
`vendoredFleetCRDDigest` in `internal/controller/admission_test.go` together.
Point the table at the Fleet release that ships the file once there is one.
To re-vendor, copy the file from the chosen Fleet commit without editing it, then
run the [test commands](../../README.md#development).

## Unreleased physical projection candidate

[The candidate manifest](review-candidate/fleet.datumapis.com.yaml) is separate from the released fixture above. It is the unmodified file from the reviewed Fleet working tree based on `deadbe40399819d0b4eb5b14e306ffd850287d85`, **not** the manifest at that commit or a published release. The file diff matched the CRD hunk in the local combined Fleet review patch `fleet-full.patch` (patch SHA-256 `39eb273cb45ab5e270bcd9a5aa5ec63a078188d8704220b0953f4dbe1f902525`). Candidate blob: `202c8db9d4a30fdc9343c37f8c93f2d06bd24b46`; file SHA-256: `e38954265ea45d6ea1b7539fae68e4462c55663d1744fe7d8964708b43271f06`.

The projection and staged-ownership regressions verify the file digest and install it in a separate disposable envtest server. No synthetic schema fields or status overrides are applied there. The candidate predates the claim's `deviceTypeRef`, which this controller now writes, so that server takes its DeviceClaim CRD, in memory only, from the vendored fixture above; the projection under review covers only Devices, Cables and PowerFeeds. The ordinary suite and standalone manifests use the released fixture.

## Released project OpenAPI pin

`fleet.ReviewedProjectSchema` is the project OpenAPI pin for Fleet release `v0.0.4`. The [offline publisher](openapi/publish.go) builds Fleet's published OpenAPI v3 document for Device, Cable and PowerFeed from `openapi/fleet-v0.0.4.yaml` alone, after checking its SHA-256, with the upstream apiextensions OpenAPI builder this module pins (`k8s.io/apiextensions-apiserver`, selectable fields enabled). The same builder supplies the five Kubernetes metadata components. No overlay or patch is applied: the pin describes the schema the Fleet release serves. Fleet releases through `v0.0.16` ship the same inventory manifest, so the pin and the UUID completion pin below cover them too. A deployment that patches Fleet's inventory CRDs does not qualify against it, with the one reviewed exception below.

| Digest | Value |
| --- | --- |
| Combined (`ReviewedProjectSchema`) | `ca117940bb164de35ba63a6717c12e9830f4eb13c969913732c7d3ed1537c392` |
| Inventory components | `e86fc89967569bad74abe64e2495eded308c829b5de773a8f868d3d215432948` |
| Metadata components | `af3230fdcd460d542a2a300e92e8bc110de9c7fd9f43391445007c8f8f7eef2b` |

### UUID completion pin

`fleet.UUIDCompletionProjectSchema` covers the same release with one patch to the Device CRD, [`device-uuid-completion.patch.json`](openapi/device-uuid-completion.patch.json). The patch lets a Device that has a serial and no system UUID gain that UUID once, with every other identity field unchanged. A deployment that applies exactly this patch names this pin. The publisher checks the patch's SHA-256 before applying it.

| Digest | Value |
| --- | --- |
| Patch file | `225e66c230c7c875757892da4823b88d0d59f5078de2bba7c1a2a4814993844c` |
| Combined (`UUIDCompletionProjectSchema`) | `35f985b50498c1403d10af1b7d6b40d36d0f63188a1543d66a7711353b545da8` |
| Inventory components | `6a0ef525f16ec14a5c49082bd341ea830531654889e5560f3f1912edc3fe96b1` |
| Metadata components | Same as the release |

The reproduction matches a server only when that server builds OpenAPI with the same apiextensions and kube-openapi versions. Before enabling writes against a Fleet deployment, run `netbox-provider check-schema-access --project-openapi-v3` there; a failure names whether the inventory or the metadata components differ.

From the provider root, run `go test -count=1 ./test/fleet/openapi`. To inspect the source-built JSON, run `(cd test/fleet/openapi && go run .)`, adding `-uuid-completion` for the patched document. None of these commands contacts a cluster. The test exercises the actual qualifier against both documents and rejects the other pin, the candidate pin and single-component description drift.

## Later Fleet schema pins

Fleet's later inventory CRDs change the Device schema, so a deployment that
serves them does not qualify under the release pins above. Qualification
digests only Device, Cable and PowerFeed and their metadata components, so a
DeviceClaim change alone, such as datum-cloud/fleet#682's, never moves a pin;
a Device change does. Each manifest below is reproduced unpatched and with the
UUID completion patch, which still applies to it. The patch file is the same
identity rule replacement a deployment applies to its Device CRD, and the
release pin with the patch reproduces the digest such a deployment serves
today. The metadata components are
the same as the release's.

The publisher also builds DeviceClaim, which no pin covers. A source in
`Create` mode writes nothing until the DeviceClaim Fleet serves has
`deviceTypeRef` and no `expectedIdentity`. The release documents fail that
check and the `claim-model`, `inventory-size`, `zero-u-side`, `raid-drive`, `external-workload`, `host-addresses` and `observed-spec`
documents pass it, which `TestQualification` asserts for each pin.
`TestQualification` also asserts that only the `host-addresses` and
`observed-spec` documents serve the Device `spec.addresses` this controller writes, so only under their
pins are addresses planned.

| Manifest | Source | Combined pin (unpatched) | Combined pin (UUID completion) |
| --- | --- | --- | --- |
| `claim-model`: [the manifest](openapi/fleet-main-8ff96af1.yaml) | Fleet v0.0.17, `8ff96af1`, the merge of datum-cloud/fleet#682, sha256 `559bc0f7d5841f83f79fa7aedf28db68990f44170c6f62a1735128a743297414`, the envtest fixture until datum-cloud/fleet#1114. A Device names its function, and its status records drives that are absent and the last BMC credential sent. `main` at `f8698013`, just before the merge, serves the same three components | `ClaimModelProjectSchema` `e894c17b9ce65c87099661985fa277453432dad954f5070e7441f51aa81a38f8` | `ClaimModelUUIDCompletionProjectSchema` `7516818ee8b018d263464559830a0090ce4f9687f4f866586549b9091470b4d8` |
| `inventory-size`: [the manifest](openapi/fleet-main-4ab56c78.yaml) | Fleet `main` at `4ab56c78`, after datum-cloud/fleet#674. Device status also records a System's processors and memory. The importer writes neither | `InventorySizeProjectSchema` `10fd4642a762ec047011ae209a5f8a2e71b17292c408fd5b82482a6dd5a4887e` | `InventorySizeUUIDCompletionProjectSchema` `5141dc927f688b34a0d53a82c9905dec64a5fa2e1d7834d46c2e7d691ba3375a` |
| `zero-u-side`: [the manifest](openapi/fleet-main-7ee66c1b.yaml) | Fleet `main` at `7ee66c1b`, the merge of datum-cloud/fleet#851. A Device's reported placement names a rack `side` in place of a free-text `mount`, and a DeviceClaim's `ZeroU` scope replaces `NonRackUnitMount`. The importer writes none of them | `ZeroUSideProjectSchema` `4fd2107d5fc2fe320795f5ee2d82645c62a9d585ddd9cdec4ec3d592385c8821` | `ZeroUSideUUIDCompletionProjectSchema` `867ff396f661654aa35800e3161a730c25de7bf8fa0052e8fbcdc1f27c14741f` |
| `raid-drive`: [the manifest](openapi/fleet-main-fa212a15.yaml) | Fleet v0.1.9, `main` at `fa212a15`, the merge of datum-cloud/fleet#884. A drive in a Device's reported storage can be marked `behindRAIDController`, hidden from the host until a RAID volume exists. The importer writes no Device status. The manifest also gives a DeviceType a display-only `hardware` field, which no pin covers and the importer does not write | `RAIDDriveProjectSchema` `b7dcc6f1e0bb8688249459e5efc1b29cc25428f25cddfba1297f1de907594d42` | `RAIDDriveUUIDCompletionProjectSchema` `d0868f9fc10e5cbb9c6062cf456b4bce4f187587a7448cc61cf6433609f3de0d` |
| `external-workload`: [the manifest](openapi/fleet-pr-954-35589b92.yaml) | datum-cloud/fleet#954 at `35589b92`, not merged. Staff can record on a Device a workload Fleet did not install, and Fleet then protects that server. The importer does not write the field, and an import keeps what staff recorded. If the merged manifest differs, replace this row and its pins before a release | `ExternalWorkloadProjectSchema` `040918a4c91a30da727e5ff3b92ed8ba75c5fb2f7a02a438ec371545cbbb4d13` | `ExternalWorkloadUUIDCompletionProjectSchema` `d4a0c28cd4d1ff3aad35cf2f1b8cf91a36edf9a564c0557a0e651acf3f001527` |
| `host-addresses`: [the manifest](openapi/fleet-main-014d231e.yaml) | Fleet `main` at `014d231e`, the merge of datum-cloud/fleet#1114, the envtest fixture until datum-cloud/fleet#1132. A Device's spec lists its host addresses, which the importer writes once Fleet serves them. Device status also records a power-only read and a boot override, from datum-cloud/fleet#1059, which no earlier pin covers and the importer does not write | `HostAddressesProjectSchema` `1c7af6508021e69a9d341d49dd270982b587d9447a6023ec36887fd4bd42d625` | `HostAddressesUUIDCompletionProjectSchema` `482fae4f349f9d95ef34b6705533bc71098ca0f0083827deb6ff349432d6a82e` |
| `observed-spec`: [the manifest](openapi/fleet-main-888a5ee9.yaml) | Fleet `main` at `888a5ee9`, the merge of datum-cloud/fleet#1132, the same file as the vendored fixture. Device status also records the generation and digest of the spec its conditions were computed against, so an address edit does not make BMC discovery look stale. The importer does not write it, and plans host addresses here as under `host-addresses` | `ObservedSpecProjectSchema` `eff7134176ac884329445068c164f34c5f2a47285e078e232efcc774606ecd31` | `ObservedSpecUUIDCompletionProjectSchema` `e0bdd2aee751e88291ebeffb45b7e8b738328e6e095c6d9cd1749ebdb6a673c6` |

`internal/fleet/project_schema.go` keeps every pin with its inventory and
metadata subset digests. The publisher builds any manifest with
`-manifest <name>`, adding `-uuid-completion` for the patched document and
`-digests` to print the three digests instead of the document. Before naming a
pin in a deployment's configuration, compare the document the deployment
serves with it: save the response of
`GET /openapi/v3/apis/fleet.datumapis.com/v1alpha1` from the project
control plane, then run `(cd test/fleet/openapi && go run . -served <file>)`.
The last line it prints, `claim`, says whether the document's DeviceClaim is
the shape this release writes.
The combined digest must equal a pin above. A digest that matches no pin is not
a pin: the schema it describes needs review and a release that adds it.

To learn the digest before a deployment serves it, render the deployment's
Fleet CustomResourceDefinitions with its patches applied and run
`(cd test/fleet/openapi && go run . -crds <file>)`. It builds the document from
that file with no digest check on the input, so its output says what Fleet will
serve, not that anyone reviewed it.

`TestReviewedPinsStayAccepted` holds every pin as a literal, so changing or
dropping one fails. A deployment whose configuration names a dropped pin writes
nothing, so remove a pin only after every deployment has moved off it.

To add a pin, vendor the Fleet manifest verbatim and update together: the
`manifests` table in the publisher, the `pins` table in its test, the tables
here, `internal/fleet/project_schema.go`, and the list in its test. A new pin is a separate review.
