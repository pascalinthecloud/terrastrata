package modules

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/pascalinthecloud/terrastrata/internal/iox"
)

// maxEntries caps the number of files in a repacked archive. It bounds the
// bookkeeping below, and what a tiny archive of empty files can do to a client's
// inode table.
const maxEntries = 100_000

// errEscapes reports an archive entry that would leave the extraction root.
var errEscapes = errors.New("escapes the root")

// repackStripRoot copies a gzipped tar from r to w, removing the single
// top-level directory every entry sits under.
//
// GitHub's codeload tarballs wrap the repository in a "REPO-REF/" directory that
// a git clone does not have. The go-getter "//*" subdir glob exists for exactly
// this, but Terraform's module installer does not expand it for registry
// modules — it records the literal path ".terraform/modules/<name>/*" and then
// fails with "Unreadable module subdirectory". Stripping the wrapper here means
// the archive terrastrata serves looks like a clone, so no glob is needed and
// any subdir the source asked for stays a plain relative path.
//
// Deriving the wrapper name from REPO and REF would be simpler but wrong:
// GitHub strips a leading "v" from tag refs, so "?ref=v1.2.3" yields
// "repo-1.2.3". Reading the actual entry names is robust for tags and commit
// SHAs alike.
//
// maxUnpacked bounds the decompressed size.
func repackStripRoot(w io.Writer, r io.Reader, maxUnpacked int64) error {
	gr, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("modules: read gzip: %w", err)
	}
	defer func() { _ = gr.Close() }()

	gw := gzip.NewWriter(w)
	tw := tar.NewWriter(gw)
	unpacked := iox.NewCapReader(gr, maxUnpacked)
	tr := tar.NewReader(unpacked)

	var (
		root    string
		entries int
		tree    = newLinkTree()
	)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("modules: read tar: %w", err)
		}
		if entries++; entries > maxEntries {
			return fmt.Errorf("modules: archive has more than %d entries", maxEntries)
		}

		// PAX extended-header records are tar metadata, not files. GitHub
		// tarballs start with a "pax_global_header" entry; archive/tar already
		// applies these to the following header, so they are dropped here rather
		// than mistaken for a second top-level entry.
		if hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeXHeader {
			continue
		}

		name := path.Clean(strings.TrimPrefix(hdr.Name, "./"))
		if name == "." {
			continue
		}
		// Refuse anything that would escape the extraction root. Terraform
		// unpacks what we serve, so a malicious archive must not pass through
		// us unexamined.
		if path.IsAbs(name) || escapes(name) {
			return fmt.Errorf("modules: archive entry %q %w", hdr.Name, errEscapes)
		}

		first, rest, _ := strings.Cut(name, "/")
		if root == "" {
			root = first
		}
		if first != root {
			return fmt.Errorf("modules: archive has more than one top-level entry (%q and %q)", root, first)
		}
		if rest == "" {
			// The wrapper directory itself disappears.
			continue
		}

		switch hdr.Typeflag {
		case tar.TypeReg, tar.TypeDir:
		case tar.TypeSymlink, tar.TypeLink:
			// Link entries carry a second path — the target — which must be
			// checked too. Terraform extracts what we serve, and the module
			// protocol publishes no checksum, so a link pointing out of the tree
			// is the one way a malicious module could reach files outside its own
			// directory on the client.
			if err := stripLinkTarget(hdr, root, rest); err != nil {
				return err
			}
		default:
			// Devices and FIFOs: git cannot produce them, a module has no use for
			// them.
			return fmt.Errorf("modules: archive entry %q has unsupported type %q", hdr.Name, hdr.Typeflag)
		}
		if err := tree.add(rest, hdr.Typeflag == tar.TypeSymlink); err != nil {
			return err
		}

		if hdr.Typeflag == tar.TypeLink {
			if err := tree.addHardLink(hdr.Linkname); err != nil {
				return err
			}
		}

		hdr.Name = rest
		hdr.Mode &= 0o777 // no setuid, setgid or sticky bits
		if err := tw.WriteHeader(hdr); err != nil {
			return fmt.Errorf("modules: write tar header: %w", err)
		}
		if hdr.Typeflag == tar.TypeReg {
			if _, err := io.Copy(tw, tr); err != nil { //nolint:gosec // G110: tr reads through a CapReader
				return fmt.Errorf("modules: write tar entry: %w", err)
			}
		}
	}

	if root == "" {
		return errors.New("modules: archive is empty")
	}

	// The tar trailer ends the loop above before the gzip trailer has been read.
	// Its checksum is the only corruption check these bytes come with, so read on
	// to it. Like gunzip, put up with junk behind the stream (ErrHeader).
	if _, err := io.Copy(io.Discard, unpacked); err != nil && !errors.Is(err, gzip.ErrHeader) {
		return fmt.Errorf("modules: read gzip: %w", err)
	}
	// Then finish the download, which only counts as complete at its EOF.
	if _, err := io.Copy(io.Discard, r); err != nil {
		return fmt.Errorf("modules: read archive: %w", err)
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("modules: close tar: %w", err)
	}
	if err := gw.Close(); err != nil {
		return fmt.Errorf("modules: close gzip: %w", err)
	}
	return nil
}

