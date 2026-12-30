package engine

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type tarEntry struct {
	name, body, link string
	typ              byte
	mode             int64
}

func tarGzOf(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: e.mode, Linkname: e.link, Size: int64(len(e.body))}
		if h.Mode == 0 {
			h.Mode = 0o644
		}
		if e.typ != tar.TypeReg {
			h.Size = 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if e.typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func writeArchive(t *testing.T, body []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "a")
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

var roomy = Limits{Bytes: 1 << 20, Entries: 100}

func TestUnpackTarGz(t *testing.T) {
	root := t.TempDir()
	dest := filepath.Join(root, "v1.0.0")
	archive := writeArchive(t, tarGzOf(t, []tarEntry{
		{name: "./", typ: tar.TypeDir, mode: 0o755},
		{name: "./VERSION", body: "1.0.0\n", typ: tar.TypeReg},
		{name: "bin/run", body: "#!/bin/sh\n", typ: tar.TypeReg, mode: 0o4755},
		{name: "data", link: "../shared", typ: tar.TypeSymlink},
	}))
	if err := Unpack(archive, dest, roomy); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dest, "VERSION")); string(got) != "1.0.0\n" {
		t.Fatalf("VERSION = %q", got)
	}
	info, err := os.Stat(filepath.Join(dest, "bin", "run"))
	if err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("bin/run mode = %v, %v; want 0755 with setuid dropped", info.Mode(), err)
	}
	if link, err := os.Readlink(filepath.Join(dest, "data")); err != nil || link != "../shared" {
		t.Fatalf("data -> %q, %v", link, err)
	}
}

func TestUnpackRefusesEscapes(t *testing.T) {
	for name, entries := range map[string][]tarEntry{
		"dot-dot":         {{name: "../evil", body: "x", typ: tar.TypeReg}},
		"absolute link":   {{name: "l", link: "/etc", typ: tar.TypeSymlink}},
		"link above root": {{name: "l", link: "../../..", typ: tar.TypeSymlink}},
		"through a link":  {{name: "l", link: "..", typ: tar.TypeSymlink}, {name: "l/x", body: "x", typ: tar.TypeReg}},
		"hard link":       {{name: "h", link: "VERSION", typ: tar.TypeLink}},
		"device":          {{name: "d", typ: tar.TypeChar}},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			if err := Unpack(writeArchive(t, tarGzOf(t, entries)), filepath.Join(root, "v1"), roomy); err == nil {
				t.Fatal("unpacked")
			}
			if fileExists(filepath.Join(root, "evil")) {
				t.Fatal("wrote outside the release")
			}
		})
	}
	// The zip path has the same rules.
	root := t.TempDir()
	if err := Unpack(writeArchive(t, zipOf(t, map[string]string{"../evil": "x"}, nil)), filepath.Join(root, "v1"), roomy); err == nil {
		t.Fatal("a zip-slip entry unpacked")
	}
}

func TestUnpackBounds(t *testing.T) {
	big := tarGzOf(t, []tarEntry{{name: "a", body: strings.Repeat("x", 2000), typ: tar.TypeReg}})
	if err := Unpack(writeArchive(t, big), t.TempDir(), Limits{Bytes: 1000, Entries: 10}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("too many bytes = %v, want ErrTooLarge", err)
	}
	many := []tarEntry{}
	for i := 0; i < 5; i++ {
		many = append(many, tarEntry{name: strings.Repeat("d", i+1), typ: tar.TypeDir, mode: 0o755})
	}
	if err := Unpack(writeArchive(t, tarGzOf(t, many)), t.TempDir(), Limits{Bytes: 1000, Entries: 3}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("too many entries = %v, want ErrTooLarge", err)
	}
	zipBig := zipOf(t, map[string]string{"a": strings.Repeat("y", 5000)}, nil)
	if err := Unpack(writeArchive(t, zipBig), t.TempDir(), Limits{Bytes: 1000, Entries: 10}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("a large zip entry = %v, want ErrTooLarge", err)
	}
	if err := Unpack(writeArchive(t, []byte("not an archive")), t.TempDir(), roomy); err == nil {
		t.Fatal("garbage unpacked")
	}
}
