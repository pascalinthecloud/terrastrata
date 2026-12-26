package modules

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/pascalinthecloud/terrastrata/internal/iox"
)

// tarEntry is one file or directory to place in a test archive.
type tarEntry struct {
	name     string
	body     string
	typeflag byte
	linkname string
}

func makeTarGz(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for _, e := range entries {
		flag := e.typeflag
		if flag == 0 {
			flag = tar.TypeReg
		}
		hdr := &tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.body)), Typeflag: flag, Linkname: e.linkname}
		switch flag {
		case tar.TypeSymlink, tar.TypeLink:
			hdr.Size = 0
		case tar.TypeDir:
			hdr.Size = 0
			hdr.Mode = 0o755
		case tar.TypeXGlobalHeader:
			// archive/tar accepts nothing but PAXRecords on a global header.
			hdr = &tar.Header{
				Typeflag:   tar.TypeXGlobalHeader,
				Name:       e.name,
				PAXRecords: map[string]string{"comment": e.body},
				Format:     tar.FormatPAX,
			}
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("WriteHeader(%q): %v", e.name, err)
		}
		if flag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatalf("Write(%q): %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tw.Close: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gw.Close: %v", err)
	}
	return buf.Bytes()
}

// readTarGz returns a name -> body map of a gzipped tar's regular files, plus
// the names of every entry in order.
func readTarGz(t *testing.T, data []byte) (map[string]string, []string) {
	t.Helper()
	files, names, _ := readTarGzLinks(t, data)
	return files, names
}

// readTarGzLinks additionally returns a name -> target map of the link entries,
// so tests can assert how a symlink or hard link survived the repack.
func readTarGzLinks(t *testing.T, data []byte) (map[string]string, []string, map[string]string) {
	t.Helper()
	gr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer func() { _ = gr.Close() }()

	files := map[string]string{}
	links := map[string]string{}
	var names []string
	tr := tar.NewReader(gr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar.Next: %v", err)
		}
		names = append(names, hdr.Name)
		if hdr.Typeflag == tar.TypeSymlink || hdr.Typeflag == tar.TypeLink {
			links[hdr.Name] = hdr.Linkname
		}
		if hdr.Typeflag == tar.TypeReg {
			body, err := io.ReadAll(tr)
			if err != nil {
				t.Fatalf("read %q: %v", hdr.Name, err)
			}
			files[hdr.Name] = string(body)
		}
	}
	return files, names, links
}

// This is the shape GitHub's codeload actually returns: a PAX global header
// followed by everything nested under one "REPO-REF/" directory.
func TestRepackStripRoot(t *testing.T) {
	in := makeTarGz(t, []tarEntry{
		{name: "pax_global_header", body: "52 comment=abc\n", typeflag: tar.TypeXGlobalHeader},
		{name: "repo-abc123/", typeflag: tar.TypeDir},
		{name: "repo-abc123/main.tf", body: "resource \"null_resource\" \"a\" {}\n"},
		{name: "repo-abc123/modules/", typeflag: tar.TypeDir},
		{name: "repo-abc123/modules/vpc/main.tf", body: "# vpc\n"},
	})

	var out bytes.Buffer
	if err := repackStripRoot(&out, bytes.NewReader(in), maxUnpackedBytes); err != nil {
		t.Fatalf("repackStripRoot: %v", err)
	}

	files, names := readTarGz(t, out.Bytes())
	for _, name := range names {
		if strings.HasPrefix(name, "repo-abc123") {
			t.Errorf("entry %q still carries the wrapper directory", name)
		}
		if name == "pax_global_header" {
			t.Error("pax_global_header leaked into the repacked archive")
		}
	}
	if got, want := files["main.tf"], "resource \"null_resource\" \"a\" {}\n"; got != want {
		t.Errorf("main.tf = %q, want %q", got, want)
	}
	if got, want := files["modules/vpc/main.tf"], "# vpc\n"; got != want {
		t.Errorf("modules/vpc/main.tf = %q, want %q", got, want)
	}
}

