# Deterministic packaging input closure (`ncp-pack-policy/1`)

The engine enables these rules only through `SetDeterministicClosure(true)`, which the provider
service turns on when a v0.12 protocol builder is active. Deployments that enable only v0.10 or
v0.11 keep the historical first-wins closure and do not include logging files, so their existing
torrent bytes do not change.

## Included source files

For every version in a major group, the deterministic closure contains:

- the `<version>.json` entry file;
- the asset index entry file (`assetIndex`) when its URL is present;
- every `downloads.client` file when its URL is present;
- `logging.client.file` when its URL is present;
- every library artifact and library classifier whose URL is present;
- every asset object referenced by the asset index.

`downloads.server`, the server JAR, JREs, and generated files are intentionally outside the
closure. Entries with an empty or missing URL are also outside the closure. A URL that is in the
closure must download successfully; a failure fails the whole build. `maxFilesPerVer` is a
test-only cap for legacy resolution and is ignored in deterministic mode so it cannot truncate
the closure.

## Deduplication and conflict rules

- The same normalized URL/path is included once.
- If two entries map to the same file-tree path but carry different known SHA-1 digests, the
  lexicographically smallest lowercase SHA-1 hex string survives. A known digest wins over a
  missing one; when both are missing, the lexicographically smaller normalized URL is the
  tie-breaker.
- After download, files whose actual content SHA-1 is identical are folded into one leaf. The
  survivor is the item with the lexicographically smallest `RelKey`. Entry-file URLs from folded
  items are retained on the survivor so `nsci.raw_kv` still maps every version JSON / asset index
  URL to the torrent.
- Duplicate same-path entries are merged before download, so a conflict does not depend on the
  order of versions in the manifest.

The implementation lives in `internal/mojang/downloader.go` (`ResolveAndDownloadMajorGroup`,
`deterministicItemPreferred`, and `dedupeItemsByContentSHA1`).
