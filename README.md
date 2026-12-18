# cipd-meta-service

A small read-only, CIPD-compatible metadata service. It answers the requests
the `cipd` client makes to install packages (`ResolveVersion`, `GetInstanceURL`)
from a static `index.json` and serves package files from a local directory.
Intended for air-gapped or mirrored environments where the public CIPD backend
is not reachable.

**Status:** MVP. Verified with `cipd` 2.10.0 (depot_tools) for resolving by
ref, tag and instance ID, and for the not-found path. Instances with SHA-256
IDs (current packages) and legacy SHA-1 IDs (40 hex characters, e.g.
`infra/python/wheels/*`) are supported; `cipd-meta-mirror` verifies a
downloaded file with the algorithm of its instance ID.

## Quick start

    go run ./cmd/cipd-meta-indexer -root ./store -file ./store/pkg.cipd \
      -name my/pkg/linux-amd64 -refs latest -tags version:1.0
    go run ./cmd/cipd-meta-service -root ./store

    cipd ensure -ensure-file ensure.txt -root ./out -service-url http://127.0.0.1:8099

## How it works

- `cipd-meta-indexer` hashes a `.cipd` file and records it, with refs and
  tags, in `index.json`.
- `cipd-meta-service` loads the index, resolves versions, and returns a
  download URL. Only files listed in the index are served.
- The index is reloaded periodically and on SIGHUP; a broken index never
  replaces a working one.

## Nexus mode

Instead of a local directory the service can read the index from a Nexus raw
repository and point clients at package files in another one:

    NEXUS_USER=reader NEXUS_PASSWORD=... cipd-meta-service \
      -nexus-index-url https://nexus.example/repository/cipd-index \
      -nexus-files-url https://nexus.example/repository/cipd-packages

The service only reads. Clients download package files from Nexus directly, so
the files repository must be readable by them (for example anonymously inside
the internal network). Use two repositories: package files never change
(forbid redeploy), the index does (allow redeploy).

## Mirroring

`cipd-meta-mirror` copies packages from the public CIPD backend into the store
and records them in the index. It needs internet access and write access, so
run it only in the sync zone.

    # one package; -dry-run first to see what would change
    cipd-meta-mirror -dry-run -package infra/tools/foo/linux-amd64 -version latest \
      -store-dir ./store

    # many packages: one "<package> <version>" per line
    NEXUS_USER=mirror NEXUS_PASSWORD=... cipd-meta-mirror -list packages.txt \
      -nexus-files-url https://nexus.example/repository/cipd-packages \
      -nexus-index-url https://nexus.example/repository/cipd-index

- Package files are written first, the index last.
- The version from DEPS is recorded as a tag or ref, so clients that ask for
  it find it. An instance ID creates no tag or ref.
- A tag that already points to another instance is an error. A ref is moved
  only with `-allow-move-ref`.
- The downloaded file's SHA-256 must match the instance ID that upstream
  resolved, otherwise nothing is written.
- Before every index change the previous index is saved as
  `snapshots/index-<time>.json` in the index store.
- Run one mirror at a time (in GitLab CI: `resource_group`).
- It drives the `cipd` client (`cipd resolve`, `cipd pkg-fetch`).

## Finding what is missing

When a client asks for a version that is not in the index, the service logs a
line `MISSING <package> <version>`. Turn the log into a mirror list:

    grep MISSING service.log | sed 's/.*MISSING //' | sort -u > missing.txt
    cipd-meta-mirror -list missing.txt -store-dir ./store

## CIPD client distribution

The depot_tools wrappers (`cipd`, `cipd.bat`) check the CIPD client on every
run (`cipd selfupdate`) and download it from the backend when it is missing
(`GET /client?platform=...&version=...`). The service answers both, so that
wrappers pointed at it work without Google:

- `POST /prpc/cipd.Repository/DescribeClient` returns the URL, size and SHA-256
  of the unpacked client binary of an `infra/tools/cipd/<platform>` instance.
- `GET /client?platform=P&version=V` redirects to that binary.

`cipd-meta-mirror` extracts the binary from `infra/tools/cipd/<platform>`
packages and records it in the index. Pass depot_tools' digests file to refuse
any client that does not match what depot_tools pins:

    V=$(cat depot_tools/cipd_client_version)
    for p in linux-amd64 mac-arm64 windows-amd64; do
      echo "infra/tools/cipd/$p $V"
    done > cipd-client.txt
    cipd-meta-mirror -list cipd-client.txt \
      -client-digests depot_tools/cipd_client_version.digests \
      -store-dir ./store

Packages that are already in the index get their client added by running the
same command again; nothing is downloaded twice.

