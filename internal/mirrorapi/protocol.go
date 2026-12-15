// Package mirrorapi defines the private protocol between cipd-meta-service and
// a mirror worker. It deliberately contains no storage credentials.
package mirrorapi

type Request struct {
	Package string `json:"package"`
	Version string `json:"version"`
}

type Response struct {
	InstanceID string `json:"instance_id,omitempty"`
}

type GCSRequest struct {
	Bucket     string `json:"bucket"`
	Name       string `json:"name"`
	Generation string `json:"generation,omitempty"`
}

type GCSResponse struct {
	Generation string `json:"generation"`
}
