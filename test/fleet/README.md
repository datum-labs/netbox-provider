# Vendored Fleet inventory CRDs

`crds/fleet.datumapis.com.yaml` is a verbatim copy of Fleet's
`config/components/inventory/crds/fleet.datumapis.com.yaml`. It is used only by
tests and the local dev cluster, never deployed by this repository. Fleet stays
the owner of the schema.

| Field | Value |
| --- | --- |
| Source repository | `datum-cloud/fleet` |
| Source | `feat/manual-inventory-records` with datum-cloud/fleet#106, #107 (hardware catalog), #110 (unidentified-device marker), #134 (importer role), and the Device lifecycle, template chassis face and DeviceType faceplate layout fields, the physical inventory backport from datum-cloud/fleet#302, the Cable end `breakoutLane` from datum-cloud/fleet#373, the Device `role` from datum-cloud/fleet#408, and its replacement by `DeviceType.spec.class` and `Device.spec.function` from datum-cloud/fleet#425 (unmerged; the branch is `kevwilliams/w1-devicetype-role`, based on `feat/manual-inventory-records`) |
| Branch head when vendored | `85fd865ae366f8395f3ab06a8d194289b764786c` (`kevwilliams/w1-devicetype-role`, datum-cloud/fleet#425, rebased onto the rewritten `feat/manual-inventory-records`) |
| Last commit touching the file | `85fd865ae366f8395f3ab06a8d194289b764786c` |
| sha256 | `67de5185a616b6cbf21d34b36d53e163a0bb6edb1449747baf915ec10e214515` |

Fleet's Device CRD enables the status subresource but declares `status` as an
empty object, which prunes every status field. The envtest suite reads this file
and, in memory only, lets `Device.status` keep unknown fields, so its tests can
show that a status another writer filled survives this controller's applies.
The file itself stays verbatim.

The envtest suite checks the sha256, so re-vendoring must update this table and
`vendoredFleetCRDDigest` in `internal/controller/admission_test.go` together.
To re-vendor, copy the file from the chosen Fleet commit without editing it, then
run the [test commands](../../README.md#development).

## Unreleased physical projection candidate

[The candidate manifest](review-candidate/fleet.datumapis.com.yaml) is separate from the older vendored fixture above. It is the unmodified file from the reviewed Fleet working tree based on `deadbe40399819d0b4eb5b14e306ffd850287d85`, **not** the manifest at that commit or a published release. The file diff matched the CRD hunk in the local combined Fleet review patch `fleet-full.patch` (patch SHA-256 `39eb273cb45ab5e270bcd9a5aa5ec63a078188d8704220b0953f4dbe1f902525`). Candidate blob: `202c8db9d4a30fdc9343c37f8c93f2d06bd24b46`; file SHA-256: `e38954265ea45d6ea1b7539fae68e4462c55663d1744fe7d8964708b43271f06`.

The projection and staged-ownership regressions verify the file digest and install it verbatim in a separate disposable envtest server. No synthetic schema fields or status overrides are applied there. The ordinary suite and standalone manifests still use the older fixture.

## Published backport

On December 3, 2026 the provider's configured project route returned Milo version `v1.37.3-milo.0.0.0-main-20261203-105245+55ffd511279bc65fde0a530b23a332901267496a` at `/version`. The serving pods' image digest `sha256:284819bdf09d4cc78a448c7b25a14f75ea35fbd1f5171cc69e149f6e889e468f` identifies the same source revision. The management cluster version is not evidence for this reference.

The [offline publisher](backport/publish.go) checks both input files before use:

- `datum-cloud/fleet` `385a30dd385f383c239d59f67b9f9532e40712c8`, `config/components/inventory/crds/fleet.datumapis.com.yaml`, SHA-256 `1773a866539ef2f024ba194c73efb5f1728e31b8ad4fe2ff99393c1fd4c32156`. It was the vendored fixture above until the class and function were vendored. The current fixture adds `DeviceType.spec.class` with DeviceType's printer columns and selectable field, `Device.spec.function` with its printer column and selectable field, their descriptions, and the rewritten base's stricter `bmc.endpoint` rule (an https host and optional port only). Compared with the earlier reference from `a164acca13a4c27ebf496b662ff92f6c794f1685`, only the Cable component differs: a Cable end gains `breakoutLane` and the rule that two ends on one port name different lanes. Device, PowerFeed and the five metadata components are unchanged.
- `datum-cloud/infra` commit `79b1007670e531fa7fb581fdacef6ca772de5c04`, `apps/fleet-system/staging/device-uuid-transition.patch.yaml`, SHA-256 `6a6edbb624e83f1fd6f961d7071dbc579e8484efa9ab6ab06a365c3e952c7dd6`. Its guarded JSON patch matches the Device patch in `reconciliations.yaml`; the other target patches do not modify the selected CRDs.
- At the Milo revision above, `cmd/milo/apiserver/{config,server}.go` wires the upstream apiextensions server. Its `go.mod` pins apiextensions/apiserver and apimachinery `v0.37.3` and kube-openapi `v0.0.0-20260721132016-d427ff9ee9ad`. Upstream's OpenAPI v3 controller calls `BuildOpenAPIV3` with selectable fields enabled and merges the results. The same code supplies the five metadata schemas; none are copied from discovery.

From the provider root, run `go test -count=1 ./test/fleet/backport`. To inspect the source-built JSON, run `(cd test/fleet/backport && go run .)`. Neither command contacts a cluster. The test exercises the actual qualifier and rejects the candidate pin and single-component description drift. Comparison with the project endpoint after reproduction confirmed equality of all eight components, not just their `spec` fields.

Compared with the 1.31.0 candidate, all three inventory components gain the selectable-fields extension. Cable and PowerFeed have no other change. Device also gains the guarded serial-only UUID completion rule and a structured, described discovery status in place of the candidate's empty status schema. This is a real validation and status difference, not permission for the provider to write either field. In metadata, ObjectMeta changes schemas for annotation/label values and items in finalizers, managedFields and ownerReferences. The other four metadata components match. The full descriptions, status, defaults, references and ownership semantics remain part of the digest.
