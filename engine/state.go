package engine

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// The phases a status names. `idle` is what a reader assumes when the file is missing.
const (
	PhaseIdle        = "idle"
	PhaseChecking    = "checking"
	PhaseUpToDate    = "up-to-date"
	PhaseAvailable   = "available"
	PhaseDownloading = "downloading"
	PhaseVerifying   = "verifying"
	PhaseInstalling  = "installing"
	PhaseReady       = "ready"
	PhaseFailed      = "failed"
)

// Progress is a download's byte count. It is {0,0} outside `downloading`.
type Progress struct {
	Done  int64 `json:"done"`
	Total int64 `json:"total"`
}

// State is updates/status.json. The field names are a contract with launchers and menus: add, never rename. The Assets
// fields belong to an optional Tier and stay zero without one.
type State struct {
	Phase              string   `json:"phase"`
	PhaseUnix          int64    `json:"phaseUnix"`
	Progress           Progress `json:"progress"`
	Reason             string   `json:"reason"`
	Installed          string   `json:"installed"`
	Available          string   `json:"available"`
	Update             bool     `json:"update"`
	Ready              string   `json:"ready"`
	CheckedAt          string   `json:"checkedAt"`
	CheckedUnix        int64    `json:"checkedUnix"`
	Error              string   `json:"error"`
	Signed             bool     `json:"signed"`
	Verified           bool     `json:"verified"`
	InstalledSignature string   `json:"installedSignature"`
	KeyID              string   `json:"keyId"`
	Pending            bool     `json:"pending"`
	Applying           bool     `json:"applying"`
	AssetsInstalled    int      `json:"assetsInstalled"`
	AssetsAvailable    int      `json:"assetsAvailable"`
	AssetsReady        int      `json:"assetsReady,omitempty"`
	InstalledChecked   string   `json:"installedChecked"`
	Rejected           string   `json:"rejected,omitempty"`
	RejectedUnix       int64    `json:"rejectedUnix,omitempty"`
}

// ReadState returns the stored status, or an idle one when there is none or it is unreadable.
func (u *Updater) ReadState() State {
	var s State
	raw, err := os.ReadFile(u.c.statusPath())
	if err != nil || json.Unmarshal(raw, &s) != nil {
		return State{Phase: PhaseIdle, Installed: u.Installed()}
	}
	if s.Phase == "" {
		s.Phase = PhaseIdle
	}
	return s
}

// WriteState replaces the status file atomically, refreshing the rejected release it reports.
func (u *Updater) WriteState(s State) error {
	s.Rejected, s.RejectedUnix = u.newestRejected(s.Installed)
	if err := WriteJSON(u.c.statusPath(), s); err != nil {
		return fmt.Errorf("status: %w", err)
	}
	return nil
}

// WriteJSON replaces path with v as indented JSON: a reader sees the old document or the new one, never half.
func WriteJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return WriteWhole(path, raw)
}

// WriteWhole writes a sibling and renames it over path.
func WriteWhole(path string, data []byte) error {
	tmp := path + ".new"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func now() string     { return time.Now().UTC().Format(time.RFC3339) }
func nowUnix() int64  { return time.Now().Unix() }
func nowNanos() int64 { return time.Now().UnixNano() }

// SetPhase records a phase and its time; progress is cleared outside downloading.
func (u *Updater) SetPhase(s *State, phase string) {
	u.c.phaseEvent(phase)
	s.Phase = phase
	s.PhaseUnix = nowUnix()
	if phase != PhaseDownloading {
		s.Progress = Progress{}
	}
}

// Fail records a failure: the phase, the technical error and the sentence for a person.
func (u *Updater) Fail(s *State, err error) {
	u.SetPhase(s, PhaseFailed)
	s.Error = err.Error()
	s.Reason = u.c.reason(err)
}

// PhaseFunc reports a phase change while a step installs. Nil is a no-op.
type PhaseFunc func(phase string)

func reportPhase(fn PhaseFunc, phase string) {
	if fn != nil {
		fn(phase)
	}
}

// PhaseReporter writes each phase change to the status.
func (u *Updater) PhaseReporter(s *State) PhaseFunc {
	return func(phase string) { _ = u.advance(s, phase) }
}

func (u *Updater) advance(s *State, phase string) error {
	if s.Phase == phase {
		return nil
	}
	u.SetPhase(s, phase)
	return u.WriteState(*s)
}

// ProgressWriter is a throttled progress callback writing the status at most every ProgressInterval.
func (u *Updater) ProgressWriter(s *State) ProgressFunc {
	var lastWrite int64
	return func(done, total int64) {
		s.Progress = Progress{Done: done, Total: total}
		t := nowNanos()
		if lastWrite != 0 && t-lastWrite < int64(ProgressInterval) {
			return
		}
		lastWrite = t
		_ = u.WriteState(*s)
	}
}

// installedSignatureOf fills InstalledSignature and KeyID for current/, cached per installed version.
func (u *Updater) installedSignatureOf(s *State, force bool) {
	if s.Installed == "" {
		s.InstalledSignature, s.KeyID, s.InstalledChecked = "", "", ""
		return
	}
	if !force && s.InstalledChecked == s.Installed && s.InstalledSignature != "" {
		return
	}
	keys, err := LoadTrustList(u.c.TrustList)
	if err != nil {
		s.InstalledSignature, s.KeyID = TreeUntrusted, ""
		s.InstalledChecked = s.Installed
		return
	}
	s.InstalledSignature, s.KeyID = VerifyTree(u.c.CurrentDir(), keys)
	s.InstalledChecked = s.Installed
}