Upgrade the service before running the new mirror: the index now has an
optional `client` field on instances, and older services reject unknown fields.

## HTTPS

Serve HTTPS with a certificate and key in PEM files:

    cipd-meta-service -addr 0.0.0.0:8443 \
      -tls-cert /etc/cipd/server.pem -tls-key /etc/cipd/server.key \
      -nexus-index-url ... -nexus-files-url ...

- TLS 1.2 or newer. In local mode `-public-url` defaults to `https://<addr>`.
- The certificate is re-read on SIGHUP and every `-reload-interval` when its
  files change. A replacement that cannot be loaded (a certificate that does
  not match its key, a half-copied file) is logged and the previous
  certificate keeps being served. The expiry date is logged at start and on
  reload, with a warning in the last 14 days.
- The certificate must name the host that clients use (for example
  `cipd-proxy`) as a subject alternative name, and clients must trust the CA
  that issued it.
- Plain HTTP on an address other than loopback prints a warning. Use TLS in
  the service or in a reverse proxy in front of it.

For tests, `scripts/gen-dev-cert.sh` makes a private CA and a server
certificate:

    scripts/gen-dev-cert.sh ./certs cipd-proxy localhost 127.0.0.1

Give `ca.pem` to the clients and keep `ca.key` offline. For production use a
certificate from your organization's CA, which the clients usually trust
already. Making a client trust a private CA:

- Windows (cipd, PowerShell): `certutil -addstore -f Root ca.pem` in an
  administrator shell.
- macOS: `sudo security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain ca.pem`
- Linux: add it to the system store (`update-ca-certificates` or
  `update-ca-trust`), or point `SSL_CERT_FILE` at a bundle that includes it.
- Python tools (the `gsutil.py` replacement, `uv`) honor `SSL_CERT_FILE`; git
  uses `http.sslCAInfo`.

## Google Cloud Storage objects

Build tools also read files from Google Cloud Storage: `gsutil` (through
depot_tools' `download_from_google_storage` and gclient's `dep_type: gcs`
dependencies) and scripts that fetch URLs such as
`https://storage.googleapis.com/chromium-browser-clang/Win/clang-....tar.xz`.
The service can answer these requests from a mirror, so the build needs
neither Google nor an internet-facing proxy.

What gsutil asks (captured from gsutil 5.35 reading a public object):

    GET /storage/v1/b/<bucket>/o/<object>?alt=json&fields=etag,generation,contentType,
        customerEncryption,size,mediaLink,name,crc32c,contentEncoding,md5Hash&key=...&projection=noAcl
    GET /download/storage/v1/b/<bucket>/o/<object>?generation=<N>&alt=media&key=...   (with a Range header)

The service answers these from a manifest (`gcs-manifest.json`): `generation`,
`alt`, `fields` and `projection` are honored, `key` is ignored. It also answers
object listing, bucket metadata, and the plain `GET /<bucket>/<object>` form,
which is what clang's `update.py` uses. gsutil checks the MD5 and CRC-32C from
the metadata against the bytes it receives, so the manifest stores the real
ones.

The content is stored in a blob store by SHA-256 (`cas/ab/<sha256>`), either
under `-root` or in a Nexus raw repository (`-nexus-gcs-blobs-url`; the
service streams the bytes from it and passes `Range` on, so clients only talk to
the service). Without `gcs-manifest.json` the GCS part is off.

`gcs-mirror` fills it, in the sync zone:

    # objects pinned by generation (gclient dep_type: gcs) or live ones
    gcs-mirror -object chromium-webrtc-resources/b754f9f190aaa0117e54a7a133249c3153fa85ce \
      -store-dir ./store
    gcs-mirror -list gcs-objects.txt \
      -nexus-blobs-url https://nexus.example/repository/gcs-blobs \
      -nexus-index-url https://nexus.example/repository/cipd-index

A list has one `bucket/object[#generation] [sha256=HEX] [size=N]` per line. The
expected SHA-256 and size (from a DEPS `gcs` entry) are checked. The download is
checked against the source's size, MD5 and CRC-32C; nothing is written when
they differ. A generation that is already mirrored with other content is an
error. Without `#generation` the live version is mirrored and becomes the live
one of the manifest; with it the manifest's live version is kept, unless the
object has none yet.

Point gsutil at the service with a boto configuration (`BOTO_CONFIG=...`). The
service must serve HTTPS: tested with gsutil 5.35, a boto file that names an
HTTPS service downloads the file, while one that names a plain HTTP service
makes gsutil wait and retry, probably because it starts a TLS handshake with
a port that speaks HTTP. `is_secure = False` is not an alternative. gsutil also
needs the CA of the service's certificate:

    [Credentials]
    gs_json_host = cipd-proxy
    gs_json_port = 8443

    [Boto]
    ca_certificates_file = /etc/ssl/corp-ca.pem
    https_validate_certificates = True

