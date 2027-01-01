# Changelog

All notable changes to [anacrolix/torrent](https://github.com/anacrolix/torrent) are documented in this file.

## [v1.66.3] - 2027-01-02

Fixes peers that could sit idle after rejecting a request. No API changes.

Changes:

- Requests: when an update to a peer's requests was already pending for a Reject or a cancel (which
  request nothing new), a later reason that needs a full update, such as a piece becoming wanted,
  was dropped, so the peer could stay idle. The reason that allows new requests now wins; a Reject
  on its own still doesn't trigger new requests (#1359, `698cbad5`). Thanks to @srgsf

## [v1.66.2] - 2026-12-16

Fixes a data race when a torrent source fails. No API changes.

Changes:

- sources: errors from a torrent source (`Torrent.AddSources`) are now logged without reading the
  torrent's logger off the client lock, which raced with adding web seeds and was reported by the
  race detector in Erigon (erigontech/erigon#27921) (#1344, `4a570826`). Thanks to @awskii

## [v1.66.1] - 2026-12-12

Lowers the minimum Go version from 1.27.4 to 1.26.12, fixes a regression from v1.66.0 where
verifying a complete file that is longer than the torrent could move it out of the way when part
files are enabled, and cuts allocations from short-lived peer connections. No API changes.

**Go version:**

- The module now requires Go 1.26.12 instead of 1.27.4, so projects still on Go 1.26 can use this
  release. Go 1.27 was only needed for generic methods in dependencies, which are now avoided.
  Go 1.26.12 has every standard library security fix that 1.27.4 has, plus fixes for
  GO-2026-7037, GO-2026-7039, GO-2026-7049, GO-2026-7051 and GO-2026-7052, which govulncheck
  reports as reachable from torrent; builds on Go 1.27 should use 1.27.5 or later for the same
  fixes (#1339, `82019211`).

**Behaviour changes:**

- storage: when the piece holding the end of a file passes its hash but the file on disk is longer
  than the torrent, file storage now trims the extra bytes and completes the piece. In v1.66.0
  (#1330) the piece was marked incomplete instead, and with part files that renamed the complete
  file to `<name>.part`, leaving it missing until a peer sent the piece again. If trimming fails,
  the piece is still marked incomplete (#1335, `0766f4e6`). Thanks to @AskAlexSharov

Changes:

- Peer connections now reuse their 128 KiB read buffer from a pool instead of allocating one per
  connection. Seeders see many peers that handshake and drop soon after; on an Erigon node this
  buffer was 20% of all allocated bytes (#1336, `d8507ccd`). Thanks to @AskAlexSharov

## [v1.66.0] - 2026-12-10

Adds opt-in BEP 16 super-seeding and `FileInfo.PathComponents`, stops a drained
`DownloadRateLimiter` from blocking seeding and incoming connections, and fixes more panics on
malformed input in `metainfo` and `bencode`. Oversized data files no longer make a torrent look
complete. No breaking API changes.

**Security:**

- metainfo: helpers such as `ValidatePieceLayers`, `UpvertedFiles`, `NumPieces` and
  `PiecesRootAsByteArray` no longer panic or allocate ~1 GiB on a malformed v2 info (bad or zero
  piece length, short pieces root) that skipped validation. Fixes
  [GHSA-gccg-hf48-cwq4](https://github.com/anacrolix/torrent/security/advisories/GHSA-gccg-hf48-cwq4)
  (#1312, `bfb39456`). Thanks to @g4lb
- bencode: decoding into a struct with an embedded non-struct type, or a nil embedded pointer to an
  unexported struct, returns an error instead of panicking; encoding an exported embedded
  non-struct no longer panics either. Follows #1326 (#1327, `3e6fa2d6`, `3f862bb7`). Thanks to
  @awskii

**Behaviour changes:**

- storage: a data file longer than the torrent no longer passes `Torrent.VerifyData`. File storage
  won't mark complete the piece holding the end of an oversized file, and opening a file for write
  with the classic file IO trims it to the torrent length (as mmap already did), so downloading the
  piece again repairs it (#1330, `61a6bcf6`)
- `ClientConfig.DownloadRateLimiter` no longer rejects incoming connections or connections for
  seeding torrents while it is drained; outgoing dials deferred by it are retried once tokens
  refill (#1317, `d631d265`, fixes #1241). Thanks to @aloneangel45

Changes:

- Add `Torrent.SetSuperSeeding` and `Torrent.SuperSeeding` for opt-in per-torrent BEP 16 initial
  seeding: new peers are offered one piece at a time, and another only once the previous piece has
  been seen from another peer (#1319, `eb594bc9`, refs #1104)
- metainfo: add `FileInfo.PathComponents`, a file's path relative to the torrent's data as storage
  and webseeds lay it out. Joining `Info.Name` with the file path is wrong for hybrid torrents whose
  v2 tree nests the file; webseed URLs now use it (#1329, `0712c22f`)

## [v1.65.0] - 2026-12-09

Mostly hardening against untrusted input: storage path checks on Windows, padding files and the piece
completion database, memory bounds on v2 file trees, `nodes`, bencode errors and WebTorrent offers,
and several remotely triggerable panics. Also adds `Torrent.Reannounce` and hybrid v1+v2 torrent
creation, fixes seeding v2 and hybrid torrents to libtorrent and Transmission, and stores v2
single-file torrents as single files.
Now requires Go 1.27.4. No breaking API changes.

**Security:**

- storage: `ToSafeFilePath` uses `filepath.IsLocal`, so on Windows a torrent named `C:` with `..`
  file path components can no longer write outside the mmap storage directory. Absolute names are
  refused on every OS (#1300, `6036502e`)
- storage: on Windows, case folding (for example the Kelvin sign U+212A vs `k`) no longer lets a
  torrent's path climb out of the data directory into a look-alike sibling (#1298, `13a33b34`)
- storage: the file and mmap storages refuse a torrent whose files land on the piece completion
  database (`.torrent.db` and sqlite's companion files, `.torrent.bolt.db`), which let peers'
  data overwrite completion state (#1302, `7e175bad`)
- storage: padding files are no longer stored, and a torrent whose existing files are the same file
  on disk is refused. Padding marks come from the torrent, so before this a crafted torrent could
  overwrite verified data, or read an unrelated file in the data directory a byte at a time through
  the initial hash check (#1306, `d9e25803`)
- BEP 52 hash requests are only answered for pieces known to be complete. Before, a magnet link's
  author could recover the bytes of an unrelated file at a path the torrent names, and any peer
  could crash a client with deferred or resource piece storage (#1307, `620c666e`)
- A v2 file tree whose implied file paths would cost far more memory than the info itself is
  refused; a 1 MB torrent could hold over 1 GiB of heap (#1301, `2700d55b`)
- metainfo: the `nodes` list is decoded into concrete types, so a `.torrent` or a magnet `xs=`
  source can no longer use it to allocate gigabytes (#1299, `7f2a48d4`)
- bencode: decode errors quote at most 64 bytes of input, so a rejected key or number no longer
  produces errors of hundreds of MiB that are kept while a metainfo source waits to retry (#1305,
  `a0ff1732`)
- bencode: the decoder skips unexported struct fields, as the encoder already did. A peer could
  send an info dict with a `v2Spans` key and crash the client in `bencode.Unmarshal`, before the
  infohash check, in v1.64.0 (#1326, `ec7648ec`). Thanks to @awskii
- Fix a panic when a peer announces pieces past the end of a torrent before its info arrives
  (#1295, `300a5fb7`). Thanks to @Sahil-4555
- Fix a panic looking up a v2 file by pieces root when the torrent has empty files, reachable from
  any peer's hash request or reply (#1294, `25088e06`). Thanks to @Sahil-4555
- WebTorrent: closing a data channel for an infohash the client doesn't have no longer holds the
  Client lock, which a websocket tracker could use to freeze the client for minutes (#1303,
  `9f5546b8`)
- WebTorrent: `HandshakesTimeout` now applies to the BitTorrent handshake on WebRTC conns, which
  ignore deadlines, and offers with an `offer_id` longer than 20 bytes are ignored. A remote could
  otherwise hold unlimited idle peer conns or make the client allocate hundreds of MiB (#1304,
  `ef4f69d1`, `97c9cacc`)
- Require Go 1.27.4, which fixes standard library advisories GO-2026-6809 (crypto/x509) and
  GO-2026-6607 (ECH) that govulncheck reports as reachable, and bump pion/dtls/v3 to v3.1.16
  (GO-2026-6165, reachable through WebTorrent) and pion/stun/v3 to v3.1.7 (GO-2026-6163) (#1324,
  `80108cf5`)

**Behaviour changes:**

- The `go` directive is now `go 1.27.4`, so modules that depend on this release need Go 1.27.4 or
  newer (#1324, `80108cf5`)
- Padding files are read as zeroes and never written; nothing is created under `.pad` any more,
  and existing padding files on disk are ignored. `mmapSpan.Zeroes` is added for unstored
  segments (#1306, `d9e25803`)
- storage: a torrent name with a leading path separator, previously placed under a non-empty
  storage directory, is now refused (#1300, `6036502e`)
- `metainfo.ParseMagnetV2Uri`, `TorrentSpecFromMagnetUri` and `Client.AddTorrentSpec` return an
  error for magnets and specs without an infohash (including an all-zero v1 hash), instead of
  panicking later in `AddTorrentOpt` (#1287, `34190707`, fixes #1242). Thanks to @MeowLuckly
- v2 single-file torrents (a file tree with one file named after the torrent, as BEP 52 and
  libtorrent make them) are treated as single files: `Info.IsDir` returns false, data is stored at
  `name` rather than `name/name`, and web seeds whose URL is the file itself are no longer dropped.
  Hybrid single-file torrents now match their v1 layout too (#1313, `4145709b`, fixes #1223)
- metainfo: an empty file in a v2 file tree is marshalled without `"pieces root": ""`, as BEP 52
  specifies. This changes the info bytes, and so the infohash, of code that marshals an `Info`
  holding empty v2 files (#1322, `f2ed0f4d`)

Changes:

- metainfo: create hybrid v1+v2 (BEP 52) torrents with `Info.GenerateHybrid` and
  `Info.BuildHybridFromFilePath`. Each file is read once for both hash types, files are laid out in
  file tree order with BEP 47 padding so every file starts on a piece boundary (as libtorrent
  does), and the piece layers are returned for `MetaInfo.PieceLayers` (#1322, `f2ed0f4d`)
- Add `Torrent.Reannounce`, which asks the torrent's HTTP and UDP trackers for peers now, once,
  regardless of their announce interval, like "force reannounce" in other clients (#1276,
  `0e235272`). Thanks to @saltglass
- Serve peer requests that run into the padding at the end of a file's last piece in v2 and hybrid
  torrents; libtorrent and Transmission downloads from us stalled at 50 to 75% before (#1308,
  `b23c78a9`). Thanks to @Sahil-4555
- Message-written expvar counters are no longer double counted, and their keys are built once, so
  writing a message doesn't allocate for them; piece priority updates are about 20% faster (#1297,
  `58ab9a4f`). Thanks to @Sahil-4555
- Fix a panic ("piece request order has {} and pending pieces has {N}") when completing a wanted
  piece drops a peer that has everything: pending pieces are updated before completion callbacks
  run (#1293, `96621c09`, fixes #1268). Thanks to @aloneangel45
- `Torrent.KnownSwarm` holds the torrent's lock for the whole call, fixing data races and panics
  when it's polled while peers change (#1292, `9775f5b2`, fixes #1282). Thanks to @aloneangel45
- Fix regular tracker announces stopping for every torrent after one was dropped: the dropped
  torrent's announce entry stayed overdue forever and stalled the announce timer (#1314,
  `a8a19400`, fixes #1257)
- Fix the storage package build after #1300 and #1302 crossed (#1310, `01a9bdc3`). Thanks to
  @aloneangel45
- Fix a flaky test that let a weakly held peer be garbage collected (#1309, `b773d28c`), and rename
  a few newer source files to use hyphens (#1311, `b76a6c65`)

## [v1.64.0] - 2026-11-30

Web seeds are their own type and `Peer` is now an alias of `PeerConn`, per-torrent rate limits,
hashing statistics, a `nowebtorrent` build tag, faster bencode decoding and peer message writing,
and many fixes for panics, hangs and stale state in web seeds, trackers and storage. Go 1.27 is now
required. There are breaking API changes, listed below; as usual for this module they come in a
minor version.

**Breaking changes:**

- Go 1.27 is required (`go 1.27.0` in go.mod), for generic methods from multiless and generics
  (#1233, `33c9393f`)
- `Peer` is now a type alias of `PeerConn`, and web seeds are a separate `*WebSeed` type. Fields
  that were promoted from the embedded `Peer` (`PeerID`, `PeerClientName`, `PeerExtensionBytes`,
  `PeerExtensionIDs`, `PeerListenPort`, `PeerMaxRequests`) are still on `PeerConn`, but code that
  named `PeerConn.Peer` or treated `*Peer` as covering web seeds needs updating.
  `Torrent.WebseedPeerConns` now returns `[]*WebSeed`; `Torrent.WebSeeds` is added. `PeerConn` no
  longer has `PeerPrefersEncryption` (#1281, `e1ba7949`)
- `ReceivedUsefulDataEvent` is its own struct instead of `PeerMessageEvent`: `Source` is a
  `ChunkSource` (a `*PeerConn` or a `*WebSeed`); `Peer` is kept with the same value but deprecated
  (#1281, `e1ba7949`)

**Behaviour changes:**

- Pieces just downloaded are hashed before checks of stored data, within a torrent and across
  torrents, so a large verification no longer holds back a download (#1264, `1b1f7eba`)
- Pieces whose files are missing or too short are marked incomplete without being hashed (#1137,
  `9295cef5`). Thanks to @Finomosec
- Closing the `Client` closes its tracker clients (#1144, `7f4ba724`). Thanks to @gen2brain
- `Torrent.ModifyTrackers` now stops HTTP and UDP trackers it removes (sending Stopped if they were
  announced to) and starts ones added back; before, removed trackers kept being announced to
  (#1275, `5548cc3e`). Thanks to @saltglass

Changes:

- Add `Torrent.SetRateLimiters` for per-torrent download and upload limits, checked as well as the
  client's limits (#1288, `e9c2358f`). Thanks to @saltglass
- Report pieces queued for hashing and being hashed (`TorrentGauges`), and pieces hashed good, bad,
  missing or with errors (`TorrentStatCounters`, `ClientStats`) (#1274, `69d693f2`). Thanks to
  @Finomosec
- Add a `nowebtorrent` build tag that leaves out WebRTC peers, websocket trackers and pion (about
  4 MB of binary) (#1126, `d6e89a32`). Thanks to @Finomosec
- storage: `NewFileClientOpts.FilePerm`, `DirPerm` and `KeepFileModes` let callers choose file and
  directory modes and keep permissions managed outside the client, such as default ACLs (#1255,
  `a60af988`, fixes #1254). Thanks to @whlsxl
- storage: optional `PieceCompletionTorrentDeleter`, implemented by the Bolt and buffered piece
  completion stores, removes a torrent's stored completion state (`c1067d71`, `5e31011b`,
  `28b2e133`). Thanks to @Aodi
- Fix re-adding a dropped torrent reusing stale announce state, which could skip the Started
  announce and find no peers (#1081, `b0c70dce`, `f601c604`). Thanks to @Aodi
- Fix web seed downloads of v2 torrents with short pieces between files, which panicked or blocked
  (#1127, `b2cc7f7a`). Thanks to @Finomosec
- Fix a panic when a planned web seed request's first chunk is no longer wanted (#1140,
  `9701fa38`). Thanks to @Finomosec
- Fix a closed web seed staying in its torrent, and a panic from returning its piece availability
  twice (#1284, `c666b1a3`)
- Fix a panic when setting the info of a v2 torrent with empty files after a piece (#1265,
  `c7d45076`)
- Fix `Peer` methods (`Stats`, `Close`, `DownloadRate`) panicking in the `NewPeer` callback before
  the peer's torrent is known (`ccfcfe76`, `89624e6c`)
- Fix requesting the same v2 piece hashes over and over (#1246, `7cbe9636`). Thanks to @Sahil-4555
- metainfo: return an error instead of panicking for a magnet link with a padded base32 btih
  (#1236, `1580222d`). Thanks to @somaz94
- Fix WebRTC data channel reads across SCTP message boundaries (#1227, `b6ae5794`). Thanks to
  @jasminsehic
- Apply the initial upload and download settings before adding peers (#1250, `30c8ef59`). Thanks
  to @powerman2026
- storage: fix reading and writing pieces that span an empty file with mmap storage (#1248,
  `7b78033e`), and closing a classic part file that pieces are still writing to (#1247,
  `c021e79b`). Thanks to @Sahil-4555
- storage: fsync promoted read-only files through a read-only handle (#1232, `1457fd6e`). Thanks
  to @DataHearth
- Return the write error for a piece message's data (#1249, `c46af6f6`), and don't close a UDP
  tracker conn twice (#1267, `e96e987b`). Thanks to @Sahil-4555
- Free web seed scheduling state so dropped torrents can be garbage collected (#1272, `86c739b7`,
  fixes #1271). Thanks to @istancescu
- Performance: faster bencode struct decoding that also fixes stale-buffer bugs (#1237,
  `2085481c`); peer messages written without reflection (#1251, `2a4789c4`, thanks to
  @Sahil-4555); MSE decrypts in place (#1260, `2dd6544e`, thanks to @g4lb); v2 piece counts and
  lengths computed once instead of per chunk, with `metainfo.Info.CachePieceLengths` (#1261,
  `fd59ba78`); announce requests built at dispatch and finished announces applied in batches,
  and announce rows reindexed only when a torrent becomes busy or idle, which held the client lock
  for seconds with many trackers (#1139, `2b1ad234`, #1273, `7ed5d797`, thanks to @Finomosec)
- Smaller binaries: `indexed` no longer uses go-cmp outside tests (#1253, `6039ccd6`). Thanks to
  @AskAlexSharov
- Require tagged releases of anacrolix/multiless v0.5.0 and anacrolix/generics v0.3.0 instead of
  untagged commits, anacrolix/missinggo/v2 v2.13.0, and anacrolix/possum/go v0.5.0 (builds with
  the cgo flag checks in Go 1.27.4 and 1.26.11)
- Internal: message-derived peer state moved to `internal/peer-wire`; `PeerRequests` is an alias
  of an ordered bitmap; multiless `Compare`/`Then` (#1258, #1278, #1269, #1270)
- CI and docs: GitHub Releases are created from pushed version tags; test go.mod's Go version and
  stable; CircleCI removed; README and doc link refresh; contributing and security reporting
  guidance (#1230, #1235, #1234, #1262, #1286, #1289, `bc54f7b3`, `b5be0a43`, `48ca5fa4`). Thanks to
  @Sahil-4555

## [v1.63.0] - 2026-11-17

Security and hardening release: more fixes for remote crashes and resource exhaustion from
malicious peers, trackers and crafted torrents, HTTPS tracker certificate verification by default,
safer handling of existing files in file storage, and faster peer message decoding. There are no
breaking API changes, but see the behaviour changes below.

**Security:** fixes [GHSA-c5j3-3rp9-c4rv](https://github.com/anacrolix/torrent/security/advisories/GHSA-c5j3-3rp9-c4rv)
(ut_holepunch rendezvous from a peer without the extension crashes the client) and
[GHSA-6qq7-r4c9-cf54](https://github.com/anacrolix/torrent/security/advisories/GHSA-6qq7-r4c9-cf54)
(hybrid torrent whose v1 file lengths don't match its v2 file tree crashes the client), plus other
crashes and resource exhaustion triggered by peers, trackers or crafted torrents (#1201, #1202,
#1203, #1205, #1211, #1214). All users should upgrade.

**Behaviour changes:**

- HTTPS tracker certificates are now verified. Set `ClientConfig.TrackerInsecureSkipVerify` (or
  `tracker/http.NewClientOpts.InsecureSkipVerify`, `tracker.Announce.InsecureSkipVerify`) for the
  old behaviour. HTTP tracker redirects are limited to 5, to the same host, and never from https to
  http (`1db2ea2e`)
- File storage no longer truncates or replaces existing files it didn't create. Opening a torrent
  fails if an existing file path goes through a symlink out of the torrent's directory (set
  `NewFileClientOpts.FollowSymlinksOutOfTorrentDir` to allow it), or if one file's path is another
  file's directory (#1204, `932850ce`)
- Accepted connections still handshaking are limited by `ClientConfig.MaxPendingIncomingHandshakes`
  (default 128) and `MaxPendingIncomingHandshakesPerIp` (default 8) (`a69af407`)
- Peers that aren't on a local network can no longer direct us to dial loopback, private,
  link-local or multicast addresses through PEX or ut_holepunch (`67ab086e`)
- UDP trackers share one socket per network instead of one per tracker URL (`ce59c5d1`)

Changes:

- Don't crash when a peer that doesn't support ut_holepunch sends a rendezvous message
  (GHSA-c5j3-3rp9-c4rv, #1228, `ffbaa65d`). Thanks to @Sahil-4555 for the report and fix
- Don't panic hashing a hybrid torrent whose v1 lengths don't match its v2 file tree
  (GHSA-6qq7-r4c9-cf54, #1213, `66fcaadd`)
- Return errors instead of panicking on malformed tracker and web seed URLs, v1 file lengths, LPD
  announces, oversized piece lengths and zoned IPs (#1201, `0d708483`)
- Peer protocol state and resource fixes: stop reading from a peer while replies to it are backed
  up, bound big integers decoded by `bencode`, and fix connection accounting on HaveAll/HaveNone
  (#1205, `1014ccaf`)
- Limit PEX entries per message, bound metainfo source response sizes, bound the reserved-bytes
  expvar map, fix a 32-bit message length overflow, and drop peers sending v2 piece hashes that
  don't match the file's root (#1203)
- Don't panic on a zero piece length that carries piece hashes (#1214, `fec82c49`)
- `fs`: Don't panic traversing a torrent whose file is also a directory (#1211, `0c4dbcfa`)
- Don't hold the WebSocket tracker client lock while writing, so a stalled tracker can't block
  other announces, and close WebSocket trackers that stop answering pings (#1202, `f87d9e5c`,
  #1206, `649e03dc`)
- Release WebSocket tracker registrations when trackers are removed (#1207, `de9aa56e`)
- Ignore repeated UDP tracker responses, which could stall the shared socket (`ce59c5d1`)
- Time out fetching metainfo from a source, configurable with `ClientConfig.MetainfoSourcesTimeout`
  (#1216, `afdf5aaa`)
- `VerifyData` waits for piece completion to be recorded (#1221, `9a0300b1`, #1225, `796e6514`)
- Open a fresh storage reader after resyncing piece completion, fixing a reader hang with
  piece-per-resource storage (`915a8ad8`)
- `fs`: Add `TorrentFS.IOFS`, a read-only `io/fs.FS`, and `tfstest.RunFSTestSuite` to run the
  shared suite without FUSE (#1208, `a268580a`)
- `peer_protocol`: Avoid per-message allocations in the wire decoder and read integers in place
  from the buffer (#1217, `a430dce5`, #1224, `753d7120`)
- Performance: avoid an O(pieces*files) scan for torrents with many empty files (#1212,
  `58ab7c4d`), an allocation per smart-ban block hash (#1218, `ab68b6ac`), and reallocating the
  file list when requesting missing hashes (#1220, `75c0a750`)
- `cmd/torrent`: Port argument handling to bargle v2 (#1096, `d4cfdd9a`)
- `bencode`: `omitempty` checks fields with `reflect.Value.IsZero`, so a zero struct field with
  unexported fields is omitted instead of panicking. Other results are unchanged: nil slices and
  maps are omitted, empty non-nil ones are still encoded
- Update missinggo/v2 to v2.12.0 and stop importing missinggo v1, and bump possum for Go 1.27.4
  cgo flag checks (#1219, `5d7afc65`)
- Test and CI fixes (#1209, #1226)

## [v1.62.0] - 2026-11-10

Large release with **security fixes**, **big memory and throughput improvements for pieces and peer
messages**, BEP 14 and BEP 27 support, a completed BEP 6, SOCKS5 peer dialing, and migrations to
`log/slog` and roaring v2.

**Security:** fixes [GHSA-2wrx-84qj-4pcg](https://github.com/anacrolix/torrent/security/advisories/GHSA-2wrx-84qj-4pcg)
(unbounded bencode recursion), [GHSA-4mxg-hpvf-2386](https://github.com/anacrolix/torrent/security/advisories/GHSA-4mxg-hpvf-2386)
(unverified metadata for btih magnets), and remote crashes and resource exhaustion triggered by
malicious peers or crafted torrents (#1169, #1171, #1186, #1188, #1196). It also upgrades pion/dtls to fix CVE-2026-26014 (#1178). All
users should upgrade.

**Breaking API changes:**

- `Torrent.Piece` returns a `Piece` value instead of `*Piece`
- Roaring bitmaps are now `github.com/RoaringBitmap/roaring/v2` (`PeerConn.PeerPieces`,
  `webseed.Client.Pieces`, `typed-roaring`)
- `storage.PieceCompletionGetSetter.Set` takes `g.Option[bool]` instead of `bool`
- `peer_protocol.Decoder.Pool` is a `ChunkBufferPool` instead of `*sync.Pool`
- `tracker/http.Peer.FromDictInterface` returns an `error`
- `fs.TorrentFS.Root` and the `fs/cmd/torrentfs` package are removed
- `webtorrent.TrackerClient.Dialer` is replaced by `HTTPClient *http.Client`, as the WebSocket
  library moved from gorilla/websocket to coder/websocket (#1177)
- Go 1.26 is required

Changes:

- Reject info bytes that don't match a v1-only infohash, so peers can't serve forged metadata for
  btih magnets and `AddTorrentInfoHash` torrents (GHSA-4mxg-hpvf-2386, #1158, `f317bd86`)
- Reject out-of-range ut_metadata piece indexes, which let any peer crash the client (#1169,
  `40a8d413`)
- Bound peer-supplied fields that could crash or exhaust the client: `metadata_size` truncation in
  the extended handshake, Piece messages that don't match the request, and hash requests before
  the info is known no longer panic. Peer-keyed expvar maps are capped, ut_holepunch connects
  respect half-open limits, and tracker announce intervals are clamped to at least one minute
  (#1171, `4b30f293`)
- `metainfo`: Reject malformed info dicts that crash or exhaust the client: negative file or piece
  lengths, directories with file properties, v2 piece lengths that aren't a power of two of at
  least 16 KiB, v2 file trees implying more than 2^24 pieces, and hybrid infos whose v1 and v2
  piece counts disagree (#1186, `2f79175b`)
- `bencode`: Don't allocate a string's claimed length before reading it, so a short input can't
  force a huge allocation (#1188, `34fa3599`)
- Don't crash when a magnet source returns info that doesn't decode (#1196, `ffb17a05`)
- Don't panic getting the info of a v2 torrent from peers, when pieces don't have hashes yet
  (#1195, `72e4c5fa`)
- Don't panic dropping a torrent whose info failed to set (#1134, `e241a2fb`)
- `tracker/shared`: `AnnounceEvent.MarshalText` returns an error for out-of-range values instead of
  panicking, and `MarshalJSON` now matches `UnmarshalJSON` and the wire format (#1199, `bc94681c`)
- Add fuzz targets for network-facing parsers, ready for OSS-Fuzz (`2e78e27d`, `d09c409f`)
- Upgrade `pion/dtls/v3` to v3.0.11 for CVE-2026-26014 (GHSA-9f3f-wv7r-qc8r), random AES-GCM
  nonces that could leak the authentication key (#1153, #1178, `adafce05`)
- `bencode`: Limit dict/list nesting depth to `Decoder.MaxDepth` (default 64). Deeper input is
  rejected with a `SyntaxError` instead of recursing unboundedly, which previously could crash the
  process with a fatal stack overflow and made deeply nested v2 file trees decode quadratically.
  `Decoder.MaxStrLen` is now also enforced on values decoded for `Unmarshaler` fields
  (GHSA-2wrx-84qj-4pcg, `76452a2c`)
- Get uTP from `anacrolix/go-utp`, where the implementation-selecting `utp` package moved from
  `go-libutp`. The pure Go implementation can be selected with the `purego_utp` build tag, as well
  as with `purego` or `CGO_ENABLED=0` as before (`2287d597`, `5561014e`)
- Validate v2 file tree pieces roots before torrent setup, so a crafted torrent with a short or
  missing pieces root no longer panics (`7218a979`)
- `tracker/http`: Limit the size of tracker response bodies (#1143, `92ad5149`)
- `tracker/http`: Handle malformed non-compact peer list entries without panicking (#1055, `d78e8d7c`)
- Reject unsolicited BEP 52 hashes from peers (#1054, `42bf4100`)
- Skip address families the host doesn't support when listening, instead of failing on hosts
  without IPv6 (#1157, `e119fbe2`)
- Match unsupported-network listen errors by errno per platform, including Winsock errors on Windows
  (#1159, `6e2c965f`)
- Decode buffered peer messages without releasing the client lock, raising `Have` throughput under
  contention by about 40% (#1166, `84db35a8`)
- Remove a debug log on the per-chunk hot path, raising piece throughput by 20-35% (#1170,
  `afd39ce2`)
- Replace gorilla/websocket with coder/websocket for the WebTorrent tracker client (#1177, `bb94c1ba`)
- Reuse chunk pool buffers for served peer request data, cutting allocations per request from
  ~17 KB to ~0.9 KB (#1082, `95af5dee`)
- `storage`: Avoid O(n^2) completion lookups when marking pieces complete (#1155, `9f60b788`)
- Don't retry reader wait errors on capped storage, which could recurse until the stack overflowed
  when a read's context ended (#1168, `8e67d734`)
- Fix a memory leak where dropped torrents stayed reachable through deferred unlock actions and
  were never garbage collected (#930, #1129, `44941e96`, thanks @istancescu)
- `tracker/udp`: Fix a client deadlock on a connect error response (#1148, `5cba0673`)
- Fix a deadlock where verifying a piece of a closed torrent kept the client lock, blocking
  `Client.Close` forever (#1119, #1145, `564da3c1`)
- Fix a race reading the tracker clients map after releasing the client lock (#1059, #1128, #1200,
  `ef9bed06`)
- Release peer conn timer functions on stop, so closed conns and dropped torrents can be garbage
  collected promptly (#1183, `2d6ca78b`)
- Announce torrent changes, such as a dropped torrent's Stopped event, without waiting for the
  next regular announce (#1122, #1123, `18376fbe`)
- Reduce lock contention for streaming requests (#1113, `c7ede03b`), and stop the request order
  scan at the first unwanted piece, which stalled readers on large torrents (#1124, `131d9597`)
- `storage`: Batch file flushes and piece completion checkpoints, at one second or 128 MiB, instead
  of flushing per completed piece (#1103, `b72bd575`)
- `storage`: Don't report the hashing read's length limit as a short write (#1132, `d38ace8d`)
- `storage`: Document that a provided `DefaultStorage` is not closed by the `Client` (#1125,
  `0c3111e3`)
- Remove a leftover log line for every HTTP scrape URL (#1141, `2e71a871`)
- WebTorrent: serialize announce events using wire values (#1185, `1876c31d`), encode empty offers
  as JSON arrays (#1192, `1d1ce4a3`), and clean up closed WebRTC peer connections (#1191,
  `67aa7ca7`)
- Test `Reader.Read` on a dropped torrent with capped storage (#1181, `7d22f0ea`)
- Snapshot the infohash for outgoing handshakes, so a hybrid torrent's canonical infohash changing
  mid-handshake can't make the handshake disagree with itself (#1179, `82f2d6f4`)
- Write buffered chunks in batches per client lock release (#1172, `009b3aac`)
- `metainfo`: `Load` ignores a malformed `announce-list` and falls back to `announce` (#910, #1151,
  `2611fbfc`, thanks @asmanya)
- Add SOCKS5 proxy support for outgoing peer connections with `dialer.Socks5` (#1075, `3c926d06`,
  `4ad31c51`)
- Add `ClientConfig.ListenPacket` to build the uTP/DHT socket on a caller-provided
  `net.PacketConn` (#1063, `8c67afb7`)
- Add `AddTorrentOpts.DeferStorageOpen` and `Torrent.OpenStorage`, so a magnet's storage isn't
  opened (creating, truncating or renaming files) until the caller has inspected the info (#1182,
  `e93a3fc0`)
- Add `Torrent.RemoveWebSeeds` (#1131, `179fb0a5`)
- Add `ClientConfig.AnonymousMode` (`f1b61cc5`)
- Add `ClientConfig.StealRequestGrace`, a minimum request age before stealing a request from
  another peer (#1095, `23d8abf9`)
- Implement BEP 27 private torrents (#1053, `eda2204d`)
- Complete the BEP 6 Fast Extension: send the Allowed Fast set and record received ones
  (#1052, `0f10f50b`)
- Add BEP 14 local peer discovery (#1047, `b441f151`, `b923477f`)
- Back off exponentially from trackers that keep failing, capped at 30 minutes and configurable
  (#1116, `4aea1d64`)
- Skip tracker URLs repeated within an added tier (#1099, `b682e476`)
- Don't call announce callbacks with `TrackerClient.mu` held (`a1cc8c01`)
- Announce dispatcher: don't record announce keys that couldn't be created (#1079, `7e8d4096`)
- Tracker announcer: don't pend updates when trackers are disabled (#1076, `b5a78686`)
- Add a test pinning `TrackerDialContext` use for HTTP announces (#1080, `581c3704`)
- Fix races on `connIdIssued` in the UDP tracker client (#1039, `b14abfca`; #1065, `73738123`)
- `storage`: Cache classic file writer handles instead of opening a file per chunk write
  (#1087, `9a5bc9f3`), and expose cleanup of the cached writers through `Torrent.CloseWriters`
  (#1105, `d913b30f`)
- `storage`: Add a buffered Bolt piece completion wrapper that defers durable writes until
  checkpoint (#1088, `bcdd9ad3`)
- `storage`: Resolve `TORRENT_STORAGE_DEFAULT_FILE_IO` lazily when a backend is created, rather than
  at package init (#1106, `7c810d0b`)
- `storage`: Let a file client ask for the classic file IO instead of mmap (#1115, `6eade025`)
- `storage`: Skip part-file promotion when it's disabled (#1086, `cabb8253`)
- `storage`: Allow piece completion to be set unknown (`ec1d01e8`), and fix the inconsistent Bolt
  piece completion receiver (`5693f720`)
- `storage`: Avoid a recursive `RLock` in the piece resource `WriteTo` fallback (#1074, `922418a6`)
- `storage`: Fix a double close in `fileMmap` (`454d1f31`), and guard mmap-span `WriteAt` against
  use after `Close` (`d90c78c7`)
- `possum`: Log `ChunksReader` at debug instead of error (#1073, `3e79365b`)
- Clip file-scoped reads to the file's extent (#1110, `142076b1`)
- Fix a race in reader context synchronization (`3e9eb41b`)
- Webseeds: request each slice from one webseed at a time (#1114, `80f39a54`)
- Webseeds: don't panic when a dropped torrent still has requests in flight (#1112, `4bd78e74`)
- Webseeds: handle per-file unavailability (404/403/410/451) without convicting the webseed
  (`3fff0ed9`), and log idle timeout and connection reset errors at debug (`7dea9805`)
- `metainfo`: Size symlinked files by their target in `BuildFromFilePath` (#1111, `61cfb120`)
- `metainfo`: Add `ChoosePieceLengthEx` with configurable piece size and count bounds (`83a4fbaf`)
- Fix "panic: is zero" when adding pure v2 torrents (#1090, `478ed739`), and register v2-only
  torrents under their real short hash (`fa9ca951`)
- Apply piece layers before computing initial piece priorities (`0a4bb8e3`)
- Fix a panic requesting hashes for files with 512n+1 pieces (#1066, `ea4b3b58`)
- Fix a `servePeerRequest` panic when the torrent is closed during a storage read (`0aa61207`)
- Stop the sticky piece hasher from hashing new pieces after torrent close (`cc8650f3`)
- Fix a data race reading piece storage in `pieceHashed` (`16063930`)
- Don't check the piece request order before it exists (#1117, `579d9ffc`), and skip the
  pending/request-order check when downloads are disabled (`533f575a`)
- Peer conn message writer: install the wakeup channel before filling the buffer (#1078,
  `aa71e8d2`), and rearm the keepalive timer before parking (#1071, `70072f1a`)
- Peer ranking key and connection ordering changes (`8592293b`), with fewer allocations when
  ranking connections (`74694084`, `17e652b7`, `7f301460`, `03f37e38`)
- Large memory reductions for pieces: `Piece` is now a value type with index-based request
  strategy, piece state is minimized and interned, and peer request piece states are stored in a
  sparse map (`92727a0c`, `7319dce2`, `c995fd48`, `f00c6951`, `127b73a7`, `db78655c`, `7571cc2a`,
  `953bf5b2`, `1a5da356`, `00f47f9f`, `d459b815`, `6e257164`)
- Faster hashing of zero-filled data via an `internal/zeroio` fast path (`d7406400`, `79bb40e2`,
  `777ce515`, `89e20c18`), and optimized merkle hashing (`85a40aa5`)
- Add `internal/chunk-pool` for allocation-free chunk buffer reuse (`32564ff4`), and skip piece
  state change publishing when there are no subscribers (`7db7f9d7`)
- Migrate logging from `log.Logger` to `log/slog` across packages; deprecated `Logger` fields keep
  backward-compatible adapters (`5d662f77`)
- Migrate to roaring v2 bitmaps (`f533f67a`, `ef45b020`)
- `fs`: Refactor into a FUSE-library-agnostic package with a shared integration test suite
  (`5bb7f62b`)
- `indexed`: Fix version check and `SetMinRecord` bugs (`0aad5471`)
- Require Go 1.26 (`b6d7bb3e`, `27da9ac9`)
- Update go-libutp (`2918d420`, `0615ced4`), dht (`d134f7d2`), possum (`bf69b207`) and
  anacrolix/btree (`048703ee`)
- Add retry limit to `listenAll` to prevent infinite loops (`b61085e3`)
- Retry any subsequent listen failure on dynamic port (`b3c27864`)
- Error trying to open `mmapFileIo` after close (`b4fcea28`)
- Check `Torrent.haveInfo` when writing announce record status progress (`13522ce1`)
- Use a heap in `Client.startPieceHashers` (`8192686d`)
- Batch torrent input updates by doing them in the dispatcher (`f90637a7`, `ca759172`)
- `storage`: Closing file storage now releases its file handles and memory maps. Previously a
  dropped torrent's files stayed open until the process exited, so they couldn't be renamed or
  deleted on Windows, and deleted files kept their disk space on Linux (#1062, `e8c5742d`)
- Use `InsteadOf` and various other indexed improvements to manage announce overdue (`ee06ed50`)
- Hyphenate file names that use underscores outside Go-recognized suffixes (#1167, `3792e549`)
- CI: cache go test results across runs (#1165, `b4cbbc76`)
- Build the `tests/*` modules against the local checkout in the root workspace, and vet them in CI
  (`2e04ad02`, `db36fb51`, `104dd364`)
- CI: add Claude PR Assistant and Code Review workflows (`c404a49d`, `4042498b`, #1189), and cache
  and retry macOS FUSE installs (#1198, `8a85949f`)
- Test and CI fixes, including using an ephemeral listen port in the SOCKS5 dialer test (#1156, `34887523`),
  Windows Hyper-V port exclusions (`a59d7c92`), and not running every workflow twice on PR
  branches (#1147, `5f95cd33`)

## [v1.61.0] - 2025-12-17

Large release focused on **client-level announce dispatching** and **indexed btree performance**.

- Refactor toward client and torrent-wide announcing with dispatcher architecture (`b7f1ef92`, `64861fe3`, `7c3533f6`)
- Implement indexed btree set using tidwall, then switch back to ajwerner (`169f5c4f`, `d2b53161`)
- Fix panic calling `Torrent.AddTrackers` on a dropped torrent
- Add weakrefs to `Torrent` for announces after a torrent is dropped (`0e90e666`)
- Implement `Completed` and `Stopped` announce events in dispatcher
- Fix really inefficient memory allocation in smartban (`4f0e00d2`)
- Add idle timeout reader to webseeds (`83e7a66c`)
- Fix panic on webseeds without trailing `/` for directory torrents
- Avoid new connections if download rate is flooded (`05398af0`)
- Fix rate limiter usage
- CI fixes for Erigon 3.3 releases
- Close file handles on rename for part file promotion
- Add CI test for global installability
- Unswitch `cl.forwardPort` (#1024)
- Add debug message: rejecting metadata piece (#1023)
- Slow down DHT announcing on errors

## [v1.60.0] - 2025-09-03

Large release with **webseed improvements**, **mmap file IO**, and **part file support**.

- Add mmap alternative IO system for file storage (`df616a51`)
- Start implementing part file support for file storage (`f71b6374`)
- Implement `io.WriterTo` for file storage pieces for hashing performance
- Skip holes with `mmapFileIo` and in file piece `WriteTo`
- Shorten webseed requests by default (`6a1e8a4e`)
- Fix webseed unique request key changing at end of slice
- Compare Client and per-Torrent active webseed maps and reuse large allocations
- Fix msync on unaligned pages on unix
- Make `storage.PieceCompletePersistenter` for backwards compatibility
- Time storage flushing based on piece completion persistence
- Remove the upload goroutine spam

## [v1.59.1] - 2025-08-18

- Remove possum storage replace

## [v1.59.0] - 2025-08-15

Large release with extensive **webseed overhaul**, **mmap storage**, and **performance optimizations**.

- Set default file IO implementation to mmap (`8fe0dba0`)
- Set default webseed host request concurrency to 25
- Block `Torrent.Complete` on hashing
- Implement multiple chunk reads for webseed (`a4efd622`)
- Keep webseed requests below client limit and update synchronously
- Add `MetainfoSourcesMerger` and separate `MetainfoSourcesClient`
- Add `ClientConfig.Slogger` and improve slog integration throughout
- Add `TORRENT_MAX_ACTIVE_PIECE_HASHERS` and `TORRENT_WEBSEED_REQUEST_CHUNK_SIZE` env vars
- Truncate webseed requests to response body cache boundaries
- Drop torrents on `Client.Close` not just close them
- Add global webseed requests on a timer (`87b3196e`)
- Move `request-strategy` into internal
- Refactor all use of `frankban/quicktest` to `go-quicktest/qt`
- Switch to `github.com/anacrolix/fuse@v0.4.0`
- Add `Reader.SetContext` to deprecated `ReadContext`
- Expose `TORRENT_WEBSEED_HOST_REQUEST_CONCURRENCY` env var
- Limit piece hashers per client
- Set pieces incomplete when files go missing or are truncated
- Add file handle caching (`68cb87fd`)
- Derive initial completion from part files by default
- Add `IgnoreUnverifiedPieceCompletion` and move fields to `AddTorrentOpts`
- Add `DialForPeerConns` config option
- Expose `PieceRequestOrder.Iter` and `PieceRequestOrderItem` for debugging
- Add `Torrent.VerifyDataContext` and `Piece.VerifyDataContext`
- Support setting the Type-Of-Service field to 'throughput' for sockets (#1017)
- Expose torrent Peer status updates (#987)
- Updates to actions/cache v3 (#1000)
- Convert `GetRequestablePieces` to an iterator
- Use `unique.Handle` for webseed URL keys and piece order infohashes
- Fix various webseed request, cancellation, and rate limiting issues
- Many logging improvements

## [v1.58.1] - 2025-02-16

- Fix building go-libutp with C17
- WebSeed seems supported (#993)

## [v1.58.0] - 2024-10-18

- Upgrade pion/webrtc to v4 (#985)
- Expose WebRTC peerconn stats (#983)
- Only apply WebRTC data channel write limit to webtorrent peer conns
- Use stdlib replacements of `golang.org/x/exp` and newer multiless
- Refactor storage tests to `go-quicktest/qt`
- Set `ConnectionIdMismatchNul` error default log level to debug

## [v1.57.1] - 2024-09-28

- Rework handshake parsing
- Remove use of missinggo perf

## [v1.57.0] - 2024-09-09

- Basic support for responding to `HashRequest` (BEP 52)
- Support encoding `Hashes` & `HashReject` messages
- Fix webseed stall on request errors (`ef889a26`, `b3aea1a6`)
- Fix webseeds not requesting after priorities are already set
- Basic support for serializing v2 torrent file (#968)
- Add context to MSE handshakes (`b7b97a66`, `2502dd29`)
- Be more pedantic about trailing data in `metainfo.Load` and `bencode.Unmarshal`
- Support unmarshalling into maps with non-string key types (bencode)
- Add `Context` param to `ClientImpl.OpenTorrent` for logging
- Add peer bootstrapping integration test
- Make `Torrent.Complete` a method returning a read-only interface
- Fix sqlite piece completion error when dirs are missing
- tracker/udp: Reset connection ID on error response

## [v1.56.1] - 2024-06-11

- Correctly hash hybrid torrents with trailing v1 padding file

## [v1.56.0] - 2024-06-03

Large release with **BitTorrent v2 support** and many community contributions.

- Implement BitTorrent v2 torrent handling (`eaaa9c0b`, `0e781be1`, `fef859aa`)
- v2 piece hashing, merkle hashing, and v2 file handling
- Send v2 upgrade bit and track v2 state in peer conn
- Read piece hashes from peers (hash request/reject/hashes)
- Announce to both v1 and v2 swarms
- Handle v2 Torrents added by short infohash only
- Implement reading piece layers from peers
- Add `MagnetV2` and `infohash_v2`
- Add BEP 47 extended file attributes fields
- Export `PiecePriority` and fix downloading occurring without piece priority
- Add `Torrent.ModifyTrackers()` func (#945)
- Fix UPnP clear loop trap (#946) and clear port mappings on client close (#942)
- Optimize memory usage by avoiding intermediate buffer in message serialization (#928)
- Support ICE servers auth (#920)
- `file.Flush()` (#937)
- Fix invalid UTF-8 name with `BestName` and `BestPath` (#915)
- Add possum storage support
- Clone func used since go 1.21 (#947)
- Add low level support for BEP 10 user protocols
- Support operating when IPv6 isn't available
- Various v2 hash fixes and improvements
- Add `mapstructure` tags in MetaInfo

## [v1.55.0] - 2024-02-28

- Add BitTorrent v2 fields, consts and reference torrents (`3ad279e8`)
- Add possum storage (`47267688`)
- Add low level support for BEP 10 user protocols (`8605abc7`)
- Support operating when IPv6 isn't available
- Cache sqlite storage capacity for a short while
- Remove mutex in MSE cipher reader
- Use Go 1.22 in CI

## [v1.54.1] - 2024-02-20

- Try to do smart ban block hashing without client lock
- Switch to xxHash for smartban cache, reduce allocations
- Add smart ban hash benchmarks

## [v1.54.0] - 2024-02-09

- Optimize request strategy for torrent storage with unlimited capacity
- Remove runtime correctness check in `GetRequestablePieces` (#902)
- Stay interested when the peer has pieces we don't have
- Save extra HTTP Request alloc in webseed request

## [v1.53.3] - 2024-01-16

- Fix race in `ExportStatusWriter`
- Keep client lock when iterating over connections in `Torrent.KnownSwarm` (#893)
- Retract versions affected by indefinite outgoing requests bug
- Fix requests still being made when downloading is disallowed
- Expect cancel acknowledgement from Transmission v4 clients
- `Torrent.WebseedPeerConns()` method (#883)

## [v1.53.2] - 2023-12-04

- `Torrent.WebseedPeerConns()` method (#883) (backport)

## [v1.53.1] - 2023-10-10

- Drop support for go 1.20
- Don't run fs tests on Windows

## [v1.53.0] - 2023-10-09

- Support scraping from HTTP trackers (`11833b45`)
- Merge fs module back into the root module
- Configurable hashers amount per torrent (#867)
- Fix request heap pop bug
- Switch to `github.com/go-llsqlite/adapter`
- Add `ClientConfig.WebTransport`
- fs: Use a new torrent file reader per handled request
- fs: Mount read-only, return file permissions for root node

## [v1.52.8-beta] - 2024-04-20

- Cherry-pick webseed update timer fix
- Body close simplify (#933)

## [v1.52.7] - 2023-12-04

- `Torrent.WebseedPeerConns()` method (#883) (backport)

## [v1.52.6] - 2023-08-23

- Fix request heap pop bug (backport)
- Fix race in webseed requester sleep duration calculation
- Note that `torrent.Reader` is not concurrent-safe
- Ditch `lispad/go-generics-tools` for `anacrolix/generics/heap`

## [v1.52.5] - 2023-08-14

- Remove unnecessary use of `SO_REUSEPORT`

## [v1.52.4] - 2023-07-23

- Fix torrent file real time completed bytes
- Fix UDP tracker panic
- Get go-libutp fix for go1.21
- Remove refs to deprecated `io/ioutil`

## [v1.52.3] - 2023-06-26

- Fix error unmarshalling bad metainfo nodes field

## [v1.52.2] - 2023-06-26

- Test and fix closed sqlite storage panicking during piece hashing

## [v1.52.1] - 2023-06-23

- Fix `UseSources` panicking when sqlite storage is closed
- Log bad tracker URL error
- Fix incorrect EOF when decoding some peer protocol message types

## [v1.52.0] - 2023-05-24

- Reintroduce torrent-wide PEX throttling
- Attribute accepted connection to holepunching when connect message is late
- Fix filecache issues on Windows
- Fix `addrPortOrZero` for unix sockets on Windows
- Various Windows test fixes
- Make fs a separate module
- Run Go CI test job on macOS and Windows
- Add WebRTC ICE servers config (#824)

## [v1.51.3] - 2023-05-24

- Fix `ClientConfig.Logger.SetHandlers` being clobbered

## [v1.51.2] - 2023-05-23

- Add holepunch metrics and message fuzzing
- Print peer ID in ASCII-only
- Fix panic logging unknown holepunch error code

## [v1.51.1] - 2023-05-19

- Report LTEP extensions in status output
- Move `PeerClientName` and `PeerExtensionIDs` to `PeerConn`
- Fix issue #795 (#807)
- Add doc comment for `Torrent.BytesMissing`

## [v1.51.0] - 2023-05-19

Large release with **holepunching support** (ut_holepunch, BEP 55).

- Implement `ut_holepunch` protocol support (`e86e6244`)
- Attempt holepunch after initial dial fails
- Add holepunching stats and tests
- Support multiple ongoing half-open attempts
- Add `Client.Stats` with `ActiveHalfOpenAttempts`
- Add `ClientConfig.DialRateLimiter`
- Rate limit received PEX messages per connection
- Fix overflow in average download rate
- Use `netip.AddrPort` in PEX code and filter unusable addrs much sooner
- Prefer outgoing connections from higher to lower peer IDs
- Try to balance incoming and outgoing conns per torrent
- Switch Go CI to go1.20

## [v1.50.0] - 2023-04-04

- Add `AddTorrentOpts.InfoBytes`
- Expose `StringAddr`
- Import generics as `g`

## [v1.49.1] - 2023-04-03

- bencode: Only use `unsafe.String` for go>=1.20

## [v1.49.0] - 2023-03-20

- Add `Peer.Torrent` accessor
- Expose UDP tracker error response type
- Start a UDP tracker server implementation (`eb9c032f`)
- Support HTTP tracker server
- Support upstream trackers and alternate remote host resolution
- Add upstream announce gating and tracing
- Limit peer request data allocation
- Forward leechers and seeders announce handler results
- Default to announcing as leecher
- bencode: Support parsing strings into bool

## [v1.48.1] - 2023-02-18

- Fix negative bencode string length parsing
- Check for chunks overflowing piece bounds on request read
- Sleep webseed peers after unhandled errors
- Update tidwall/btree

## [v1.48.0] - 2022-12-17

- Change default webseed path escaping to work for all S3-compatible providers
- Add fuzzing for webseed path escaping
- Support custom headers when dialling WS connection to tracker (#789)
- Modify HTTP request before sending (#787)
- Support providing a `DialContext` for the HTTP client (#786)
- Pass `TrackerDialContext` to webtorrent trackers (#785)
- Retrieve file via HTTP URL in metainfo (#778)
- Move many types into subpackages
- Group Client DHT and tracker config
- Support marshalling http tracker response peers
- Run default DHT with table maintainer

## [v1.47.0] - 2022-09-18

- Limit amount of peers per UDP packet (#771)
- Use `RLock` where possible (#766, #767)
- Add OpenTelemetry tracing to webtorrent WebRTC resources
- Support announcing to webtorrent trackers without offers
- `cmd/torrent create`: Add piece length and private options
- `cmd/torrent serve`: Support multiple file paths
- Add ability to set `DialContext`/`ListenPacket` for tracker announcements (#760)
- Do torrent storage flush on piece completion (#755)
- Use `metainfo.ChoosePieceLength` from more locations

## [v1.46.0] - 2022-06-25

- Check that incoming peer request chunk lengths don't exceed upload rate limiter burst size
- Optimize torrent piece length (#758)
- Add `Client.PublicIPs`
- Update tidwall/btree (0.7.2 -> 1.3.1) (#757)

## [v1.45.0] - 2022-06-20

- Rework peer connection writer to keep individual writes smaller
- `cmd/torrent serve`: Print magnet link with tracker defaults
- Bump up the local client reqq

## [v1.44.0] - 2022-06-01

- Revert "Switch requestState to be a slice"
- Implement a public `Peer.DownloadRate` (#750)

## [v1.43.1] - 2022-05-12

- Use `Option` for cached `Torrent` length
- Set debug log level for outgoing connection error

## [v1.43.0] - 2022-05-11

- Add fallback piece ordering for non-readahead priorities
- Use reusable roaring iterators
- Default 64 MiB max unverified bytes
- Use a generic heap implementation for request selection
- Order readahead requests by piece index
- Add typed roaring bitmap
- Infer `pp.Decoder.MaxLength` from chunk size (#743)
- `cmd/torrent`: Export Prometheus metrics
- Add custom URL encoder for webseeds (#740)
- Use Torrent/PeerConn logger instead of default logger (#736, #740)

## [v1.42.0] - 2022-04-11

- Implement smart banning using generics (`53cf5080`)
- Support banning webseeds and dropping matching peers on IP ban
- Switch to ajwerner/btree and tidwall/btree generics for piece request ordering
- Expose `Torrent.UseSources` and `Torrent.AddWebSeeds`
- Add `cmd/torrent-create -u` and `-i` flags
- Use HTTP proxy config for torrent sources
- Expose `webseed.EscapePath`
- Pull `GO_LOG` support from anacrolix/log
- Exclusively use crawshaw instead of zombiezen for sqlite
- Add scrape subcommand to `cmd/torrent`
- Fix v4 in v6 IPs from being banned as IPv4
- Fix race in `MergeSpec` using `DisableInitialPieceCheck`
- go1.18 support

## [v1.41.0] - 2022-02-20

- Format code with gofumpt (#724)
- Pass client logger to go-libutp sockets (#722)
- Pull webrtc SCTP Transport wasm support
- Use webrtc selected ICE candidate for peer addresses
- Switch from `missinggo/MultiLess` to `anacrolix/multiless`
- bencode: Support decoding `""` as dict key
- bencode: Return `ErrUnexpectedEOF` instead of EOF in the middle of values
- Add `bencode.Decoder.MaxStrLen`
- Reject peer requests on data read failures

## [v1.40.2] - 2022-02-11

- Backport: Reject peer requests on data read failures

## [v1.40.1] - 2021-12-27

- Reject peer requests on data read failures
- Reduce some logging

## [v1.40.0] - 2021-12-27

- Use relative availabilities to determine piece request order (`506ff8d0`)
- Dynamic outbound max requests
- Allow stealing from slower connections within priority classes
- Apply download rate limiter to webseeds
- Make `Torrent.cancelRequestsForPiece` more efficient

## [v1.39.2] - 2021-12-16

- Retract v1.39.0 due to peer-requesting issues
- Fix various benchmark failures
- Optimizations in `PieceRequestOrder.Update` and item comparisons
- Fix go-libutp import when CGO is disabled

## [v1.39.1] - 2021-12-13

- Add `Peer.cancelAllRequests` for webseedPeer
- Update requests after deleting all in some corner cases
- Update peer requests if not interested when piece priorities change

## [v1.39.0] - 2021-12-12

Large **request strategy overhaul** with piece request ordering, caching, and work stealing.

- Implement piece request ordering with retained state (`94bb5d40`)
- Cache piece request orderings
- Partition piece request strategy by storage capacity key
- Try request stealing between connections
- Use zombiezen sqlite for piece completion
- Various bencode fixes: integer parsing, dict key ordering, leading zeroes
- PEX: fluid event log and use new `NodeAddr` search methods
- Do webseed request updates asynchronously
- Handle 503 returns from webseed peer endpoints

## [v1.38.1] - 2021-12-12

- Retract last few minor versions with peer-requesting issues

## [v1.38.0] - 2021-11-16

- Switch to `github.com/anacrolix/fuse`
- Add `Reader.SetReadaheadFunc` with context
- Provide context to readahead func

## [v1.37.0] - 2021-11-12

- Improve error handling for bad webseeds
- Pass HTTP Proxy config into webseeding HTTP client
- Allow non-partial webseed part responses for small files
- Don't use non-directory webseed URLs for multi-file torrents
- Increment webseed peer piece availability

## [v1.36.0] - 2021-11-10

- `cmd/torrent`: Add `serve` subcommand
- `cmd/torrent`: Add `bencode {json,spew}` commands
- Export `addTorrentOpts`
- bencode: Fix marshalling of unaddressable array of bytes

## [v1.35.0] - 2021-11-01

- Add custom DNS lookup function for tracker scraper (#trackerscraper)
- Fix unnecessary modification of `Torrent.CancelPieces` API
- bencode: Encode arrays of bytes as strings

## [v1.34.1] - 2021-10-29

- Fix `Torrent.CancelPieces` API (backport)
- Check if torrent is closed before handling peer request data read failures
- Fix panic in benchmark

## [v1.34.0] - 2021-10-27

Large release implementing **per-peer requesting** and **BEP 6 fast extension** compliance.

- Change peer requesting to spread requests out evenly (`0f53cbf0`)
- Wait for cancelled requests to be rejected per the spec (BEP 6)
- Don't automatically delete requests if choked with fast extension
- Handle allowed fast while choked when requests exist in same piece
- Implement pending requests using BSI (bitmap index)
- Add `DisableInitialPieceCheck` option (#677)
- Support minimum peer extensions
- Track requests preserved across chokings
- Use roaring bitmap for pending pieces
- Add reasons for `updateRequests` to be triggered

## [v1.33.1] - 2021-10-28

- go mod download fix

## [v1.33.0] - 2021-10-07

- Return errors from `Client.Close`
- Upgrade `Torrent.GotInfo` with chansync
- Switch `Peer._peerPieces` to use raw roaring Bitmap type
- Apply some lints from GoLand

## [v1.32.0] - 2021-09-30

Large **performance optimization** release with many community contributions.

- Extensive bencode optimizations (#649, #651, #652, #656)
- Many inlineable method optimizations (#577, #594, #601, #603, #605, #612, #615, #621, #622, #623, #625, #626, #633)
- Drop `bradfitz/iter`, `xerrors`, and `missinggo/slices` dependencies
- Default sqrt readahead algorithm
- Begin extracting `squirrel` from storage/sqlite
- Track dirty chunks in a single bitmap on Torrent
- Use an iterator to skip through dirty chunks
- Rework Reader waiting and storage close handling
- Create default constructor for Client (#567)
- Fix http announce of infohash containing `' '` bytes (#591)

## [v1.31.0] - 2021-09-02

- Add `storage.NewFileOpts` with "no name" handling
- Fix panic on double Close of sqlite piece completion DB
- Fix some DeepSource lints

## [v1.30.4] - 2021-08-22

- Avoid reallocating keep alive timer on each pass
- Don't run linter on master branch

## [v1.30.3] - 2021-08-19

- Fix data race closing incoming PeerConn
- Fix deadlock when checking whether to send keep alive
- Rewrite `peerConnMsgWriter.run`
- Add linter CI (#542)
- Use `roaring.Bitmap` directly for completed pieces

## [v1.30.2] - 2021-08-13

- Fix mmap panic on darwin with Go 1.17

## [v1.30.1] - 2021-08-12

- Fix panic unmarshalling bencode dict into unsupported type
- Fix allocation of empty `DhtNodes` in `TorrentSpec`

## [v1.30.0] - 2021-08-11

- Full-client request strategy implementation (`56e5d08e`)
- Rework `storage.TorrentImpl` to support shared capacity key
- Add client-level max unverified bytes
- Apply next request state asynchronously
- Extract request strategy into a separate module
- Track piece availability at the Torrent-level
- Fix sqlite piece completion
- Determine peer max requests based on receive speed
- Create go.yml CI workflow (#497)
- Build tags to disable packages if necessary (#499)

## [v1.29.2] - 2021-07-26

- Trim UDP tracker client read allocations
- Close torrent storage asynchronously on drop

## [v1.29.1] - 2021-07-14

- Fix `go:build` directives

## [v1.29.0] - 2021-06-27

Large release: **rewritten UDP tracker client** and **storage hashing API**.

- Rewrite UDP tracker client (`333c878d`)
- Extract HTTP tracker client into separate package
- Extract protocol-agnostic tracker Client
- Allow storage backends to do their own hashing (#518)
- Add `ClientConfig.AcceptPeerConnections`
- Remove conntrack, expose `Torrent.AnnounceToDht`
- Add `storage/disabled`
- bencode: Improve support for embedded structs and anonymous pointers
- Add `DialFirst` exposure
- Add explicit metadata extension types
- Remove sqlite piece-resource storage

## [v1.28.0] - 2021-05-14

- Default to sqlite piece completion for dir if cgo enabled
- Implement sqlite directly without using piece resources (`afea2809`)
- Expose `SetSynchronous` and various blob cleanup styles
- Track download rate and chunks received in nested expvar
- Big rename of files and types in storage
- Create SECURITY.md

## [v1.27.0] - 2021-05-09

- Allow custom `PieceCompletion` (#486)
- Change `ClientImpl` to `ClientImplCloser`

## [v1.26.1] - 2021-05-04

- Big logging cleanup to improve experience from README

## [v1.26.0] - 2021-03-25

- Make tracker order in `Metainfo.Magnet` deterministic

## [v1.25.1] - 2021-03-12

- Upgrade to pion/webrtc@v3
- PEX: impede full-meshing in tracker-less swarms with cooldown
- Include webseed URLs in `Torrent.Metainfo` output
- Treat 404 responses from webseed peers as fatal
- Add `ClientConfig.ConfigureAnacrolixDhtServer`
- Add `PeerStorer` interface

## [v1.25.0] - 2021-02-09

- Limit conns per host across webseed clients
- Fix closing of webseed peers

## [v1.24.0] - 2021-02-05

- Expose `mmap_size` in sqlite storage, change default to 8 MiB
- Use locks on piece per resource pieces to prevent races
- Fix Close race in sqlite storage when batch writes disabled

## [v1.23.0] - 2021-02-02

- Fix sqlite storage for numconns 1
- Switch to reading consecutive incomplete chunks
- Fix stalls for responsive transfer tests

## [v1.22.0] - 2021-01-29

- Rework webseed peers to use a pool of requesters
- Remove requests as soon as chunk data is received
- Expose more callbacks and `Request`/`ChunkSpec` types
- Add sqlite-storage-cli
- Expose `Peer.Network` and `ReceivedUsefulData` callback
- Export `Peer`
- Implement `encoding.TextMarshaler` for `metainfo.Hash`

## [v1.21.0] - 2021-01-19

- Add `DropMutuallyCompletePeers` ClientConfig field
- Align webtorrent tracker to BEP-3
- Reannounce webtorrent webrtc offers on reconnect
- Fix panic on Ping/WriteMessage for webtorrent
- Fix boundary conditions trimming sqlite3 storage cache

## [v1.20.0] - 2021-01-04

- Add `mse.ReceiveHandshakeEx` for optimized handshakes
- Fix "none" event for WebTorrent announces
- Document `ClientConfig.DisableAcceptRateLimiting`
- Generalize internal string-limiter Key type

## [v1.19.2] - 2020-12-21

- Further fixes to webseed path encoding

## [v1.19.1] - 2020-12-21

- Add deprecated `ParseMagnetURI`

## [v1.19.0] - 2020-12-17

- sqlite storage: Add capacity management and batched writes
- Read from more than a single piece in each read to Torrent storage
- Performance improvements to PEX (`c1d189ed`)
- Mark piece complete without Client lock
- Read peer request data without Client lock
- Support `x.pe` magnet link parameter
- Add `ReceiveEncryptedHandshakeSkeys` callback
- Implement `fmt.Formatter` for `metainfo.Hash`
- sqlite storage: Buffer and batch writes with mmap support

## [v1.18.1] - 2020-10-28

- Fix peer request sleepiness

## [v1.18.0] - 2020-10-15

- Sanitize metainfo file paths for file-based storage
- Add sqlite data storage implementation (`d820f786`)
- Add `PeerConnClosed` callback
- Handle webseed HTTP response status codes
- Separate peer from PeerConn (continued from v1.16.0)

## [v1.17.1] - 2020-10-07

- Fix webseed requests for non-trivial path components

## [v1.17.0] - 2020-10-06

- Expose `Client.ConnStats`
- Include `ip` and `key` params in HTTP announces
- Limit half-open connections at the Client level
- Limit simultaneous announces to the same URL
- Optimize padding on `Piece` struct

## [v1.16.0] - 2020-09-03

Large release with **WebTorrent support** and **webseed** implementation.

- WebTorrent (webtorrent) support via pion/webrtc (#341)
- PEX: Share current connections with peers (BEP 11)
- Webseed (BEP 19) initial implementation
- Add per-torrent ability to disable uploading/downloading via `TorrentSpec`
- Add `DisableWebseeds` option
- Expose `Torrent.MergeSpec` for webseed/source additions
- Separate peer and PeerConn types (`02adc3f2`)
- Export `PeerImpl` and all its methods
- Abstract out segments mapping
- Switch CI to crawshaw.io/sqlite
- Add `ReadExtendedHandshake` and other client callbacks

## [v1.15.2] - 2020-04-28

- Disable keepalives for HTTP trackers (backport)

## [v1.15.1] - 2020-04-23

- Block updates to latest bazil.org/fuse
- Fix for anacrolix/log v0.7.0

## [v1.15.0] - 2020-03-24

- Support custom DHT servers
- Expose `PeerConn.PeerPieces`
- Differentiate between `storage.ClientImpl` and `ClientImplCloser`
- Add `Piece.State`
- Disable data downloading on storage write errors
- Make `io.EOF` an expected error from `storage.Piece.ReadAt`
- Expose `PieceStateRun` formatting

## [v1.14.0] - 2020-02-20

- Add support for non-IP-based networks
- Split Client dialers and listeners
- Extract the transfer tests

## [v1.13.0] - 2020-01-29

- Expose request strategies
- Restore the default duplicate request timeout strategy

## [v1.12.0] - 2020-01-23

- Resource per piece storage: Store incomplete chunks separately
- When piece checks fail, only ban untrusted peers
- Extract the request strategy logic (`4c989da2`)
- Propagate back piece hashing errors
- Disable accept rate limiting by default
- Fix various logging panics and races

## [v1.11.0] - 2020-01-03

- Add connection trust flag
- Possibility to change UPnP ID (#354)
- Use anacrolix/multiless for peer prioritization
- Proxy URL support with listener disabling

## [v1.10.0] - 2019-12-13

- Coalesce piece state change notifications on client unlock
- Use `path.utf8` first for some torrent (#350)
- Add `BytesCompleted` method for files (#347, #348)
- Export Peer function (#343)
- Export well known constants (#346)

## [v1.9.0] - 2019-11-07

- Move to anacrolix/stm and etcd-io/bbolt
- Use missinggo/v2/conntrack
- Rename peer source constants

## [v1.8.2] - 2019-10-11

- Don't close shared client piece completion in mmap storage
- Fix test for issue #335

## [v1.8.1] - 2019-10-04

- Fix logging panic in `BenchmarkConnectionMainReadLoop`

## [v1.8.0] - 2019-10-03

- Add `Client.String`
- Add `metainfo.Magnet.Params` for more open handling
- Prefix torrent logger message text
- Pass logger to DHTs
- Switch CI to go1.13

## [v1.7.1] - 2019-08-23

- Fix crash when receiving a request when we don't yet have the torrent info

## [v1.7.0] - 2019-08-21

- Restrict the number of concurrent piece hashes
- Upgrade to simplified logger
- Improve logging throughout
- Add `mse/cmd/mse`
- metainfo: Add fuzzing func

## [v1.6.0] - 2019-08-15

- Update all imports of dht to v2
- Don't include the handshake in the dial timeout for outgoing connections

## [v1.5.2] - 2019-07-30

- Fix race spewing Client stats
- `NewClient` nil `ClientConfig` should use dynamic port

## [v1.5.1] - 2019-07-26

- Fix tests on 32-bit architectures

## [v1.5.0] - 2019-07-25

- Rework header obfuscation with fallback support
- Try with the non-preferred header obfuscation if there's an error
- Ignore cached piece completion state when verifying data

## [v1.4.0] - 2019-07-17

- Fix announcing to S3 HTTP trackers
- Use fork of elgatito/upnp with go module files

## [v1.3.1] - 2019-07-17

- Send tracker stopped event from the tracker scraper routine

## [v1.3.0] - 2019-07-16

- bencode: Decode singleton lists of the expected type
- Improve `UnmarshalTypeError` string and list parsing error context
- Count client listener accepts

## [v1.2.0] - 2019-06-13

- Track concurrent chunk writes
- Add Started and Stopped events
- Add `OnQuery` hook
- Allow `ConnStats` being marshalled to JSON

## [v1.1.4] - 2019-04-24

- torrentfs: Fix directory listing basename extraction bug
- torrentfs: Fix ENOENT for root directory entries
- Check if peer ID exists

## [v1.1.3] - 2019-04-10

- Fix segfault on nil conntrack.EntryHandle when dialing
- When failing to read stored data, update completion state for the failed piece
- Make the default conntracker instance unlimited

## [v1.1.2] - 2019-03-29

- Fix leaked conntrack.EntryHandle

## [v1.1.1] - 2019-03-20

- Fix race condition in `Torrent.SetDisplayName`

## [v1.1.0] - 2019-03-19

- Switch entirely to anacrolix/log
- Panic on chunk write errors
- Add more flags to torrent-create
- Fix cancellation of DHT announce when peers are wanted
- Restart DHT announces at regular intervals

## [v1.0.1] - 2019-02-19

- Use a tagged version of anacrolix/log

## [v1.0.0] - 2019-01-08

Initial stable release.

[v1.63.0]: https://github.com/anacrolix/torrent/compare/v1.62.0...v1.63.0
[v1.62.0]: https://github.com/anacrolix/torrent/compare/v1.61.0...v1.62.0
[v1.61.0]: https://github.com/anacrolix/torrent/compare/v1.60.0...v1.61.0
[v1.60.0]: https://github.com/anacrolix/torrent/compare/v1.59.1...v1.60.0
[v1.59.1]: https://github.com/anacrolix/torrent/compare/v1.59.0...v1.59.1
[v1.59.0]: https://github.com/anacrolix/torrent/compare/v1.58.1...v1.59.0
[v1.58.1]: https://github.com/anacrolix/torrent/compare/v1.58.0...v1.58.1
[v1.58.0]: https://github.com/anacrolix/torrent/compare/v1.57.1...v1.58.0
[v1.57.1]: https://github.com/anacrolix/torrent/compare/v1.57.0...v1.57.1
[v1.57.0]: https://github.com/anacrolix/torrent/compare/v1.56.1...v1.57.0
[v1.56.1]: https://github.com/anacrolix/torrent/compare/v1.56.0...v1.56.1
[v1.56.0]: https://github.com/anacrolix/torrent/compare/v1.55.0...v1.56.0
[v1.55.0]: https://github.com/anacrolix/torrent/compare/v1.54.1...v1.55.0
[v1.54.1]: https://github.com/anacrolix/torrent/compare/v1.54.0...v1.54.1
[v1.54.0]: https://github.com/anacrolix/torrent/compare/v1.53.3...v1.54.0
[v1.53.3]: https://github.com/anacrolix/torrent/compare/v1.53.2...v1.53.3
[v1.53.2]: https://github.com/anacrolix/torrent/compare/v1.53.1...v1.53.2
[v1.53.1]: https://github.com/anacrolix/torrent/compare/v1.53.0...v1.53.1
[v1.53.0]: https://github.com/anacrolix/torrent/compare/v1.52.8-beta...v1.53.0
[v1.52.8-beta]: https://github.com/anacrolix/torrent/compare/v1.52.7...v1.52.8-beta
[v1.52.7]: https://github.com/anacrolix/torrent/compare/v1.52.6...v1.52.7
[v1.52.6]: https://github.com/anacrolix/torrent/compare/v1.52.5...v1.52.6
[v1.52.5]: https://github.com/anacrolix/torrent/compare/v1.52.4...v1.52.5
[v1.52.4]: https://github.com/anacrolix/torrent/compare/v1.52.3...v1.52.4
[v1.52.3]: https://github.com/anacrolix/torrent/compare/v1.52.2...v1.52.3
[v1.52.2]: https://github.com/anacrolix/torrent/compare/v1.52.1...v1.52.2
[v1.52.1]: https://github.com/anacrolix/torrent/compare/v1.52.0...v1.52.1
[v1.52.0]: https://github.com/anacrolix/torrent/compare/v1.51.3...v1.52.0
[v1.51.3]: https://github.com/anacrolix/torrent/compare/v1.51.2...v1.51.3
[v1.51.2]: https://github.com/anacrolix/torrent/compare/v1.51.1...v1.51.2
[v1.51.1]: https://github.com/anacrolix/torrent/compare/v1.51.0...v1.51.1
[v1.51.0]: https://github.com/anacrolix/torrent/compare/v1.50.0...v1.51.0
[v1.50.0]: https://github.com/anacrolix/torrent/compare/v1.49.1...v1.50.0
[v1.49.1]: https://github.com/anacrolix/torrent/compare/v1.49.0...v1.49.1
[v1.49.0]: https://github.com/anacrolix/torrent/compare/v1.48.1...v1.49.0
[v1.48.1]: https://github.com/anacrolix/torrent/compare/v1.48.0...v1.48.1
[v1.48.0]: https://github.com/anacrolix/torrent/compare/v1.47.0...v1.48.0
[v1.47.0]: https://github.com/anacrolix/torrent/compare/v1.46.0...v1.47.0
[v1.46.0]: https://github.com/anacrolix/torrent/compare/v1.45.0...v1.46.0
[v1.45.0]: https://github.com/anacrolix/torrent/compare/v1.44.0...v1.45.0
[v1.44.0]: https://github.com/anacrolix/torrent/compare/v1.43.1...v1.44.0
[v1.43.1]: https://github.com/anacrolix/torrent/compare/v1.43.0...v1.43.1
[v1.43.0]: https://github.com/anacrolix/torrent/compare/v1.42.0...v1.43.0
[v1.42.0]: https://github.com/anacrolix/torrent/compare/v1.41.0...v1.42.0
[v1.41.0]: https://github.com/anacrolix/torrent/compare/v1.40.2...v1.41.0
[v1.40.2]: https://github.com/anacrolix/torrent/compare/v1.40.1...v1.40.2
[v1.40.1]: https://github.com/anacrolix/torrent/compare/v1.40.0...v1.40.1
[v1.40.0]: https://github.com/anacrolix/torrent/compare/v1.39.2...v1.40.0
[v1.39.2]: https://github.com/anacrolix/torrent/compare/v1.39.1...v1.39.2
[v1.39.1]: https://github.com/anacrolix/torrent/compare/v1.39.0...v1.39.1
[v1.39.0]: https://github.com/anacrolix/torrent/compare/v1.38.1...v1.39.0
[v1.38.1]: https://github.com/anacrolix/torrent/compare/v1.38.0...v1.38.1
[v1.38.0]: https://github.com/anacrolix/torrent/compare/v1.37.0...v1.38.0
[v1.37.0]: https://github.com/anacrolix/torrent/compare/v1.36.0...v1.37.0
[v1.36.0]: https://github.com/anacrolix/torrent/compare/v1.35.0...v1.36.0
[v1.35.0]: https://github.com/anacrolix/torrent/compare/v1.34.1...v1.35.0
[v1.34.1]: https://github.com/anacrolix/torrent/compare/v1.34.0...v1.34.1
[v1.34.0]: https://github.com/anacrolix/torrent/compare/v1.33.1...v1.34.0
[v1.33.1]: https://github.com/anacrolix/torrent/compare/v1.33.0...v1.33.1
[v1.33.0]: https://github.com/anacrolix/torrent/compare/v1.32.0...v1.33.0
[v1.32.0]: https://github.com/anacrolix/torrent/compare/v1.31.0...v1.32.0
[v1.31.0]: https://github.com/anacrolix/torrent/compare/v1.30.4...v1.31.0
[v1.30.4]: https://github.com/anacrolix/torrent/compare/v1.30.3...v1.30.4
[v1.30.3]: https://github.com/anacrolix/torrent/compare/v1.30.2...v1.30.3
[v1.30.2]: https://github.com/anacrolix/torrent/compare/v1.30.1...v1.30.2
[v1.30.1]: https://github.com/anacrolix/torrent/compare/v1.30.0...v1.30.1
[v1.30.0]: https://github.com/anacrolix/torrent/compare/v1.29.2...v1.30.0
[v1.29.2]: https://github.com/anacrolix/torrent/compare/v1.29.1...v1.29.2
[v1.29.1]: https://github.com/anacrolix/torrent/compare/v1.29.0...v1.29.1
[v1.29.0]: https://github.com/anacrolix/torrent/compare/v1.28.0...v1.29.0
[v1.28.0]: https://github.com/anacrolix/torrent/compare/v1.27.0...v1.28.0
[v1.27.0]: https://github.com/anacrolix/torrent/compare/v1.26.1...v1.27.0
[v1.26.1]: https://github.com/anacrolix/torrent/compare/v1.26.0...v1.26.1
[v1.26.0]: https://github.com/anacrolix/torrent/compare/v1.25.1...v1.26.0
[v1.25.1]: https://github.com/anacrolix/torrent/compare/v1.25.0...v1.25.1
[v1.25.0]: https://github.com/anacrolix/torrent/compare/v1.24.0...v1.25.0
[v1.24.0]: https://github.com/anacrolix/torrent/compare/v1.23.0...v1.24.0
[v1.23.0]: https://github.com/anacrolix/torrent/compare/v1.22.0...v1.23.0
[v1.22.0]: https://github.com/anacrolix/torrent/compare/v1.21.0...v1.22.0
[v1.21.0]: https://github.com/anacrolix/torrent/compare/v1.20.0...v1.21.0
[v1.20.0]: https://github.com/anacrolix/torrent/compare/v1.19.2...v1.20.0
[v1.19.2]: https://github.com/anacrolix/torrent/compare/v1.19.1...v1.19.2
[v1.19.1]: https://github.com/anacrolix/torrent/compare/v1.19.0...v1.19.1
[v1.19.0]: https://github.com/anacrolix/torrent/compare/v1.18.1...v1.19.0
[v1.18.1]: https://github.com/anacrolix/torrent/compare/v1.18.0...v1.18.1
[v1.18.0]: https://github.com/anacrolix/torrent/compare/v1.17.1...v1.18.0
[v1.17.1]: https://github.com/anacrolix/torrent/compare/v1.17.0...v1.17.1
[v1.17.0]: https://github.com/anacrolix/torrent/compare/v1.16.0...v1.17.0
[v1.16.0]: https://github.com/anacrolix/torrent/compare/v1.15.2...v1.16.0
[v1.15.2]: https://github.com/anacrolix/torrent/compare/v1.15.1...v1.15.2
[v1.15.1]: https://github.com/anacrolix/torrent/compare/v1.15.0...v1.15.1
[v1.15.0]: https://github.com/anacrolix/torrent/compare/v1.14.0...v1.15.0
[v1.14.0]: https://github.com/anacrolix/torrent/compare/v1.13.0...v1.14.0
[v1.13.0]: https://github.com/anacrolix/torrent/compare/v1.12.0...v1.13.0
[v1.12.0]: https://github.com/anacrolix/torrent/compare/v1.11.0...v1.12.0
[v1.11.0]: https://github.com/anacrolix/torrent/compare/v1.10.0...v1.11.0
[v1.10.0]: https://github.com/anacrolix/torrent/compare/v1.9.0...v1.10.0
[v1.9.0]: https://github.com/anacrolix/torrent/compare/v1.8.2...v1.9.0
[v1.8.2]: https://github.com/anacrolix/torrent/compare/v1.8.1...v1.8.2
[v1.8.1]: https://github.com/anacrolix/torrent/compare/v1.8.0...v1.8.1
[v1.8.0]: https://github.com/anacrolix/torrent/compare/v1.7.1...v1.8.0
[v1.7.1]: https://github.com/anacrolix/torrent/compare/v1.7.0...v1.7.1
[v1.7.0]: https://github.com/anacrolix/torrent/compare/v1.6.0...v1.7.0
[v1.6.0]: https://github.com/anacrolix/torrent/compare/v1.5.2...v1.6.0
[v1.5.2]: https://github.com/anacrolix/torrent/compare/v1.5.1...v1.5.2
[v1.5.1]: https://github.com/anacrolix/torrent/compare/v1.5.0...v1.5.1
[v1.5.0]: https://github.com/anacrolix/torrent/compare/v1.4.0...v1.5.0
[v1.4.0]: https://github.com/anacrolix/torrent/compare/v1.3.1...v1.4.0
[v1.3.1]: https://github.com/anacrolix/torrent/compare/v1.3.0...v1.3.1
[v1.3.0]: https://github.com/anacrolix/torrent/compare/v1.2.0...v1.3.0
[v1.2.0]: https://github.com/anacrolix/torrent/compare/v1.1.4...v1.2.0
[v1.1.4]: https://github.com/anacrolix/torrent/compare/v1.1.3...v1.1.4
[v1.1.3]: https://github.com/anacrolix/torrent/compare/v1.1.2...v1.1.3
[v1.1.2]: https://github.com/anacrolix/torrent/compare/v1.1.1...v1.1.2
[v1.1.1]: https://github.com/anacrolix/torrent/compare/v1.1.0...v1.1.1
[v1.1.0]: https://github.com/anacrolix/torrent/compare/v1.0.1...v1.1.0
[v1.0.1]: https://github.com/anacrolix/torrent/compare/v1.0.0...v1.0.1
[v1.0.0]: https://github.com/anacrolix/torrent/releases/tag/v1.0.0
