package engine

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// PublishOptions describe one full release to add to a static feed directory.
type PublishOptions struct {
	Key      string // signing key file (ReadSecret)
	Archive  string // a .zip or .tar.gz whose VERSION file says Version
	Version  string
	Product  string
	Platform string
	Channel  string
	Out      string // the feed directory: Out/v1/updates.json and Out/v1/<artifact>
	Limits   Limits
}

// Publish writes a static feed the engine reads with Config.Static (or a file:// base): it copies the archive to
// Out/v1/<version>-full.<ext>, then replaces Out/v1/updates.json with a feed whose one step is that release, signed.
// It refuses a version not newer than the feed's latest. Upload the artifact before updates.json.
func Publish(o PublishOptions) (Step, error) {
	if !ValidVersion(o.Version) {
		return Step{}, fmt.Errorf("publish: %q is not a version (MAJOR.MINOR.PATCH[-pre])", o.Version)
	}
	key, err := ReadSecret(o.Key)
	if err != nil {
		return Step{}, fmt.Errorf("publish: %w", err)
	}
	ext, err := archiveExt(o.Archive)
	if err != nil {
		return Step{}, fmt.Errorf("publish: %w", err)
	}
	if err := checkArchiveVersion(o.Archive, o.Version, o.Limits); err != nil {
		return Step{}, fmt.Errorf("publish: %w", err)
	}
	dir := filepath.Join(o.Out, "v1")
	feedPath := filepath.Join(dir, "updates.json")
	prev, err := readFeedFile(feedPath)
	if err != nil {
		return Step{}, fmt.Errorf("publish: %w", err)
	}
	for _, f := range [][3]string{{"product", prev.Product, o.Product}, {"platform", prev.Platform, o.Platform}, {"channel", prev.Channel, o.Channel}} {
		if f[1] != "" && f[1] != f[2] {
			return Step{}, fmt.Errorf("publish: %s is the feed for %s %q, not %q", o.Out, f[0], f[1], f[2])
		}
	}
	if prev.Latest != "" && ValidVersion(prev.Latest) && CompareVersions(o.Version, prev.Latest) <= 0 {
		return Step{}, fmt.Errorf("publish: %s is not newer than the published %s", o.Version, prev.Latest)
	}
	sum, err := digest(o.Archive)
	if err != nil {
		return Step{}, fmt.Errorf("publish: %w", err)
	}
	info, err := os.Stat(o.Archive)
	if err != nil {
		return Step{}, fmt.Errorf("publish: %w", err)
	}
	manifest, err := json.Marshal(Manifest{Version: o.Version, SHA256: sum, Signature: SignBytes(key, []byte(sum))})
	if err != nil {
		return Step{}, err
	}
	step := Step{
		ID: o.Version + "-full", Version: o.Version, Kind: KindFull, SizeBytes: info.Size(),
		SHA256: sum, Manifest: string(manifest), Download: o.Version + "-full" + ext,
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Step{}, fmt.Errorf("publish: %w", err)
	}
	if err := copyWhole(o.Archive, filepath.Join(dir, step.Download)); err != nil {
		return Step{}, fmt.Errorf("publish: %w", err)
	}
	data := Feed{Product: o.Product, Platform: o.Platform, Channel: o.Channel, Latest: o.Version, Steps: []Step{step}}
	body, err := json.MarshalIndent(map[string]any{"ok": true, "data": data}, "", "  ")
	if err != nil {
		return Step{}, err
	}
	if err := WriteWhole(feedPath, append(body, '\n')); err != nil {
		return Step{}, fmt.Errorf("publish: %w", err)
	}
	return step, nil
}

func readFeedFile(path string) (Feed, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return Feed{}, nil
	}
	if err != nil {
		return Feed{}, err
	}
	return parseFeed(200, raw)
}

func archiveExt(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	magic := make([]byte, 2)
	if _, err := io.ReadFull(f, magic); err != nil {
		return "", fmt.Errorf("%s is not an archive", path)
	}
	switch {
	case magic[0] == 'P' && magic[1] == 'K':
		return ".zip", nil
	case magic[0] == 0x1f && magic[1] == 0x8b:
		return ".tar.gz", nil
	}
	return "", fmt.Errorf("%s is neither a zip nor a .tar.gz", path)
}

// checkArchiveVersion unpacks the archive into a temporary directory and checks its VERSION, so a release that the
// device would refuse is refused before it is published.
func checkArchiveVersion(archive, version string, limits Limits) error {
	tmp, err := os.MkdirTemp("", "device-update-publish-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if limits.Bytes <= 0 {
		limits.Bytes = DefaultMaxUnpackBytes
	}
	if limits.Entries <= 0 {
		limits.Entries = DefaultMaxUnpackEntries
	}
	if err := Unpack(archive, filepath.Join(tmp, "release"), limits); err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(tmp, "release", "VERSION"))
	if err != nil {
		return fmt.Errorf("the archive has no VERSION file at its root")
	}
	if got := strings.TrimSpace(string(raw)); got != version {
		return fmt.Errorf("the archive's VERSION says %q, not %s", got, version)
	}
	return nil
}

func copyWhole(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".new"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

func digest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return hashReader(f)
}