func TestRepackStripRootRejectsBadArchives(t *testing.T) {
	cases := []struct {
		name    string
		entries []tarEntry
		want    string
	}{
		{
			name: "two top-level entries",
			entries: []tarEntry{
				{name: "a/main.tf", body: "x"},
				{name: "b/main.tf", body: "y"},
			},
			want: "more than one top-level entry",
		},
		{
			name:    "traversal escapes the root",
			entries: []tarEntry{{name: "../evil.tf", body: "x"}},
			want:    "escapes the root",
		},
		{
			name:    "absolute path",
			entries: []tarEntry{{name: "/etc/passwd", body: "x"}},
			want:    "escapes the root",
		},
		{
			name:    "empty archive",
			entries: nil,
			want:    "empty",
		},
		{
			name: "symlink escaping the root",
			entries: []tarEntry{
				{name: "repo-abc/main.tf", body: "x"},
				{name: "repo-abc/leak.tf", typeflag: tar.TypeSymlink, linkname: "../../../../etc/passwd"},
			},
			want: "escapes the root",
		},
		{
			name: "symlink to an absolute path",
			entries: []tarEntry{
				{name: "repo-abc/main.tf", body: "x"},
				{name: "repo-abc/leak.tf", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"},
			},
			want: "absolute path",
		},
		{
			name: "symlink escaping from a subdirectory",
			entries: []tarEntry{
				{name: "repo-abc/modules/vpc/main.tf", body: "x"},
				{name: "repo-abc/modules/vpc/leak.tf", typeflag: tar.TypeSymlink, linkname: "../../../../../secrets"},
			},
			want: "escapes the root",
		},
		{
			name: "hard link outside the archive root",
			entries: []tarEntry{
				{name: "repo-abc/main.tf", body: "x"},
				{name: "repo-abc/leak.tf", typeflag: tar.TypeLink, linkname: "other-repo/secret.tf"},
			},
			want: "outside the archive root",
		},
		{
			// Lexically "y" is "secret" at the root; on disk "d/l" is the root and
			// "d/l/.." the directory above it.
			name: "entry beneath a symlink",
			entries: []tarEntry{
				{name: "repo-abc/d/l", typeflag: tar.TypeSymlink, linkname: ".."},
				{name: "repo-abc/d/l/evil.tf", body: "x"},
			},
			want: "beneath the symlink",
		},
		{
			name: "symlink replacing a directory with contents",
			entries: []tarEntry{
				{name: "repo-abc/d/main.tf", body: "x"},
				{name: "repo-abc/d", typeflag: tar.TypeSymlink, linkname: "e"},
			},
			want: "replaces a directory",
		},
		{
			// As "h" the link's target would resolve from the top level, and lead
			// out of the tree.
			name: "hard link to a symlink",
			entries: []tarEntry{
				{name: "repo-abc/a/b/l", typeflag: tar.TypeSymlink, linkname: "../../x"},
				{name: "repo-abc/h", typeflag: tar.TypeLink, linkname: "repo-abc/a/b/l"},
			},
			want: "hard link targets the symlink",
		},
		{
			name: "hard link to a later symlink",
			entries: []tarEntry{
				{name: "repo-abc/h", typeflag: tar.TypeLink, linkname: "repo-abc/a/b/l"},
				{name: "repo-abc/a/b/l", typeflag: tar.TypeSymlink, linkname: "../../x"},
			},
			want: "hard link targets the symlink",
		},
		{
			// "d/l" is "a/b", so this is the first case by a detour.
			name: "hard link through a symlink",
			entries: []tarEntry{
				{name: "repo-abc/a/b/l", typeflag: tar.TypeSymlink, linkname: "../../x"},
				{name: "repo-abc/d/l", typeflag: tar.TypeSymlink, linkname: "../a/b"},
				{name: "repo-abc/h", typeflag: tar.TypeLink, linkname: "repo-abc/d/l/l"},
			},
			want: "beneath the symlink",
		},
		{
			name:    "device node",
			entries: []tarEntry{{name: "repo-abc/null", typeflag: tar.TypeChar}},
			want:    "unsupported type",
		},
		{
			name:    "fifo",
			entries: []tarEntry{{name: "repo-abc/pipe", typeflag: tar.TypeFifo}},
			want:    "unsupported type",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := repackStripRoot(io.Discard, bytes.NewReader(makeTarGz(t, tc.entries)), maxUnpackedBytes)
			if err == nil {
				t.Fatalf("repackStripRoot = nil error, want %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want it to contain %q", err, tc.want)
			}
		})
	}
}

// Links that stay inside the tree are legitimate — git tracks symlinks — so they
// survive, with a hard link's root-relative target stripped the same way names
// are. Dropping them would corrupt the module; leaving a hard link's target
// prefixed would point it at a path the repacked archive no longer contains.
func TestRepackStripRootKeepsInTreeLinks(t *testing.T) {
	in := makeTarGz(t, []tarEntry{
		{name: "repo-abc123/main.tf", body: "# root\n"},
		{name: "repo-abc123/modules/", typeflag: tar.TypeDir},
		{name: "repo-abc123/modules/link.tf", typeflag: tar.TypeSymlink, linkname: "../main.tf"},
		{name: "repo-abc123/hard.tf", typeflag: tar.TypeLink, linkname: "repo-abc123/main.tf"},
	})

	var out bytes.Buffer
	if err := repackStripRoot(&out, bytes.NewReader(in), maxUnpackedBytes); err != nil {
		t.Fatalf("repackStripRoot: %v", err)
	}

	_, _, links := readTarGzLinks(t, out.Bytes())
	if got, want := links["modules/link.tf"], "../main.tf"; got != want {
		t.Errorf("symlink target = %q, want %q (kept verbatim)", got, want)
	}
	if got, want := links["hard.tf"], "main.tf"; got != want {
		t.Errorf("hard link target = %q, want %q (wrapper stripped)", got, want)
	}
}

