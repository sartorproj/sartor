# Upstream CRDs

The presets in [`internal/targetkind/presets`](../../internal/targetkind/presets) name fields of other projects' resources. The tests compare them with the CRDs of those projects, so that a moved field is noticed.

`sources.json` pins the CRDs: the repository, a release tag, the files and their SHA-256 checksums. Run from the repository root:

```bash
make upstream-crds         # download the pinned files to bin/crds
make update-upstream-crds  # pin the newest release of each operator first
go test ./internal/targetkind/...
```

An entry with `"fixed": true` keeps an older release that is tested besides the newest one, for operators whose clusters still serve an older API version. `-update` doesn't move it.

To add an operator, add an entry with an empty `sha256` and run `make update-upstream-crds`. `preset` is the name of the preset. The entries of Flux have no preset: their CRDs are for the tests of `spec.flux`.

## Licenses

The files are downloaded and not part of this repository, because their licenses differ: Apache 2.0 for most operators, MPL 2.0 for RabbitMQ and the Elastic License 2.0 for ECK. `sources.json` has the license of each.
