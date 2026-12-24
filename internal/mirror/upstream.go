package mirror

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"time"

	"github.com/pascalinthecloud/terrastrata/internal/fetch"
)

// Upstream talks to a Terraform *provider registry* (registry.terraform.io) using
// the registry protocol. terrastrata translates these responses into the network
// *mirror* protocol it serves to clients.
type Upstream struct{ client *fetch.Client }

// Operation labels on upstream request metrics.
const (
	opVersions = "provider_versions"
	opDownload = "provider_download"
	opArchive  = "provider_archive"
)

// VersionMeta is one entry from the registry "list versions" response.
type VersionMeta struct {
	Version   string         `json:"version"`
	Platforms []PlatformMeta `json:"platforms"`
}

// PlatformMeta is an os/arch pair a provider version is published for.
type PlatformMeta struct {
	OS   string `json:"os"`
	Arch string `json:"arch"`
}

// DownloadMeta is the registry "find a package" response for one os/arch.
type DownloadMeta struct {
	OS          string `json:"os"`
	Arch        string `json:"arch"`
	Filename    string `json:"filename"`
	DownloadURL string `json:"download_url"`
	Shasum      string `json:"shasum"`
}

// NewUpstream constructs an Upstream client. base must be an absolute URL with no
// trailing slash (config.FromEnv guarantees this). userAgent identifies
// terrastrata to the registry.
func NewUpstream(base, userAgent string, timeout time.Duration, opts ...fetch.Option) *Upstream {
	return &Upstream{client: fetch.New(base, userAgent, timeout, opts...)}
}

// Degraded reports whether the registry failed recently.
func (u *Upstream) Degraded() bool { return u.client.Degraded() }

// MarkDegraded records that the registry is not answering in useful time.
func (u *Upstream) MarkDegraded() { u.client.MarkDegraded() }

// ListVersions returns all published versions (with their platforms) for a
// provider via GET /v1/providers/:ns/:type/versions.
//
// A provider without versions is reported as an error. The registry answers 404
// for a provider that does not exist, so an empty list means a response that is
// not what it claims to be — a proxy's error page or a maintenance notice served
// with a 200 — and accepting it would overwrite the last known good index with
// one that breaks every terraform init.
func (u *Upstream) ListVersions(ctx context.Context, c Coordinates) ([]VersionMeta, error) {
	endpoint := fmt.Sprintf("%s/v1/providers/%s/%s/versions",
		u.client.Base(), url.PathEscape(c.Namespace), url.PathEscape(c.Type))

	var body struct {
		Versions []VersionMeta `json:"versions"`
	}
	if err := u.client.GetJSON(ctx, opVersions, endpoint, &body); err != nil {
		return nil, err
	}
	if len(body.Versions) == 0 {
		return nil, fmt.Errorf("upstream: %s lists no versions", endpoint)
	}
	return body.Versions, nil
}

// GetDownload resolves the package metadata (download URL + checksum) for one
// platform via GET /v1/providers/:ns/:type/:version/download/:os/:arch.
func (u *Upstream) GetDownload(ctx context.Context, c Coordinates, os, arch string) (DownloadMeta, error) {
	endpoint := fmt.Sprintf("%s/v1/providers/%s/%s/%s/download/%s/%s",
		u.client.Base(),
		url.PathEscape(c.Namespace), url.PathEscape(c.Type),
		url.PathEscape(c.Version), url.PathEscape(os), url.PathEscape(arch))

	var meta DownloadMeta
	if err := u.client.GetJSON(ctx, opDownload, endpoint, &meta); err != nil {
		return DownloadMeta{}, err
	}
	return meta, nil
}

// FetchZip streams a provider archive from an absolute download URL. The caller
// owns and must Close the returned reader.
func (u *Upstream) FetchZip(ctx context.Context, downloadURL string) (io.ReadCloser, error) {
	return u.client.GetArchive(ctx, opArchive, downloadURL)
}