// Two links that each resolve inside the tree when read as strings, but walk out
// of it when followed: "d/l" is the root, so "d/l/../secret" is a sibling of it.
// The target is rewritten to what was actually checked.
func TestRepackStripRootFlattensSymlinkChains(t *testing.T) {
	in := makeTarGz(t, []tarEntry{
		{name: "repo-abc/main.tf", body: "x"},
		{name: "repo-abc/d/l", typeflag: tar.TypeSymlink, linkname: ".."},
		{name: "repo-abc/y", typeflag: tar.TypeSymlink, linkname: "d/l/../secret"},
	})
	var out bytes.Buffer
	if err := repackStripRoot(&out, bytes.NewReader(in), maxUnpackedBytes); err != nil {
		t.Fatalf("repackStripRoot: %v", err)
	}
	_, _, links := readTarGzLinks(t, out.Bytes())
	if got := links["y"]; got != "d/secret" {
		t.Errorf("target of y = %q, want %q", got, "d/secret")
	}
}

func TestRepackStripRootCapsTheUnpackedSize(t *testing.T) {
	in := makeTarGz(t, []tarEntry{{name: "repo-abc/zeros", body: strings.Repeat("\x00", 4<<20)}})
	if len(in) > 64<<10 {
		t.Fatalf("test archive is %d bytes compressed, too large to make the point", len(in))
	}
	err := repackStripRoot(io.Discard, bytes.NewReader(in), 1<<20)
	if !errors.Is(err, iox.ErrTooLarge) {
		t.Errorf("err = %v, want ErrTooLarge", err)
	}
}

func TestRepackStripRootDropsSpecialModeBits(t *testing.T) {
	var in bytes.Buffer
	gw := gzip.NewWriter(&in)
	tw := tar.NewWriter(gw)
	_ = tw.WriteHeader(&tar.Header{Name: "repo-abc/run.sh", Mode: 0o4755, Typeflag: tar.TypeReg})
	_ = tw.Close()
	_ = gw.Close()

	var out bytes.Buffer
	if err := repackStripRoot(&out, &in, maxUnpackedBytes); err != nil {
		t.Fatal(err)
	}
	gr, err := gzip.NewReader(&out)
	if err != nil {
		t.Fatal(err)
	}
	hdr, err := tar.NewReader(gr).Next()
	if err != nil {
		t.Fatal(err)
	}
	if hdr.Mode != 0o755 {
		t.Errorf("mode = %o, want 755", hdr.Mode)
	}
}

func TestRepackStripRootRejectsNonGzip(t *testing.T) {
	if err := repackStripRoot(io.Discard, strings.NewReader("not a gzip stream"), maxUnpackedBytes); err == nil {
		t.Error("expected an error for a non-gzip body, got nil")
	}
}

// The module protocol publishes no checksums, which leaves the gzip trailer as
// the only thing that can tell a damaged archive from a good one.
func TestRepackStripRootChecksTheGzipTrailer(t *testing.T) {
	good := makeTarGz(t, []tarEntry{{name: "repo-abc/main.tf", body: "ok"}})

	flipped := bytes.Clone(good)
	flipped[len(flipped)-8] ^= 0xff // first byte of the CRC-32
	if err := repackStripRoot(io.Discard, bytes.NewReader(flipped), 1<<20); !errors.Is(err, gzip.ErrChecksum) {
		t.Errorf("wrong checksum: err = %v, want %v", err, gzip.ErrChecksum)
	}
	if err := repackStripRoot(io.Discard, bytes.NewReader(good[:len(good)-4]), 1<<20); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("cut-off trailer: err = %v, want %v", err, io.ErrUnexpectedEOF)
	}

	src := bytes.NewReader(append(bytes.Clone(good), strings.Repeat("junk", 5000)...))
	if err := repackStripRoot(io.Discard, src, 1<<20); err != nil {
		t.Errorf("junk after the stream: %v", err)
	}
	if src.Len() != 0 {
		t.Errorf("%d bytes left unread, so the download would count as abandoned", src.Len())
	}
}
