# Loading a reviewed benchmark snapshot

The companion **local** repository `dfs-benchmarks` contains the original public
tree. The initial commit is `7b641c4917a7a33b2c0e792552d928e15e637618`.
The evaluator pins the [manifest](SHA256SUMS) SHA-256:
`d6954372bf1516381275e067d42feff27679a245e66f26e18366d61b7e30fec5`.
No remote, private tasks or model credentials are required.

From the evaluator checkout, with the asset repository as a sibling:

```sh
go run -mod=readonly . load-benchmarks ../dfs-benchmarks/benchmarks ../benchmarks-verified-7b641c4
```

Supply the actual source directory if the repositories are not siblings. The
destination must be new, outside both repositories, with an existing parent.
The loader checks the full file set and hashes before writing, rejects links,
and does not execute Python or start containers. It accepts at most 4096 files
and 64 MiB. If writing fails, treat the partial output as invalid and choose a
fresh destination. Use a trusted local parent and keep the resulting tree
immutable. Loading does not verify later edits or bind arbitrary CLI paths.

Use the resulting tree in place of the old `benchmarks/` prefix for
`verify-task`, `run` and `rescore`. Keep v1 alongside v2 for relative references.
The v3 overlay is at `adr0001-v3/overlays/dfs-suite`; its provenance is in
`adr0001-v3/README.md`. The frozen public v3 snapshot includes E07 only, not
the complete private pilot. Refer to [ADR-0006](../adr/0006-historical-bugfix-stop-ablation.md)
for the protocol and [ADR-0007](../adr/0007-benchmark-asset-integrity.md) for change control.
