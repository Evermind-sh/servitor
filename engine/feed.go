package engine

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// The kinds of step a feed may offer.
const (
	KindFull  = "full"
	KindPatch = "patch"
)

// Step is one hop from what is installed towards the newest release.
type Step struct {
	ID          string  `json:"id"`
	Version     string  `json:"version"`
	Kind        string  `json:"kind"` // "full" or "patch"
	FromVersion *string `json:"fromVersion"`
	SizeBytes   int64   `json:"sizeBytes"`
	SHA256      string  `json:"sha256"`
	Manifest    string  `json:"manifest"` // the signed Manifest as a JSON string
	Download    string  `json:"download"` // absolute URL, or a name relative to <base>/v1/
}

// Feed is the answer to "what do I install next". Empty Steps means already current. A static feed lists every
// published step and the engine chooses the path (Plan); a backend answers for one installed version.
type Feed struct {
	// Product, Platform and Channel name what a static feed is for. A device refuses a feed naming another.
	Product  string `json:"product,omitempty"`
	Platform string `json:"platform,omitempty"`
	Channel  string `json:"channel,omitempty"`
	Current  string `json:"current"`
	Latest   string `json:"latest"`
	Steps    []Step `json:"steps"`
}

// Final is the last version the feed offers, or "".
func (f Feed) Final() string {
	if len(f.Steps) == 0 {
		return ""
	}
	return f.Steps[len(f.Steps)-1].Version
}

// envelope is the { ok, data } wrapper every answer comes in.
type envelope struct {
	OK    bool            `json:"ok"`
	Data  json.RawMessage `json:"data"`
	Code  string          `json:"code"`
	Error string          `json:"error"`
}

// feedMode is how hard one caller tries to read the feed.
type feedMode struct {
	retries int
	client  func() *http.Client
}

func patientFeed() feedMode { return feedMode{retries: FeedRetries, client: Client} }
func promptFeed() feedMode  { return feedMode{retries: CheckRetries, client: checkClient} }

func isFileURL(base string) bool { return strings.HasPrefix(base, "file://") }

func filePath(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	return u.Path, nil
}

// FetchFeed reads the feed for `installed`: from a backend query, a static updates.json, or a file:// directory. Every
// step is checked (CheckSteps) and a final release this device rolled back from is dropped.
func (u *Updater) FetchFeed(installed string, patient bool) (Feed, error) {
	mode := promptFeed()
	if patient {
		mode = patientFeed()
	}
	c := u.c
	if c.static() {
		feed, err := u.fetchStatic(installed, mode)
		if err != nil {
			return Feed{}, err
		}
		return u.dropRejected(feed), nil
	}
	q := feedQuery(c, installed)
	// A version outside the grammar cannot be a patch base: ask for the newest full release from the start.
	if installed != "" && !ValidVersion(installed) {
		q.Set("full", "1")
	}
	feed, err := u.fetchQuery(q, installed, mode)
	if err != nil || !u.firstPatchNeedsFull(feed) {
		return feed, err
	}
	// A patch over a missing or damaged base is refused; ask for a full release instead.
	q.Set("full", "1")
	return u.fetchQuery(q, installed, mode)
}

func feedQuery(c Config, installed string) url.Values {
	q := url.Values{}
	q.Set("platform", c.Platform)
	q.Set("version", installed)
	q.Set("channel", c.Channel)
	if c.Hooks.FeedQuery != nil {
		c.Hooks.FeedQuery(q)
	}
	q.Set("patches", "1")
	return q
}

func (u *Updater) fetchQuery(q url.Values, installed string, mode feedMode) (Feed, error) {
	feedURL := u.c.base() + "/v1/updates?" + q.Encode()
	var feed Feed
	err := retry(mode.retries, func() error {
		got, err := getFeed(mode.client(), feedURL)
		if err != nil {
			return err
		}
		feed = got
		return nil
	})
	if err != nil {
		return Feed{}, err
	}
	if err := u.checkProduct(feed); err != nil {
		return Feed{}, err
	}
	if err := CheckSteps(installed, feed.Steps); err != nil {
		return Feed{}, err
	}
	feed.Steps = u.resolveDownloads(feed.Steps)
	return u.dropRejected(feed), nil
}

