// Downloading an artifact with a bounded wait for a dead link, a resume after the network drops, and a stall watchdog.
//
// The timeout is on each phase of a connection (dial, TLS, headers) rather than on the whole body, the body is watched for
// silence, and a partial file is kept on failure so the next attempt asks for `Range: bytes=<n>-`.

package engine

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// The tunables. They are variables so a test can shrink them; nothing else in the program writes them.
var (
	// DownloadStall is how long a body may deliver no bytes before the attempt fails with ErrStalled.
	DownloadStall = 30 * time.Second
	// DownloadBackoffs are the waits between attempts; the last repeats.
	DownloadBackoffs = []time.Duration{2 * time.Second, 5 * time.Second}
	// Sleep is the backoff sleep.
	Sleep = time.Sleep
	// CheckTimeout bounds one prompt feed read as a whole; CheckRetries is how many times it asks again.
	CheckTimeout = 8 * time.Second
	CheckRetries = 0
	// FeedRetries is how many times a patient feed read (download, apply) asks again.
	FeedRetries = 2
	// ProgressInterval is how often a download may write progress to the status file.
	ProgressInterval = 500 * time.Millisecond
)

// ProgressFunc reports a download's byte count. It is called from the streaming loop, throttled to ProgressInterval.
type ProgressFunc func(done, total int64)

// newTransport is the one transport both the feed and the downloads use: every phase of a connection has a deadline, so a
// link that accepts a TCP connection and then says nothing cannot hold the supervisor's check open.
func newTransport() *http.Transport {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}

// Client is the HTTP client feed reads and product calls use: the bounded transport under a 30 s overall ceiling. A
// feed answer is small, so the ceiling is generous and a hung link must not keep the device from starting.
func Client() *http.Client {
	return &http.Client{Timeout: 30 * time.Second, Transport: newTransport()}
}

// checkClient is `check`'s own client: the same transport under a much shorter ceiling (CheckTimeout). It is separate
// from Client because products share that one for larger calls.
func checkClient() *http.Client {
	return &http.Client{Timeout: CheckTimeout, Transport: newTransport()}
}

// downloadClient has no overall timeout on purpose: the body may legitimately take minutes, and the stall watchdog is
// what catches a link that has actually stopped.
func downloadClient() *http.Client {
	return &http.Client{Transport: newTransport()}
}

// downloadWith fetches `src` to `dest`, resuming a partial file and retrying a stall or a server error, reporting
// progress to `progress` (nil for none). Products use it for their own tiers.
func Download(src, dest string, progress ProgressFunc) error {
	if isFileURL(src) {
		return copyFromCard(src, dest, progress)
	}
	return retry(len(DownloadBackoffs), func() error { return fetchOnce(src, dest, progress) })
}

// retry runs `fn` up to retries+1 times, sleeping the download backoffs between (the last one again once they run out),
// and only retries a failure the network could change.
func retry(retries int, fn func() error) error {
	var last error
	for attempt := 0; attempt <= retries; attempt++ {
		last = fn()
		if last == nil || !retryable(last) {
			return last
		}
		if attempt < retries {
			Sleep(DownloadBackoffs[min(attempt, len(DownloadBackoffs)-1)])
		}
	}
	return last
}

// retryable says whether another attempt could succeed: a network failure, a stall, or a 5xx. A 4xx will not change, and
// neither will a missing file, so they fail at once.
func retryable(err error) bool {
	var status *HTTPStatusError
	if errors.As(err, &status) {
		return status.Status >= 500
	}
	return errors.Is(err, ErrStalled) || IsNetworkError(err)
}

