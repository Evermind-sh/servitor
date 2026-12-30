package engine

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"syscall"

	updater "github.com/Evermind-sh/servitor"
)

// The failures the pipeline raises. Products match them with errors.Is to choose their own wording.
var (
	ErrNoTrustList  = errors.New("no trusted key is configured")
	ErrSignature    = errors.New("the signature does not match the artifact")
	ErrSigMalformed = errors.New("the signature is malformed")
	ErrTreeChanged  = errors.New("the release's signature does not match its files")
	ErrHashMismatch = errors.New("the download does not match its sha256")
	ErrStalled      = errors.New("the download stalled")
	ErrBadFeed      = errors.New("the feed is not valid")
	ErrDowngrade    = errors.New("the feed offers an older release")
	ErrPatchBase    = errors.New("the release this update patches is missing or damaged")
	ErrTooLarge     = errors.New("the archive is larger than allowed")
	// ErrNoUpdate is "already current". The CLI exits ExitNoUpdate.
	ErrNoUpdate = errors.New("no update is available")
	// ErrBusy is another updater holding the lock. The CLI exits ExitBusy.
	ErrBusy = updater.ErrBusy
	// ErrRefused is a Preflight hook refusing the operation now. The CLI exits ExitBusy: nothing ran, try later.
	ErrRefused = errors.New("the update was refused for now")
)

// Exit codes the CLI and product wrappers share (sysexits).
const (
	ExitOK       = 0
	ExitFailed   = 1
	ExitUsage    = 2
	ExitBusy     = 69 // EX_UNAVAILABLE: nothing ran
	ExitNoUpdate = 75 // EX_TEMPFAIL: nothing to do now
)

// ExitCode maps an operation's error to the process exit status.
func ExitCode(err error) int {
	switch {
	case err == nil:
		return ExitOK
	case errors.Is(err, ErrNoUpdate):
		return ExitNoUpdate
	case errors.Is(err, ErrBusy), errors.Is(err, ErrRefused):
		return ExitBusy
	}
	return ExitFailed
}

// HTTPStatusError carries the server's status so a 5xx is told apart from a 4xx.
type HTTPStatusError struct{ Status int }

func (e *HTTPStatusError) Error() string { return fmt.Sprintf("HTTP %d", e.Status) }

// DefaultReason is the sentence a status shows for a failure.
func DefaultReason(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, ErrStalled):
		return "The download stopped. It will pick up where it left off next time."
	case errors.Is(err, ErrHashMismatch):
		return "The download was damaged. It was not installed and will be downloaded again."
	case errors.Is(err, ErrNoTrustList):
		return "This device has no key to check updates with. Nothing was installed."
	case errors.Is(err, ErrSignature), errors.Is(err, ErrSigMalformed), errors.Is(err, ErrTreeChanged):
		return "The update's signature did not match. It was not installed."
	case errors.Is(err, ErrPatchBase):
		return "The installed version is damaged, so the update cannot be applied over it."
	case errors.Is(err, ErrBadFeed):
		return "The update server sent something this device cannot read. Nothing was installed."
	case errors.Is(err, ErrDowngrade):
		return "The update server offered an older version. It was not installed."
	case errors.Is(err, ErrTooLarge):
		return "The update is larger than this device allows. It was not installed."
	case errors.Is(err, ErrRefused):
		return "The update cannot run right now. Try again when the device is idle."
	case errors.Is(err, syscall.ENOSPC):
		return "The storage is full. Free some space and try again."
	}
	var status *HTTPStatusError
	if errors.As(err, &status) {
		if status.Status >= 500 {
			return "The update server is having trouble. It will try again later."
		}
		return "The update server refused the request."
	}
	if IsNetworkError(err) {
		return "No internet connection. It will try again later."
	}
	return "The update failed. It will try again later."
}

// IsNetworkError recognises an unreachable host, a DNS failure, a refused dial or a timeout anywhere in the chain.
func IsNetworkError(err error) bool {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	var urlErr *url.Error
	return errors.As(err, &urlErr)
}
