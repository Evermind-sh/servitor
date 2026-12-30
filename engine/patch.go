// Patch releases. A patch carries only what changed: every file whose line in the new SHA256SUMS differs from the old
// one, every symlink of the new tree, and the new SHA256SUMS, SHA256SUMS.sig and VERSION.
//
// Applying one builds the new release in staging/ from the release it patches, then checks the result exactly as hard as
// a full install, harder in one way: the tree signature is required, because it is the only thing that proves the files
// the patch did not carry are the right ones.
//
//  1. The base (`fromVersion`) must be installed and its own tree must verify.
//  2. Its regular files are hardlinked into staging (Unpack unlinks before it writes, so the base is never touched).
//  3. The patch is unpacked over it, with the same path, link and mode rules as a full release.
//  4. Every regular file the new SHA256SUMS does not list is removed.
//  5. The tree must verify against the trust list.

package engine

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// applyPatch builds the patched release in staging (already empty) from the base release and the patch archive.
func (u *Updater) applyPatch(step Step, artifact, staging string, keys []TrustedKey) error {
	c := u.c
	if step.FromVersion == nil {
		return fmt.Errorf("patch: %s names no release to patch: %w", step.ID, ErrBadFeed)
	}
	from := *step.FromVersion
	base := c.VersionDir(from)
	if !fileExists(base) {
		return fmt.Errorf("patch: v%s is not installed: %w", from, ErrPatchBase)
	}
	if len(keys) == 0 && !c.AllowUnsigned {
		return ErrNoTrustList
	}
	if status, _ := VerifyTree(base, keys); status != TreeVerified && len(keys) > 0 {
		return fmt.Errorf("patch: v%s is %s: %w", from, status, ErrPatchBase)
	}
	if err := linkTree(base, staging); err != nil {
		return fmt.Errorf("patch: %w", err)
	}
	if err := Unpack(artifact, staging, c.limits()); err != nil {
		return err
	}
	if err := dropUnlisted(staging); err != nil {
		return fmt.Errorf("patch: %w", err)
	}
	if len(keys) == 0 {
		return nil // the unsigned harness: nothing to verify against, recorded as unsigned by the caller
	}
	if status, _ := VerifyTree(staging, keys); status != TreeVerified {
		return fmt.Errorf("patch: the patched release is %s: %w", status, ErrTreeChanged)
	}
	return nil
}

// linkTree recreates base's directories under dest and hardlinks its regular files there, falling back to a copy where
// a link is refused (a filesystem without hardlinks). Symlinks are skipped: the patch carries every one the new tree has.
func linkTree(base, dest string) error {
	return filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(base, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dest, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o755)
		case d.Type()&fs.ModeSymlink != 0:
			return nil
		case !d.Type().IsRegular():
			return nil
		}
		if err := os.Link(path, target); err == nil {
			return nil
		}
		return copyFile(path, target)
	})
}

// copyFile is linkTree's fallback, keeping the executable bit as unpackFile does.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if info.Mode()&0o111 != 0 {
		mode = 0o755
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// dropUnlisted removes every regular file under dir that the new SHA256SUMS does not list, apart from SHA256SUMS and its
// signature: what is left is exactly the new release's set of files.
func dropUnlisted(dir string) error {
	raw, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS"))
	if err != nil {
		return fmt.Errorf("the patch carries no SHA256SUMS: %w", ErrTreeChanged)
	}
	listed := map[string]bool{"SHA256SUMS": true, "SHA256SUMS.sig": true}
	for _, line := range strings.Split(string(raw), "\n") {
		if _, rel, ok := SplitSumLine(strings.TrimRight(line, "\r")); ok {
			listed[filepath.Clean(rel)] = true
		}
	}
	var drop []string
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if !listed[rel] {
			drop = append(drop, path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, p := range drop {
		if err := os.Remove(p); err != nil {
			return err
		}
	}
	return nil
}