// fetchStatic reads <base>/v1/updates.json and plans a path from `installed` (Plan). A missing file is "no update".
func (u *Updater) fetchStatic(installed string, mode feedMode) (Feed, error) {
	var (
		body []byte
		err  error
	)
	status := http.StatusOK
	if isFileURL(u.c.BaseURL) {
		var dir string
		dir, err = filePath(u.c.base())
		if err != nil {
			return Feed{}, fmt.Errorf("feed: %w", err)
		}
		body, err = os.ReadFile(filepath.Join(dir, "v1", "updates.json"))
		if os.IsNotExist(err) {
			return Feed{}, nil
		}
		if err != nil {
			return Feed{}, fmt.Errorf("feed: reading %s: %w", dir, err)
		}
	} else {
		err = retry(mode.retries, func() error {
			var gerr error
			status, body, gerr = getAnswer(mode.client(), u.c.base()+"/v1/updates.json", "feed")
			if gerr == nil && status >= 500 {
				return fmt.Errorf("feed: %w", &HTTPStatusError{Status: status})
			}
			return gerr
		})
		if err != nil {
			return Feed{}, err
		}
		if status == http.StatusNotFound {
			return Feed{}, nil
		}
	}
	feed, err := parseFeed(status, body)
	if err != nil {
		return Feed{}, err
	}
	if err := u.checkProduct(feed); err != nil {
		return Feed{}, err
	}
	feed.Steps = dropLooseBases(feed.Steps)
	for _, s := range feed.Steps {
		if err := checkShape(s); err != nil {
			return Feed{}, err
		}
	}
	feed.Steps = Plan(installed, feed.Steps, u.patchable)
	if err := CheckSteps(installed, feed.Steps); err != nil {
		return Feed{}, err
	}
	feed.Steps = u.resolveDownloads(feed.Steps)
	return feed, nil
}

// dropLooseBases removes patches that build on a release outside the version grammar (an early "0.8", say). No device
// can be planned onto such a base, so a static feed carrying one still offers its full releases rather than being
// refused whole. A patch naming no base at all is still malformed.
func dropLooseBases(steps []Step) []Step {
	out := steps[:0:0]
	for _, s := range steps {
		if s.Kind == KindPatch && s.FromVersion != nil && !ValidVersion(*s.FromVersion) {
			continue
		}
		out = append(out, s)
	}
	return out
}

// checkProduct refuses a feed for another product. A static feed also names its platform and channel; a backend answers
// for the ones it was asked about.
func (u *Updater) checkProduct(feed Feed) error {
	fields := [][3]string{{"product", feed.Product, u.c.Product}}
	if u.c.static() {
		fields = append(fields, [3]string{"platform", feed.Platform, u.c.Platform}, [3]string{"channel", feed.Channel, u.c.Channel})
	}
	for _, f := range fields {
		if f[1] != "" && f[2] != "" && f[1] != f[2] {
			return fmt.Errorf("feed: it is for %s %q, this device is %q: %w", f[0], f[1], f[2], ErrBadFeed)
		}
	}
	return nil
}

// Plan chooses the steps that take `installed` to the newest release a static feed lists: a chain of patches from the
// installed release when one reaches the newest version and `patchable` accepts its base, otherwise the newest full
// release. Nothing newer than `installed` is no steps. Steps are assumed shape-checked.
func Plan(installed string, steps []Step, patchable func(from string) bool) []Step {
	newest := ""
	var full *Step
	for i := range steps {
		s := steps[i]
		if newest == "" || CompareVersions(s.Version, newest) > 0 {
			newest = s.Version
		}
		if s.Kind == KindFull || s.Kind == "" {
			if full == nil || CompareVersions(s.Version, full.Version) > 0 {
				full = &steps[i]
			}
		}
	}
	if newest == "" || (ValidVersion(installed) && CompareVersions(newest, installed) <= 0) {
		return nil
	}
	if ValidVersion(installed) && (patchable == nil || patchable(installed)) {
		var chain []Step
		at := installed
		for at != newest {
			var next *Step
			for i := range steps {
				s := steps[i]
				if s.Kind == KindPatch && s.FromVersion != nil && *s.FromVersion == at && CompareVersions(s.Version, at) > 0 {
					if next == nil || CompareVersions(s.Version, next.Version) > 0 {
						next = &steps[i]
					}
				}
			}
			if next == nil {
				chain = nil
				break
			}
			chain = append(chain, *next)
			at = next.Version
		}
		if len(chain) > 0 {
			return chain
		}
	}
	if full == nil || (ValidVersion(installed) && CompareVersions(full.Version, installed) <= 0) {
		return nil
	}
	return []Step{*full}
}

