# Building WebRTC on machines that cannot reach Google, without changing depot_tools

depot_tools (gclient, the cipd wrapper, gsutil.py, download_from_google_storage)
is Google's, and it has Google's addresses written into its code. Instead of
changing the code, make those names lead to the service:

- **DNS** on the build network resolves
  `chrome-infra-packages.appspot.com`, `storage.googleapis.com`,
  `www.googleapis.com` and `commondatastorage.googleapis.com` to the service
  (a hosts file in the runner image does the same for one machine).
- **A private CA** that the build machines trust, **limited by name
  constraints to exactly these names**, signs the service's certificate. The
  CA cannot vouch for anything else, even if its key leaks. Install it only on
  build machines, never on machines that browse the web, and keep its key
  offline.
- **The service** listens on 443 with that certificate (`-tls-cert`,
  `-tls-key`; see the README) and a `-public-url` that is one of those names,
  so that the file links it hands out match the certificate. It already
  answers with the paths those hosts use: CIPD (`/prpc/...`, `/client`), the
  GCS JSON API (`/storage/v1/...`, which is also what `www.googleapis.com` is
  asked for the gsutil package), downloads (`/download/...`) and the plain
  `/<bucket>/<object>` form that clang's update.py uses.
- Two tools do not read the system trust store: gsutil (give it the CA with a
  boto file, `ca_certificates_file`) and Python from some distributions
  (`SSL_CERT_FILE`). These are settings of those tools, not changes to them.
- `DEPOT_TOOLS_UPDATE=0` and, for PyPI wheels, `VPYTHON_AR_URL` are
  documented options of depot_tools and vpython.

`scripts/airgap/try-google-names.sh` tries this on one machine (hosts entries,
the CA, the service on 443) and undoes it with `down`:

    scripts/airgap/try-google-names.sh up ~/google-names /path/to/cipd-meta-service
    # then export what it prints, and run gclient with a stock depot_tools
    scripts/airgap/try-google-names.sh down ~/google-names

`certs` only makes the CA and the certificate. The CA's `nameConstraints`
extension makes a certificate for any other name fail verification.

Because depot_tools stays as Google ships it, updating it is just an update:
there is no fork to rebase. The cost is infrastructure you must control: DNS
(or the hosts file of the image) and the trust store of the build machines.

## What to know

- A name that the service does not answer is simply unreachable, so a tool
  that needs something that was not mirrored fails visibly.
- `www.googleapis.com` is used for more than the gsutil package metadata. A
  tool that calls another API there gets "not implemented".
- The gsutil package itself (`pub/gsutil_<version>.zip`, the version is
  `VERSION` in gsutil.py) must be mirrored like any other object:
  `gcs-mirror -object pub/gsutil_5.35.zip ...`.
- Things that are not covered: PyPI wheels for vpython (a PyPI proxy and
  `VPYTHON_AR_URL`), git (mirrors and the remotes in `.gclient`), and the
  Visual Studio toolchain on Windows, which comes from the runner image
  (`DEPOT_TOOLS_WIN_TOOLCHAIN=0`).