The host must be one of the certificate's names (see "HTTPS" above).
`BOTO_CONFIG` is inherited by every gsutil that depot_tools starts, including
the one in the checkout's own `src/third_party/depot_tools`, so depot_tools needs
no patch for this: set the variable in the build environment. The service logs
`GCS metadata` and `GCS media` lines for each request, which shows that gsutil
really talks to it. A request for an object that is not mirrored is logged as
`MISSING-GCS <bucket>/<object>[#<generation>]`:

    grep MISSING-GCS service.log | sed 's/.*MISSING-GCS //' | sort -u > gcs-missing.txt
    gcs-mirror -list gcs-missing.txt ...

Limits: objects stored gzip-compressed at the source fail the hash check; there
is no paging in listings; only anonymous reads are served.

## Warming up from DEPS

Mirroring on demand works, but the first `gclient sync` of a cold mirror then
waits for every download. `scripts/warmup.sh` fills the mirror ahead of time,
for all target OSes at once (Linux, Android, iOS, Mac, Windows). Run it in the
sync zone, next to the worker:

    export CIPD_MIRROR_WORKER_TOKEN=...
    scripts/warmup.sh ~/webrtc -worker-url https://worker:8100 -dry-run   # what is missing
    scripts/warmup.sh ~/webrtc -worker-url https://worker:8100            # mirror it

It runs `gclient flatten` in the directory that holds `.gclient`, turns the
result into two lists with `scripts/deps2list.py` (CIPD packages, and GCS
objects), once per profile in the table at the top of `warmup.sh`, and sends
them to the worker with `cipd-meta-warmup`. `gclient flatten` prints a GCS
dependency only as `"url": "gs://bucket/object"`, so those objects are
mirrored at their current generation and without the `sha256` and `size` pins
of `DEPS`; `gclient` checks the pins itself when it downloads the object. A
dependency that does carry the pins (`dep_type: gcs`) is checked at mirroring
time too.
The worker does the downloading and holds the storage credentials, so the job
needs only the worker's address and token.

- It is safe to run again: a version that is already mirrored costs one
  upstream lookup. Refs are never moved, and a tag or generation that is
  mirrored with other content is reported as a failure.
- `-dry-run` exits with 2 if something is missing and 1 if a request failed,
  which a CI job can tell apart. `-report FILE` writes the results as JSON.
- A package whose name comes from `${{platform}}` is listed with the word
  `optional` at the end of its line (`<package> <version> optional`), because
  some platforms have no such package, for example there is no Android SDK for
  Windows. If upstream says `no such package`, the item is reported as
  `unavailable` and the run does not fail. Any other error, or a missing
  package that is not optional, is still a failure.
- Keep `-parallel` at most the worker's `-max-parallel`; extra requests wait
  at the worker.
- If `deps2list.py` stops on an unknown variable, pass it with
  `EXTRA_SET="name=value"`.
- The table in `warmup.sh` lists the combinations of host and target OS:
  Android is built on Linux, iOS on a Mac, and the `-all` rows check out every
  OS from one host, as a `gclient sync` with `target_os` set to all of them
  does. That brings in what only a cross build fetches, for example the Linux
  clang runtime on a Mac. By default all rows are used; `PROFILES="linux
  android"` limits them, and the table is meant to be edited.
- `examples/gitlab-ci-warmup.yml` shows a job that runs on `DEPS` changes and
  every night.

Not covered: what `runhooks` downloads (scripts can fetch anything). Run a real
`gclient runhooks` in the sync zone through the service now and then, and add
what shows up as `MISSING` or `unhandled:` in its log to the lists. Git
repositories are not mirrored either.

## Security notes

- Read-only: no registration, tags or ACL endpoints; they return Unimplemented.
- The index is validated on load: SHA-256 or SHA-1 digests only, no absolute or
  parent-relative file paths, refs and tags must point to known instances.
- Files outside the index are never served, regardless of path tricks.
- Request bodies and index size are bounded; the HTTP server has timeouts.
- There is no authentication or TLS: run it behind a reverse proxy or on a
  trusted network.

## Limitations