// resolveDownloads makes every download an absolute URL. On a file:// base an artifact named v1/<id>.zip beside the
// feed wins, so a card written for a server (absolute https URLs) still installs. A relative download must be a plain
// file name and resolves under <base>/v1/.
func (u *Updater) resolveDownloads(steps []Step) []Step {
	out := make([]Step, len(steps))
	copy(out, steps)
	file := isFileURL(u.c.BaseURL)
	dir := ""
	if file {
		dir, _ = filePath(u.c.base())
	}
	for i := range out {
		s := &out[i]
		if file {
			if local := filepath.Join(dir, "v1", s.ID+".zip"); fileExists(local) {
				s.Download = "file://" + local
				continue
			}
		}
		if strings.Contains(s.Download, "://") {
			continue
		}
		if !ValidID(s.Download) {
			s.Download = "" // refused at download time as a bad feed
			continue
		}
		if file {
			s.Download = "file://" + filepath.Join(dir, "v1", s.Download)
		} else {
			s.Download = u.c.base() + "/v1/" + s.Download
		}
	}
	return out
}

func getFeed(hc *http.Client, feedURL string) (Feed, error) {
	status, body, err := getAnswer(hc, feedURL, "feed")
	if err != nil {
		return Feed{}, err
	}
	return parseFeed(status, body)
}

// getAnswer is one GET: the status and the body, read up to 1 MiB.
func getAnswer(hc *http.Client, rawURL, what string) (int, []byte, error) {
	resp, err := hc.Get(rawURL)
	if err != nil {
		return 0, nil, fmt.Errorf("%s: %w", what, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("%s: reading the answer: %w", what, err)
	}
	return resp.StatusCode, body, nil
}

// parseFeed decodes the envelope. A 404 with the code not_found is "nothing published", not a failure.
func parseFeed(status int, body []byte) (Feed, error) {
	data, notFound, err := OpenEnvelope(status, body)
	if notFound && status == http.StatusNotFound {
		return Feed{}, nil
	}
	if err != nil {
		return Feed{}, fmt.Errorf("feed: %w", err)
	}
	var feed Feed
	if err := json.Unmarshal(data, &feed); err != nil {
		return Feed{}, fmt.Errorf("feed: HTTP %d, bad data: %w: %w", status, err, ErrBadFeed)
	}
	return feed, nil
}

// OpenEnvelope unwraps a { ok, data } answer. An error answer carries an *HTTPStatusError from 400 up. notFound reports
// the code not_found.
func OpenEnvelope(status int, body []byte) (data json.RawMessage, notFound bool, err error) {
	var env envelope
	if err := json.Unmarshal(body, &env); err != nil {
		if status >= 400 {
			return nil, false, fmt.Errorf("HTTP %d, unreadable body: %w: %w", status, err, &HTTPStatusError{Status: status})
		}
		return nil, false, fmt.Errorf("HTTP %d, unreadable body: %w", status, err)
	}
	if env.OK {
		return env.Data, false, nil
	}
	notFound = env.Code == "not_found"
	if status >= 400 {
		return nil, notFound, fmt.Errorf("HTTP %d %s: %s: %w", status, env.Code, env.Error, &HTTPStatusError{Status: status})
	}
	return nil, notFound, fmt.Errorf("HTTP %d %s: %s", status, env.Code, env.Error)
}

// GetJSON fetches a backend endpoint answering in the envelope, retrying a network failure or a 5xx with the feed's
// backoff (patient or prompt). A 5xx that outlasts the retries is an *HTTPStatusError. Products use it for their own tiers.
func GetJSON(rawURL string, patient bool) (status int, data json.RawMessage, notFound bool, err error) {
	mode := promptFeed()
	if patient {
		mode = patientFeed()
	}
	var body []byte
	err = retry(mode.retries, func() error {
		var gerr error
		status, body, gerr = getAnswer(mode.client(), rawURL, "request")
		if gerr == nil && status >= 500 {
			return fmt.Errorf("request: %w", &HTTPStatusError{Status: status})
		}
		return gerr
	})
	if err != nil {
		return 0, nil, false, err
	}
	data, notFound, err = OpenEnvelope(status, body)
	return status, data, notFound, err
}

// firstPatchNeedsFull says whether the feed's first step is a patch over a base this device cannot patch.
func (u *Updater) firstPatchNeedsFull(feed Feed) bool {
	if len(feed.Steps) == 0 || feed.Steps[0].Kind != KindPatch || feed.Steps[0].FromVersion == nil {
		return false
	}
	return !u.patchable(*feed.Steps[0].FromVersion)
}

// patchable reports whether `from` is installed and its tree verifies, using the cached verdict for the installed one.
func (u *Updater) patchable(from string) bool {
	c := u.c
	if !fileExists(c.VersionDir(from)) {
		return false
	}
	keys, _ := LoadTrustList(c.TrustList)
	if len(keys) == 0 {
		return true // the install refuses for that reason, which a full release would not change
	}
	if s := u.ReadState(); from == u.Installed() && s.InstalledChecked == from && s.InstalledSignature == TreeVerified {
		return true
	}
	status, _ := VerifyTree(c.VersionDir(from), keys)
	return status == TreeVerified
}
