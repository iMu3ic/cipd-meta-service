# cipd-meta-service

A small read-only, CIPD-compatible metadata service. It answers the requests
the `cipd` client makes to install packages (`ResolveVersion`, `GetInstanceURL`)
from a static `index.json` and serves package files from a local directory.
Intended for air-gapped or mirrored environments where the public CIPD backend
is not reachable.

**Status:** MVP. Verified with `cipd` 2.10.0 (depot_tools) for resolving by
ref, tag and instance ID, and for the not-found path. Only SHA-256 instances
are supported.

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

## Security notes

- Read-only: no registration, tags or ACL endpoints; they return Unimplemented.
- The index is validated on load: SHA-256 digests only, no absolute or
  parent-relative file paths, refs and tags must point to known instances.
- Files outside the index are never served, regardless of path tricks.
- Request bodies and index size are bounded; the HTTP server has timeouts.
- There is no authentication or TLS: run it behind a reverse proxy or on a
  trusted network.

## Limitations

- A tag maps to a single instance.
- Packages are mirrored one version at a time; there is no automatic
  discovery of what `DEPS` needs yet.
- `DescribeInstance`, `DescribeClient` and other methods are not implemented.

## License

Apache-2.0