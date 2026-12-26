package mirror

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/pascalinthecloud/terrastrata/internal/fetch"
	"github.com/pascalinthecloud/terrastrata/internal/pathsafe"
)

// ErrNotFound indicates an upstream resource (provider or version) does not
// exist. Handlers map it to an HTTP 404.
var ErrNotFound = fetch.ErrNotFound

// maxPlatformConcurrency bounds parallel upstream calls when assembling an
// archives index, so a single client request can't fan out unboundedly.
const maxPlatformConcurrency = 8

// VersionsIndex is the network mirror protocol "list versions" response:
// {"versions": {"3.2.0": {}, ...}}.
type VersionsIndex struct {
	Versions map[string]struct{} `json:"versions"`
}

// ArchivesIndex is the network mirror protocol "list packages" response:
// {"archives": {"linux_amd64": {"url": "...", "hashes": ["zh:..."]}}}.
type ArchivesIndex struct {
	Archives map[string]Archive `json:"archives"`
}

// Archive is one platform entry in an ArchivesIndex. URL is relative to the
// version JSON document, per the protocol spec.
type Archive struct {
	URL    string   `json:"url"`
	Hashes []string `json:"hashes,omitempty"`
}

// BuildVersionsIndex converts the registry version list into the mirror versions
// index.
func BuildVersionsIndex(versions []VersionMeta) VersionsIndex {
	out := VersionsIndex{Versions: make(map[string]struct{}, len(versions))}
	for _, v := range versions {
		out.Versions[v.Version] = struct{}{}
	}
	return out
}

// PlatformsForVersion returns the platform list for a specific version from a
// registry version listing, or an error if the version is absent.
func PlatformsForVersion(versions []VersionMeta, version string) ([]PlatformMeta, error) {
	for _, v := range versions {
		if v.Version == version {
			return v.Platforms, nil
		}
	}
	return nil, ErrNotFound
}

// BuildArchivesIndex assembles the archives index for one version by resolving
// each platform's download metadata from upstream (concurrently, bounded). Each
// archive URL is rewritten to a terrastrata-hosted relative path so the zip is
// served and cached by us, and the registry shasum is surfaced as a "zh:" hash.
//
// A platform whose metadata could not be served anyway (a malformed platform or
// filename, which the archive endpoint refuses) is left out rather than failing
// the version for everyone else. Metadata without a filename is different: that is
// not a package but a broken answer served with a 200, and since the index is
// cached for good, leaving the platform out would lose it for good. For the same
// reason an index without any archive is an error.
func BuildArchivesIndex(ctx context.Context, u *Upstream, c Coordinates, platforms []PlatformMeta) (ArchivesIndex, error) {
	type result struct {
		platform string
		archive  Archive
	}

	var (
		mu       sync.Mutex
		results  []result
		firstErr error
		wg       sync.WaitGroup
		sem      = make(chan struct{}, maxPlatformConcurrency)
	)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	for _, p := range platforms {
		wg.Add(1)
		sem <- struct{}{}
		go func(p PlatformMeta) {
			defer wg.Done()
			defer func() { <-sem }()

			meta, err := u.GetDownload(ctx, c, p.OS, p.Arch)
			if err == nil && meta.Filename == "" {
				err = fmt.Errorf("upstream: package metadata for %s_%s has no filename", p.OS, p.Arch)
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
					cancel() // stop the remaining fetches
				}
				return
			}
			platform := p.OS + "_" + p.Arch
			if pathsafe.Platform("platform", platform) != nil || pathsafe.ZipFilename("filename", meta.Filename) != nil {
				return
			}
			results = append(results, result{
				platform: platform,
				archive: Archive{
					URL:    archiveURL(c.Version, platform, meta.Filename),
					Hashes: hashesFor(meta.Shasum),
				},
			})
		}(p)
	}
	wg.Wait()

	if firstErr != nil {
		return ArchivesIndex{}, firstErr
	}
	if len(results) == 0 {
		return ArchivesIndex{}, fmt.Errorf("upstream: no usable package for version %s", c.Version)
	}

	idx := ArchivesIndex{Archives: make(map[string]Archive, len(results))}
	for _, r := range results {
		idx.Archives[r.platform] = r.archive
	}
	return idx, nil
}

// archiveURL builds the relative URL for a provider zip, encoding os/arch in the
// path so the zip endpoint is stateless. Resolved by Terraform against the
// version JSON document's URL.
func archiveURL(version, platform, filename string) string {
	return fmt.Sprintf("%s/download/%s/%s", version, platform, filename)
}

// checkArchivesIndex reports whether body is an archives index terrastrata could
// have built for c: every URL must be the relative one that leads back to our own
// archive endpoint.
//
// The URL is what makes this more than a syntax check. Terraform follows an
// absolute one anywhere and checks the download against the hash printed next to
// it, so whoever can write an index into shared storage could otherwise point
// clients at an archive of their own, past every verification done here.
func checkArchivesIndex(c Coordinates, body []byte) error {
	var idx ArchivesIndex
	if err := json.Unmarshal(body, &idx); err != nil {
		return fmt.Errorf("mirror: decode archives index: %w", err)
	}
	if len(idx.Archives) == 0 {
		return fmt.Errorf("mirror: archives index lists no archives")
	}
	for platform, a := range idx.Archives {
		filename := a.URL[strings.LastIndex(a.URL, "/")+1:]
		if pathsafe.Platform("platform", platform) != nil ||
			pathsafe.ZipFilename("filename", filename) != nil ||
			a.URL != archiveURL(c.Version, platform, filename) {
			return fmt.Errorf("mirror: archives index has a foreign url %q for %q", a.URL, platform)
		}
	}
	return nil
}

// hashesFor renders a registry checksum as a "zh:" hash. Terraform compares these
// as strings and computes lowercase hex itself. A checksum that is not a SHA-256
// is dropped; the archive endpoint refuses such an archive.
func hashesFor(shasum string) []string {
	if !isSHA256Hex(shasum) {
		return nil
	}
	return []string{"zh:" + strings.ToLower(shasum)}
}

// Cache key helpers. These derive deterministic, slash-delimited keys from
// already-validated coordinates, mirroring the protocol's directory layout.

// VersionsCacheKey is the cache key for a provider's versions index.
func VersionsCacheKey(c Coordinates) string {
	return fmt.Sprintf("%s/%s/%s/index.json", c.Hostname, c.Namespace, c.Type)
}

// ArchivesCacheKey is the cache key for a version's archives index.
func ArchivesCacheKey(c Coordinates) string {
	return fmt.Sprintf("%s/%s/%s/%s.json", c.Hostname, c.Namespace, c.Type, c.Version)
}

// ZipCacheKey is the cache key for a provider archive (zip).
func ZipCacheKey(c Coordinates) string {
	return fmt.Sprintf("%s/%s/%s/%s/download/%s/%s",
		c.Hostname, c.Namespace, c.Type, c.Version, c.Platform, c.Filename)
}
