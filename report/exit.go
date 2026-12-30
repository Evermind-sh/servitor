package report

import (
	"fmt"
	"slices"
	"strconv"

	"github.com/Evermind-sh/servitor/engine"
)

// signalNames are the signals an app dies of without its own crash handler running.
var signalNames = map[int]string{4: "SIGILL", 6: "SIGABRT", 7: "SIGBUS", 8: "SIGFPE", 9: "SIGKILL", 11: "SIGSEGV"}

// Exit reports that an app a supervisor runs exited with `status` (a shell's `$?`). A status of 128 and up is a signal,
// an exit the app's own error reporting never saw (a native crash, or the kernel killing it for memory), and is noted as
// a fatal `Killed` event under the command `report-exit`; anything lower the app reported itself, or was a clean or
// expected exit, and is ignored, as is a status that is not a number. The app is named as given when it is one of
// `known`, else `app`, so a path or other data never reaches the report.
func (r *Reporter) Exit(app, status string, known ...string) {
	code, err := strconv.Atoi(status)
	if err != nil || code < 128 || code > 255 {
		return
	}
	if !slices.Contains(known, app) {
		app = "app"
	}
	signal := code - 128
	name := signalNames[signal]
	if name == "" {
		name = "signal " + strconv.Itoa(signal)
	}
	r.Note("report-exit", "fatal", "Killed", fmt.Sprintf("%s was killed by %s (exit %d)", app, name, code), 1)
}

// Rollback notes a rollback that moved off `failed` to `to` (a release that did not start, or one a person rolled
// back), as a warning under the command `rollback`.
func (r *Reporter) Rollback(failed, to string) {
	r.Note("rollback", "warning", "Rollback", fmt.Sprintf("v%s did not start; rolled back to v%s", failed, to), 1)
}

// Events is an engine.Events backed by r: each phase the engine enters becomes a span (EnterPhase) and each failure it
// observes an error report (Report). Safe with a nil r.
func (r *Reporter) Events() engine.Events { return events{r} }

type events struct{ r *Reporter }

func (e events) Phase(phase string)           { e.r.EnterPhase(phase) }
func (e events) Failure(op string, err error) { e.r.Report(op, err, 0) }
