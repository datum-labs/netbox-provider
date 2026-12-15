# Vendored Fleet inventory CRDs

`crds/fleet.datumapis.com.yaml` is a verbatim copy of Fleet's
`config/components/inventory/crds/fleet.datumapis.com.yaml`. It is used by
tests and the local dev cluster, never deployed by this repository. Fleet
stays the owner of the schema.

| Field | Value |
| --- | --- |
| Source repository | `datum-cloud/fleet` |
| Fleet change | [datum-cloud/fleet#682](https://github.com/datum-cloud/fleet/pull/682) at its head `17da8fded4b96abf7d254852721c439dd9905d1f`, not yet in a release |
| Last commit touching the file | `d781921e285077a7dd52561d6c7044a27423e98c` |
| sha256 | `be59a864c93174ae37413fe2df147a4b6c89df940f914d30572f8098105caf97` |

This is the first schema in which a DeviceClaim names its DeviceType in
`deviceTypeRef` and its serial in `expectedSerial`; earlier releases require
`expectedIdentity` instead. Fleet's admission check that the DeviceType exists
is a webhook, which envtest does not run.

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

`fleet.ReviewedProjectSchema` is the project OpenAPI pin for Fleet release `v0.0.4`. The [offline publisher](openapi/publish.go) builds Fleet's published OpenAPI v3 document for Device, Cable and PowerFeed from `openapi/fleet-v0.0.4.yaml` alone, after checking its SHA-256, with the upstream apiextensions OpenAPI builder this module pins (`k8s.io/apiextensions-apiserver`, selectable fields enabled). The same builder supplies the five Kubernetes metadata components. No overlay or patch is applied: the pin describes the schema the Fleet release serves. A deployment that patches Fleet's inventory CRDs does not qualify against it, with the one reviewed exception below.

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

To move the pins to a later Fleet release, replace `openapi/fleet-v0.0.4.yaml` with that release's file and update together: its description above, `manifestPath` and `manifestDigest` in the publisher, and the digests here, for both pins, and in `internal/fleet/project_schema.go`. A new pin is a separate review.
