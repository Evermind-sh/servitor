package engine

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Limits one extraction uses when the Config leaves them zero.
const (
	DefaultMaxUnpackBytes   = 8 << 30
	DefaultMaxUnpackEntries = 200000
)

// Limits bound one extraction.
type Limits struct {
	Bytes   int64
	Entries int
}

func (c Config) limits() Limits {
	l := Limits{Bytes: c.MaxUnpackBytes, Entries: c.MaxUnpackEntries}
	if l.Bytes <= 0 {
		l.Bytes = DefaultMaxUnpackBytes
	}
	if l.Entries <= 0 {
		l.Entries = DefaultMaxUnpackEntries
	}
	return l
}

// entry is one archive member, whichever format it came from.
type entry struct {
	name    string
	dir     bool
	symlink bool
	regular bool
	exec    bool
	size    int64
	open    func() (io.ReadCloser, error)
}

// Unpack extracts a zip or a gzip-compressed tar into dest. Entry names are checked before use: a `..`, an absolute
// path, or a path through a symlink an earlier entry made would otherwise write outside the release. Symlinks are
// recreated, and may point anywhere inside dest's parent (the install root) but never above it or to an absolute path.
// Only directories, regular files and symlinks are accepted. The executable bit is the only mode kept.
func Unpack(archive, dest string, limits Limits) error {
	f, err := os.Open(archive)
	if err != nil {
		return fmt.Errorf("unpack: %w", err)
	}
	defer f.Close()
	magic := make([]byte, 4)
	if _, err := io.ReadFull(f, magic); err != nil {
		return fmt.Errorf("unpack: %s is not an archive: %w", archive, err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("unpack: %w", err)
	}
	u := unpacker{limits: limits}
	if u.root, err = filepath.Abs(dest); err != nil {
		return fmt.Errorf("unpack: %w", err)
	}
	switch {
	case magic[0] == 'P' && magic[1] == 'K':
		return u.zip(archive)
	case magic[0] == 0x1f && magic[1] == 0x8b:
		return u.tarGz(f)
	}
	return fmt.Errorf("unpack: %s is neither a zip nor a .tar.gz", archive)
}

type unpacker struct {
	root    string
	limits  Limits
	written int64
	entries int
}

func (u *unpacker) zip(archive string) error {
	r, err := zip.OpenReader(archive)
	if err != nil {
		return fmt.Errorf("unpack: %w", err)
	}
	defer r.Close()
	for _, f := range r.File {
		mode := f.Mode()
		e := entry{
			name:    f.Name,
			dir:     f.FileInfo().IsDir(),
			symlink: mode&os.ModeSymlink != 0,
			exec:    mode&0o111 != 0,
			size:    int64(f.UncompressedSize64),
			open:    f.Open,
		}
		e.regular = !e.dir && !e.symlink && mode.Type() == 0
		if err := u.put(e); err != nil {
			return err
		}
	}
	return nil
}

func (u *unpacker) tarGz(r io.Reader) error {
	gz, err := gzip.NewReader(bufio.NewReader(r))
	if err != nil {
		return fmt.Errorf("unpack: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("unpack: %w", err)
		}
		e := entry{name: h.Name, size: h.Size, exec: h.Mode&0o111 != 0}
		switch h.Typeflag {
		case tar.TypeDir:
			e.dir = true
		case tar.TypeReg, tar.TypeRegA:
			e.regular = true
			e.open = func() (io.ReadCloser, error) { return io.NopCloser(tr), nil }
		case tar.TypeSymlink:
			e.symlink = true
			link := h.Linkname
			e.open = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(link)), nil }
		case tar.TypeXGlobalHeader:
			continue
		default:
			return fmt.Errorf("unpack: %s is not a file, directory or symlink", h.Name)
		}
		if err := u.put(e); err != nil {
			return err
		}
	}
}