// fetchOnce is one attempt. It resumes from whatever `dest` already holds, asking the server for the rest with a Range
// header; a 206 appends, and a 200 means the server ignored the range and the file starts over.
func fetchOnce(src, dest string, progress ProgressFunc) error {
	start := int64(0)
	if info, err := os.Stat(dest); err == nil {
		start = info.Size()
	}
	req, err := http.NewRequest(http.MethodGet, src, nil)
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	if start > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", start))
	}
	resp, err := downloadClient().Do(req)
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusPartialContent:
		// the server honoured the range: `start` bytes are already on disk. Only if the range it sent begins exactly there:
		// R2 once answered an unsatisfiable `bytes=<size>-` with a 206 carrying the whole body, and appending that doubled
		// the file. Anything else is a partial this server cannot continue, so start over.
		if !rangeStartsAt(resp.Header.Get("Content-Range"), start) {
			return refetchWhole(resp, src, dest, progress)
		}
	case http.StatusOK:
		// a full body: either there was no partial, or the server ignored the range and we start over
		start = 0
	default:
		if start > 0 {
			// The partial is not one the server can continue: a 416 because it already holds every byte (the process died
			// between the last byte and the hash check) or more than the object (the release was re-published), or an error
			// R2 raises for a range past the end. Kept, it would be sent again on every attempt and every later run, and the
			// device could never update again. Drop it and ask for the whole object once.
			return refetchWhole(resp, src, dest, progress)
		}
		return fmt.Errorf("download: %w", &HTTPStatusError{Status: resp.StatusCode})
	}

	total := int64(0)
	if resp.ContentLength >= 0 {
		total = start + resp.ContentLength
	}

	flags := os.O_CREATE | os.O_WRONLY
	if start > 0 {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	out, err := os.OpenFile(dest, flags, 0o644)
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	defer out.Close()

	if err := streamBody(out, resp.Body, start, total, progress); err != nil {
		return err
	}
	return out.Close()
}

// refetchWhole drops a partial the server cannot continue and asks for the whole object.
func refetchWhole(resp *http.Response, src, dest string, progress ProgressFunc) error {
	resp.Body.Close()
	if err := os.Remove(dest); err != nil {
		return fmt.Errorf("download: dropping the partial: %w", err)
	}
	return fetchOnce(src, dest, progress)
}

// rangeStartsAt reports whether a `Content-Range: bytes <first>-<last>/<total>` header begins at `start`. A missing or
// unreadable header cannot show that it does, so it is false. A 206 to a request with no Range (start 0) never reaches
// here with a partial on disk, but is held to the same rule.
func rangeStartsAt(header string, start int64) bool {
	spec, ok := strings.CutPrefix(strings.TrimSpace(header), "bytes ")
	if !ok {
		return false
	}
	first, _, ok := strings.Cut(spec, "-")
	if !ok {
		return false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(first), 10, 64)
	return err == nil && n == start
}

// copyFromCard copies an offline artifact. It always starts the file over: a card is local and fast, so resuming buys
// nothing and a stale partial could only confuse it.
func copyFromCard(src, dest string, progress ProgressFunc) (err error) {
	p, err := filePath(src)
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	in, err := os.Open(p)
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	if err := streamBody(out, in, 0, info.Size(), progress); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// streamBody copies `src` into `dst`, reporting progress at most every ProgressInterval, and aborts with ErrStalled when
// no bytes arrive for DownloadStall. The read runs in its own goroutine so the watchdog can fire while a Read blocks in
// the kernel; closing the body is what unblocks it.
func streamBody(dst io.Writer, src io.ReadCloser, start, total int64, progress ProgressFunc) error {
	pr := newCountingReader(src)
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(dst, pr)
		done <- err
	}()

	stall := time.NewTimer(DownloadStall)
	defer stall.Stop()
	tick := time.NewTicker(ProgressInterval)
	defer tick.Stop()

	report := func() {
		if progress != nil {
			progress(start+pr.Count(), total)
		}
	}
	for {
		select {
		case err := <-done:
			report()
			return err
		case <-pr.Activity():
			if !stall.Stop() {
				select {
				case <-stall.C:
				default:
				}
			}
			stall.Reset(DownloadStall)
		case <-tick.C:
			report()
		case <-stall.C:
			// Close the body to unblock the pending Read, then fail with the typed stall so the reason can say so and the
			// partial file stays for the next attempt's Range request.
			src.Close()
			<-done
			report()
			return ErrStalled
		}
	}
}

// countingReader counts bytes and signals each read, which is how streamBody tells a live link from a dead one.
type countingReader struct {
	r        io.Reader
	n        int64
	activity chan struct{}
}

func newCountingReader(r io.Reader) *countingReader {
	return &countingReader{r: r, activity: make(chan struct{}, 1)}
}

func (c *countingReader) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	atomic.AddInt64(&c.n, int64(n))
	if n > 0 {
		select {
		case c.activity <- struct{}{}:
		default:
		}
	}
	return n, err
}

func (c *countingReader) Count() int64              { return atomic.LoadInt64(&c.n) }
func (c *countingReader) Activity() <-chan struct{} { return c.activity }
