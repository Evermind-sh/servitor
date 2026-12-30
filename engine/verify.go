// Verification: the sha256 of the artifact and the Ed25519 signature over it. The signature is what makes the hash
// trustworthy: a server that served a tampered object would also serve its hash.
//
// The manifest a feed carries is this JSON, signed over the artifact's sha256:
//
//	{"version":"0.2.0","sha256":"<hex>","signature":"<base64 ed25519 over the hex string>"}
//
// Signing the hex string rather than a struct keeps the signed bytes trivial to reproduce in any language. The files
// inside are checked after unpacking against the archive's own SHA256SUMS and SHA256SUMS.sig, when it carries them.
//
// The key is a trust LIST, not one key: a device keeps the old key while the release side rotates.

package engine

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	updater "github.com/Evermind-sh/servitor"

	"github.com/Evermind-sh/servitor/trustlist"
)

// Manifest is the parsed form of Step.Manifest.
type Manifest struct {
	Version   string `json:"version"`
	SHA256    string `json:"sha256"`
	Signature string `json:"signature"`
}

// TrustedKey is one line of the trust list: the public key, the id a status file can name it by, and the human label the
// line carried ("" when it had none). ID is the first 16 hex characters of sha256 over the raw 32 key bytes, so the same
// key has the same id wherever it is described.
type TrustedKey = updater.TrustedKey

// The four states `verifyTree` reports, which are exactly the `installedSignature` values the status contract names.
const (
	TreeVerified  = "verified"
	TreeUnsigned  = "unsigned"
	TreeInvalid   = "invalid"
	TreeUntrusted = "untrusted"
)

// manifestFrom decodes Step.Manifest, which the server stores as an opaque string.
func ManifestFrom(raw string) (Manifest, error) {
	var m Manifest
	if raw == "" {
		return m, fmt.Errorf("verify: the release has no manifest")
	}
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return m, fmt.Errorf("verify: the manifest is not JSON: %w", err)
	}
	return m, nil
}

// LoadTrustList reads a trust list (package trustlist). A missing or empty file returns no keys and no error: the caller fails closed and
// says so, rather than crashing a device whose key pair was never installed.
func LoadTrustList(path string) ([]TrustedKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("verify: reading the trust list: %w", err)
	}
	entries, err := trustlist.Parse(string(raw))
	if err != nil {
		return nil, fmt.Errorf("verify: %w", err)
	}
	var keys []TrustedKey
	for _, e := range entries {
		keys = append(keys, TrustedKey{Key: e.Key, ID: e.ID, Name: e.Name})
	}
	return keys, nil
}

// decodeSignature decodes one base64 ed25519 signature, reporting a malformed one (not base64, or the wrong length) as
// ErrSigMalformed so the status can say the signature did not match rather than the file was damaged.
func DecodeSignature(text string) ([]byte, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, fmt.Errorf("%w: it is empty", ErrSigMalformed)
	}
	sig, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSigMalformed, err)
	}
	if len(sig) != ed25519.SignatureSize {
		return nil, fmt.Errorf("%w: %d bytes, want %d", ErrSigMalformed, len(sig), ed25519.SignatureSize)
	}
	return sig, nil
}

// verifySignature checks the detached signature over `sha256hex` against every trusted key and returns the id of the one
// that signed it. No keys at all is ErrNoTrustList; a well-formed signature no key signs is ErrSignature; a broken one is
// ErrSigMalformed. The three are kept apart because the status says the same words for all of them but the log does not.
func VerifySignature(keys []TrustedKey, m Manifest, sha256hex string) (string, error) {
	if len(keys) == 0 {
		return "", ErrNoTrustList
	}
	sig, err := DecodeSignature(m.Signature)
	if err != nil {
		return "", err
	}
	if i, ok := updater.Signer(keys, []byte(sha256hex), sig); ok {
		return keys[i].ID, nil
	}
	return "", ErrSignature
}

// verifyTree checks an unpacked release or bundle against its own SHA256SUMS.sig, which signs the exact bytes of
// SHA256SUMS. It reports what the status contract's `installedSignature` names:
//
//	verified   a trusted key signed SHA256SUMS and every listed file hashes right
//	unsigned   there is no SHA256SUMS.sig (a release built before the tree was signed)
//	invalid    SHA256SUMS is unusable, the signature is malformed, or a listed file is missing or altered
//	untrusted  the signature is well-formed but no trusted key in the list signed it
//
// The file hashes are checked before the signature so a release that was altered after signing is called invalid even if
// the key that signed it is not installed here: the bytes on the disk are wrong either way, and "untrusted" would blame
// the wrong thing.
func VerifyTree(dir string, keys []TrustedKey) (status, keyID string) {
	sigRaw, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS.sig"))
	if err != nil {
		return TreeUnsigned, ""
	}
	sums, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS"))
	if err != nil {
		return TreeInvalid, ""
	}
	sig, err := DecodeSignature(string(sigRaw))
	if err != nil {
		return TreeInvalid, ""
	}
	if !treeHashesMatch(dir, sums) {
		return TreeInvalid, ""
	}
	if i, ok := updater.Signer(keys, sums, sig); ok {
		return TreeVerified, keys[i].ID
	}
	return TreeUntrusted, ""
}

// treeHashesMatch reports whether every line of SHA256SUMS names a file inside `dir` with the hash the line carries.
func treeHashesMatch(dir string, sums []byte) bool {
	for _, line := range strings.Split(string(sums), "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		sum, rel, ok := SplitSumLine(line)
		if !ok || !PathInside(dir, rel) {
			return false
		}
		got, err := updater.Digest(filepath.Join(dir, rel))
		if err != nil || got != sum {
			return false
		}
	}
	return true
}

// splitSumLine reads one `shasum -a 256` line: the hex digest, two spaces, then the path. A single-space (or ` *`)
// separator is tolerated because some tools write the binary-mode form.
func SplitSumLine(line string) (sum, rel string, ok bool) {
	fields := strings.SplitN(line, "  ", 2)
	if len(fields) != 2 {
		i := strings.IndexByte(line, ' ')
		if i <= 0 {
			return "", "", false
		}
		fields = []string{line[:i], strings.TrimPrefix(line[i+1:], "*")}
	}
	sum = strings.TrimSpace(fields[0])
	rel = strings.TrimPrefix(strings.TrimSpace(fields[1]), "./")
	if len(sum) != 64 || rel == "" {
		return "", "", false
	}
	if _, err := hex.DecodeString(sum); err != nil {
		return "", "", false
	}
	return sum, rel, true
}

// pathInside bounds a checksum entry to the release, so a `../` in SHA256SUMS cannot make the check hash (or trust)
// something outside it.
func PathInside(dir, rel string) bool {
	if rel == "" || filepath.IsAbs(rel) {
		return false
	}
	root := filepath.Clean(dir)
	joined := filepath.Clean(filepath.Join(root, rel))
	return joined == root || strings.HasPrefix(joined, root+string(os.PathSeparator))
}

// checkArtifactHash compares the downloaded file's hash to the one the feed promised (which the signature covers).
func CheckArtifactHash(path, want string) error {
	got, err := updater.Digest(path)
	if err != nil {
		return fmt.Errorf("verify: hashing the download: %w", err)
	}
	if got != want {
		return fmt.Errorf("verify: the download is sha256 %s, the feed said %s: %w", got, want, ErrHashMismatch)
	}
	return nil
}

func hashReader(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