func (u *unpacker) put(e entry) error {
	u.entries++
	if u.entries > u.limits.Entries {
		return fmt.Errorf("unpack: more than %d entries: %w", u.limits.Entries, ErrTooLarge)
	}
	name := strings.TrimPrefix(e.name, "./")
	if name == "" || name == "." {
		return nil
	}
	target, err := filepath.Abs(filepath.Join(u.root, name))
	if err != nil {
		return fmt.Errorf("unpack: %s: %w", e.name, err)
	}
	if target != u.root && !strings.HasPrefix(target, u.root+string(os.PathSeparator)) {
		return fmt.Errorf("unpack: %s escapes the release", e.name)
	}
	// The name check is lexical, so it cannot see a link an earlier entry made: `a -> ..` then `a/x` would write
	// through the link. Nothing a release needs is written through a link.
	if err := noLinkOnPath(u.root, target); err != nil {
		return fmt.Errorf("unpack: %s: %w", e.name, err)
	}
	switch {
	case e.dir:
		if err := os.MkdirAll(target, 0o755); err != nil {
			return fmt.Errorf("unpack: %s: %w", e.name, err)
		}
		return nil
	case e.symlink:
		return unpackSymlink(e, target, filepath.Dir(u.root))
	case e.regular:
		if u.written+e.size > u.limits.Bytes {
			return fmt.Errorf("unpack: more than %d bytes: %w", u.limits.Bytes, ErrTooLarge)
		}
		n, err := unpackFile(e, target, u.limits.Bytes-u.written)
		u.written += n
		return err
	}
	return fmt.Errorf("unpack: %s is not a file, directory or symlink", e.name)
}

// noLinkOnPath refuses a target when any existing component from root down to and including the target is a symlink.
func noLinkOnPath(root, target string) error {
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == "." {
		return nil
	}
	path := root
	for _, part := range strings.Split(rel, string(os.PathSeparator)) {
		path = filepath.Join(path, part)
		info, err := os.Lstat(path)
		if err != nil {
			return nil
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("it would be written through the symlink %s", path)
		}
	}
	return nil
}

// unpackSymlink recreates a symlink entry, bounded to the install root.
func unpackSymlink(e entry, target, installRoot string) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return fmt.Errorf("unpack: %s: %w", e.name, err)
	}
	src, err := e.open()
	if err != nil {
		return fmt.Errorf("unpack: %s: %w", e.name, err)
	}
	defer src.Close()
	raw, err := io.ReadAll(io.LimitReader(src, 4096))
	if err != nil {
		return fmt.Errorf("unpack: %s: %w", e.name, err)
	}
	link := strings.TrimSpace(string(raw))
	if link == "" {
		return fmt.Errorf("unpack: %s is an empty symlink", e.name)
	}
	if filepath.IsAbs(link) {
		return fmt.Errorf("unpack: symlink %s is absolute (%s)", e.name, link)
	}
	resolved := filepath.Clean(filepath.Join(filepath.Dir(target), link))
	if resolved != installRoot && !strings.HasPrefix(resolved, installRoot+string(os.PathSeparator)) {
		return fmt.Errorf("unpack: symlink %s points outside the install (%s)", e.name, link)
	}
	os.Remove(target)
	if err := os.Symlink(link, target); err != nil {
		return fmt.Errorf("unpack: %s: %w", e.name, err)
	}
	return nil
}

// unpackFile writes one regular file, at most `budget` bytes, and returns how many it wrote.
func unpackFile(e entry, target string, budget int64) (n int64, err error) {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return 0, fmt.Errorf("unpack: %s: %w", e.name, err)
	}
	src, err := e.open()
	if err != nil {
		return 0, fmt.Errorf("unpack: %s: %w", e.name, err)
	}
	defer src.Close()
	mode := os.FileMode(0o644)
	if e.exec {
		mode = 0o755
	}
	// Unlink before writing: a patch builds its tree from hardlinks of the release it patches, and truncating a linked
	// file in place would rewrite that release too.
	if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
		return 0, fmt.Errorf("unpack: %s: %w", e.name, err)
	}
	dst, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return 0, fmt.Errorf("unpack: %s: %w", e.name, err)
	}
	defer func() {
		dst.Close()
		if err != nil {
			os.Remove(target)
		}
	}()
	n, err = io.Copy(dst, io.LimitReader(src, budget+1))
	if err != nil {
		return n, fmt.Errorf("unpack: %s: %w", e.name, err)
	}
	if n > budget {
		return n, fmt.Errorf("unpack: %s is larger than declared: %w", e.name, ErrTooLarge)
	}
	return n, dst.Close()
}