- A tag maps to a single instance.
- What `DEPS` needs is found by `scripts/warmup.sh` (see "Warming up from
  DEPS"); what a hook downloads is not, and git repositories are not mirrored.
- `DescribeInstance`, `DescribeClient` and other methods are not implemented.

## License

Apache-2.0
## On-demand CIPD and GCS mirroring (self-healing mode)

The service can request missing CIPD packages and GCS objects from a separately
deployed mirror worker. The service remains read-only; only the worker has
upstream network access and write credentials. Configure the worker with the
same package-file, GCS-blob and index repositories that the service reads:

```sh
export CIPD_MIRROR_WORKER_TOKEN='a-long-random-secret'
# In the sync zone:
go run ./cmd/cipd-meta-mirror-worker \
  -addr 127.0.0.1:8100 \
  -client-digests /path/to/depot_tools/cipd_client_version.digests \
  -nexus-files-url https://nexus.example/repository/cipd-packages \
  -nexus-index-url https://nexus.example/repository/cipd-index \
  -gcs-nexus-blobs-url https://nexus.example/repository/gcs-blobs
# By default the GCS manifest is stored in -nexus-index-url. If it is in a
# separate repository, also pass -gcs-nexus-index-url.

# On the service host (set the same token; use read-only Nexus credentials):
go run ./cmd/cipd-meta-service \
  -addr 127.0.0.1:8443 \
  -nexus-files-url https://nexus.example/repository/cipd-packages \
  -nexus-index-url https://nexus.example/repository/cipd-index \
  -nexus-gcs-blobs-url https://nexus.example/repository/gcs-blobs \
  -mirror-worker-url http://127.0.0.1:8100
```

When a CIPD lookup misses, the service synchronously asks the worker to mirror
that exact package/version (or instance ID), reloads the index, and retries.
When a GCS JSON API request, media download, or simple `/<bucket>/<object>`
request misses, it asks the worker to mirror that exact object (and exact
`generation`, when supplied), reloads `gcs-manifest.json`, and retries.

The GCS worker uses the existing `gcsmirror` pipeline: it fetches upstream
metadata, downloads the requested generation, validates size/MD5/CRC32C and
optional SHA-256/size pins, stores the blob, then publishes the manifest. The
manifest retains `generation`, `contentType`, and custom `metadata`; the service
continues to return the GCS JSON metadata and media semantics. A requested
historical generation is never silently replaced with the live generation.

### Worker on a machine that sees the Google names as the service

If the worker's own hosts file or DNS sends `storage.googleapis.com`,
`chrome-infra-packages.appspot.com` and the other Google names to
cipd-meta-service (a laptop where you tried
[`docs/google-names.md`](docs/google-names.md), or a sync host on the build
network), the worker would call the service and wait for itself. By default
(`-upstream-isolation=true`) the worker therefore sends its upstream traffic,
both the GCS requests and the `cipd` client process, through a small CONNECT
proxy on a loopback port. The proxy:

- resolves names by asking `-upstream-dns` (default `1.1.1.1:53,8.8.8.8:53`)
  directly, so `/etc/hosts` and the system resolver are not used;
- tunnels only to the four Google names (plus the hosts of `-upstream-url`,
  `-gcs-api-url` and `-upstream-hosts`), only on port 443, and the TLS stays end
  to end, so the real Google certificate is still verified;
- refuses an answer that is loopback, link-local or (unless
  `-upstream-allow-private`) private, and says so in the log
  (`upstream_proxy_denied`), which is what you see if the DNS server itself
  redirects the names to the service.

Use `-upstream-isolation=false` when the worker's DNS is correct and UDP/TCP 53
to public resolvers is blocked, and point `-cipd` at a real `cipd` binary
rather than the `depot_tools` wrapper, which fetches its own client.

If the worker is not configured, the existing read-only behavior is preserved.
The worker runs up to `-max-parallel` jobs at once (default 4): packages and
objects download, verify and upload in parallel, and only the short
read-modify-write of `index.json` and of `gcs-manifest.json` is serialized, so
no update is lost. Identical requests share one job, and two requests for the
same file or blob write it once. A job's `-job-timeout` starts when it gets a
slot, not while it waits. Run one worker per index: two workers writing the
same manifest can still overwrite each other. Use a private network and a
strong token. Do not expose its HTTP endpoint to build runners or the
public internet.

The worker can also be started with `-tls-cert` and `-tls-key` when it must be
reached over a network; the service uses the system trust store for HTTPS. Pass
`-client-digests` to pin extracted CIPD client binaries to the digests shipped
with `depot_tools`.

The service emits JSON access/diagnostic events with `request_id`, method,
path, status, and duration. The legacy `MISSING <package> <version>` lines are
preserved for existing collection scripts. `MISSING-GCS` is emitted when the
object is still missing after the on-demand attempt, or when auto-mirroring is
disabled.