// linkTree rejects archives in which a symlink stands in for a directory.
//
// Every other check here is lexical, comparing paths as strings. That is only
// sound while a path means what it says: once "d" is a symlink, "d/../x" is no
// longer "x", and a chain of links that each look harmless walks out of the tree.
// So no entry may sit beneath a symlink. Nor may a hard link lead to one: it would
// be the same symlink in another place, where its relative target means something
// else. git cannot produce either.
type linkTree struct {
	links map[string]struct{} // symlinks seen
	dirs  map[string]struct{} // every parent directory of an entry seen
	hard  map[string]struct{} // every hard link target seen
}

func newLinkTree() *linkTree {
	return &linkTree{links: map[string]struct{}{}, dirs: map[string]struct{}{}, hard: map[string]struct{}{}}
}

// add records an entry, whichever of link and contents comes first.
func (t *linkTree) add(name string, symlink bool) error {
	for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
		if _, ok := t.links[dir]; ok {
			return fmt.Errorf("modules: archive entry %q is beneath the symlink %q", name, dir)
		}
		if _, ok := t.dirs[dir]; ok {
			break // so are its parents
		}
		if len(t.dirs) >= maxEntries {
			return fmt.Errorf("modules: archive has more than %d directories", maxEntries)
		}
		t.dirs[dir] = struct{}{}
	}
	if symlink {
		if _, ok := t.dirs[name]; ok {
			return fmt.Errorf("modules: archive symlink %q replaces a directory", name)
		}
		if _, ok := t.hard[name]; ok {
			return fmt.Errorf("modules: archive hard link targets the symlink %q", name)
		}
		t.links[name] = struct{}{}
	}
	return nil
}

// addHardLink records the target of a hard link. It counts as an entry itself, so
// that it cannot reach a symlink by way of another one either.
func (t *linkTree) addHardLink(target string) error {
	if _, ok := t.links[target]; ok {
		return fmt.Errorf("modules: archive hard link targets the symlink %q", target)
	}
	t.hard[target] = struct{}{}
	return t.add(target, false)
}

// stripLinkTarget validates (and for hard links rewrites) a link entry's
// target. name is the entry's path with the wrapper directory already removed.
//
//   - A symlink target is relative to the link's own directory, and is kept as
//     long as it resolves inside the tree. It is written out cleaned, so that a
//     target such as "d/link/../x" resolves the way it was checked.
//   - A hard link target is relative to the archive root, so it still carries
//     the wrapper prefix every name was just stripped of, and must be stripped
//     the same way or it would point at a path this archive no longer contains.
//
// Anything resolving outside the tree — or an absolute target — fails the whole
// repack rather than being silently dropped: a module that ships one is not an
// archive we want to re-serve as our own.
func stripLinkTarget(hdr *tar.Header, root, name string) error {
	switch hdr.Typeflag {
	case tar.TypeSymlink:
		target := hdr.Linkname
		if path.IsAbs(target) {
			return fmt.Errorf("modules: archive symlink %q targets an absolute path %q", hdr.Name, target)
		}
		//nolint:gosec // G305: this *is* the traversal check — the joined path is
		// only tested for escape, never opened or written.
		if escapes(path.Join(path.Dir(name), target)) {
			return fmt.Errorf("modules: archive symlink %q %w (target %q)", hdr.Name, errEscapes, target)
		}
		hdr.Linkname = path.Clean(target)
	case tar.TypeLink:
		target := path.Clean(strings.TrimPrefix(hdr.Linkname, "./"))
		if path.IsAbs(target) || escapes(target) {
			return fmt.Errorf("modules: archive hard link %q %w (target %q)", hdr.Name, errEscapes, hdr.Linkname)
		}
		first, rest, _ := strings.Cut(target, "/")
		if first != root || rest == "" {
			return fmt.Errorf("modules: archive hard link %q targets %q outside the archive root", hdr.Name, hdr.Linkname)
		}
		hdr.Linkname = rest
	}
	return nil
}

// escapes reports whether a cleaned, root-relative path leaves the tree.
func escapes(p string) bool {
	return p == ".." || strings.HasPrefix(p, "../")
}
