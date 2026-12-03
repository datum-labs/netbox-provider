# Vendored Fleet inventory CRDs

`crds/fleet.datumapis.com.yaml` is a verbatim copy of Fleet's
`config/components/inventory/crds/fleet.datumapis.com.yaml`. It is used only by
tests and the local dev cluster, never deployed by this repository. Fleet stays
the owner of the schema.

| Field | Value |
| --- | --- |
| Source repository | `datum-cloud/fleet` |
| Source | `feat/manual-inventory-records` with datum-cloud/fleet#106, #107 (hardware catalog), #110 (unidentified-device marker), #134 (importer role), and the Device lifecycle, template chassis face and DeviceType faceplate layout fields |
| Branch head when vendored | `6398b46ad2ad0d76b6ee2e55e3923186bd8ed04c` (`feat/manual-inventory-records`) |
| Last commit touching the file | `5e67e972c37ad3c28b5bf9365c4e873c5dee016f` |
| sha256 | `6609923b6df7743d75861eb62edffb9a96d47b2ddab2c6a548404f0c7be8d971` |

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
