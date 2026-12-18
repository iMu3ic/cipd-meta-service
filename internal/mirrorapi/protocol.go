// Package mirrorapi defines the private protocol between cipd-meta-service,
// the warm-up command and a mirror worker. It deliberately contains no storage
// credentials.
package mirrorapi

type Request struct {
	Package string `json:"package"`
	Version string `json:"version"`
	// DryRun asks what would change, without downloading or writing anything.
	DryRun bool `json:"dry_run,omitempty"`
}

type Response struct {
	InstanceID string `json:"instance_id,omitempty"`
	// Changed is true if the index changed, or, for a dry run, would change.
	// False means the version was already mirrored.
	Changed bool `json:"changed,omitempty"`
}

type GCSRequest struct {
	Bucket     string `json:"bucket"`
	Name       string `json:"name"`
	Generation string `json:"generation,omitempty"`
	// ExpectSHA256 and ExpectSize, if set, are checked against the downloaded
	// content, for example the values pinned in a DEPS file.
	ExpectSHA256 string `json:"expect_sha256,omitempty"`
	ExpectSize   int64  `json:"expect_size,omitempty"`
	// DryRun asks what would change, without downloading or writing anything.
	DryRun bool `json:"dry_run,omitempty"`
}

type GCSResponse struct {
	Generation string `json:"generation"`
	// Changed is true if the manifest changed, or, for a dry run, would
	// change. False means the object was already mirrored.
	Changed bool `json:"changed,omitempty"`
}
