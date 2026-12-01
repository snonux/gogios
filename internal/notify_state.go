package internal

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// notifyStateFile is the notification state's file name in StateDir.
const notifyStateFile = "notify_state.json"

// transition identifies one status change of a check: Epoch is when the
// check result that brought it was taken.
type transition struct {
	From  nagiosCode
	To    nagiosCode
	Epoch int64
}

// lastTransition returns the check's latest status change. It only means
// something when cs.changed().
func (cs checkState) lastTransition() transition {
	return transition{From: cs.PrevStatus, To: cs.Status, Epoch: cs.Epoch}
}

// pendingChange is a transition into or out of CRITICAL that no mail has
// reported yet.
type pendingChange struct {
	transition
	Output string // the check's output at the transition
	// Local is set for this node's own host-local check, whose changes it
	// also mails while it is passive (see splitPending).
	Local bool `json:"Local,omitempty"`
}

// notifyState tracks the last notification timestamp, the check states at that time and
// the changes still to be mailed. This enables notification batching: Gogios can hold back
// emails until the configured interval has elapsed without forgetting a CRITICAL in between.
type notifyState struct {
	stateFile       string         `json:"-"`
	LastNotifyEpoch int64          `json:"LastNotifyEpoch"`
	CheckStates     map[string]int `json:"CheckStates"` // check name -> status code at last notification
	// Pending holds, per check and oldest first, every transition into or
	// out of CRITICAL until a mail that reports it was delivered. Without
	// it, a transition inside the minimum interval (or in a failed mail)
	// was lost: the next run sees no change any more.
	Pending map[string][]pendingChange `json:"Pending,omitempty"`
	// LastChange is the latest such transition handled per check, pending,
	// mailed or muted. A check can show the same one for several runs (see
	// recordPending), which must neither mail it twice nor make a muted one
	// news after the unmute.
	LastChange map[string]transition `json:"LastChange,omitempty"`
}

// newNotifyState loads the notification state from disk, or returns an empty state
// if no previous state exists (first run scenario). A file written before Pending and
// LastChange existed loads with both empty.
func newNotifyState(stateDir string) (notifyState, error) {
	ns := notifyState{
		stateFile:   filepath.Join(stateDir, notifyStateFile),
		CheckStates: make(map[string]int),
		Pending:     make(map[string][]pendingChange),
		LastChange:  make(map[string]transition),
	}

	data, err := os.ReadFile(ns.stateFile)
	if err != nil {
		if os.IsNotExist(err) {
			// First run - no previous notification state
			return ns, nil
		}
		return ns, err
	}

	if err := json.Unmarshal(data, &ns); err != nil {
		return ns, err
	}

	return ns, nil
}

// intervalElapsed returns true if the minimum notification interval has passed
// since the last notification was sent.
func (ns notifyState) intervalElapsed(minIntervalS int) bool {
	if ns.LastNotifyEpoch == 0 {
		// No previous notification - interval is considered elapsed
		return true
	}
	elapsed := time.Now().Unix() - ns.LastNotifyEpoch
	return elapsed >= int64(minIntervalS)
}

// hasChanges compares the current check states to the snapshot taken at the last
// notification. Returns true if any check has changed status, if new checks were
// added, or if checks were removed.
func (ns notifyState) hasChanges(currentState state) bool {
	// Check for status changes or new checks
	for name, cs := range currentState.checks {
		prevStatus, exists := ns.CheckStates[name]
		if !exists {
			// New check appeared since last notification
			return true
		}
		if int(cs.Status) != prevStatus {
			// Status changed since last notification
			return true
		}
	}

	// Check for removed checks
	for name := range ns.CheckStates {
		if _, exists := currentState.checks[name]; !exists {
			return true
		}
	}

	return false
}

// recordPending adds the new transitions into or out of CRITICAL in owned (the
// checks this node notifies for, see ownedBy) to Pending and saves it. Muted
// ones (see isMutedChange) never become pending. Both kinds are remembered in
// LastChange, since a state can repeat a transition run after run: a federated
// instance that stopped updating, or a Prometheus alert while the API is
// unreachable. A repetition has the same epoch; a new transition does not.
func (ns *notifyState) recordPending(owned state, conf config) error {
	recorded := false
	for name, cs := range owned.checks {
		last := cs.lastTransition()
		if !cs.criticalChange() || ns.LastChange[name] == last {
			continue
		}
		ns.LastChange[name] = last
		recorded = true
		if !isMutedChange(name, cs, conf) {
			ns.Pending[name] = append(ns.Pending[name],
				pendingChange{transition: last, Output: cs.Output, Local: cs.Host != ""})
		}
	}
	if !recorded {
		return nil
	}
	return ns.persist()
}

// splitPending splits Pending into the changes due, which trigger a mail and
// are reported by the next one, and those kept for later:
//   - A passive node keeps the changes of checks that are not its own
//     host-local ones. It recorded them while it was active, and mails them
//     when it is active again.
//   - A mute that started after the change holds it back until the unmute,
//     because the failure is not part of the muted maintenance. As in the
//     reports, only a check known to be OK is not muted: a recovery during
//     the mute makes its changes due. A check missing from s (a resolved
//     Prometheus alert) is held back.
func (ns notifyState) splitPending(s state, passive bool, conf config) (due, kept map[string][]pendingChange) {
	due = make(map[string][]pendingChange)
	kept = make(map[string][]pendingChange)
	for name, changes := range ns.Pending {
		cs, known := s.checks[name]
		isOk := known && cs.Status == nagiosOk
		muted := !isOk && isCheckSuppressed(name, conf)
		for _, change := range changes {
			if muted || (passive && !change.Local) {
				kept[name] = append(kept[name], change)
			} else {
				due[name] = append(due[name], change)
			}
		}
	}
	return due, kept
}

// hasImmediate reports whether due holds a transition into CRITICAL of an
// Immediate check. A failed mail leaves it due, so the retry is immediate too.
func hasImmediate(due map[string][]pendingChange, conf config) bool {
	for name, changes := range due {
		if conf.Checks[name].Immediate && slices.ContainsFunc(changes, func(change pendingChange) bool {
			return change.To == nagiosCritical
		}) {
			return true
		}
	}
	return false
}

// earlierChanges renders the mail section with the due changes from before
// this run, oldest first, or "" when there are none. The report cannot show
// them: a check that went CRITICAL and recovered between two mails is just OK
// in s. The changes of this run are in the report's "status changed" section.
func earlierChanges(due map[string][]pendingChange, s state) string {
	type line struct {
		epoch int64
		text  string
	}
	var lines []line
	for name, changes := range due {
		for _, change := range changes {
			if cs, ok := s.checks[name]; ok && cs.lastTransition() == change.transition {
				continue
			}
			lines = append(lines, line{change.Epoch, fmt.Sprintf("%s %s->%s: %s: %s\n",
				time.Unix(change.Epoch, 0).Format(time.RFC3339), change.From.Str(), change.To.Str(), name, change.Output)})
		}
	}
	if len(lines) == 0 {
		return ""
	}
	// Stable, so the changes of one check in the same second stay in order.
	slices.SortStableFunc(lines, func(a, b line) int { return cmp.Compare(a.epoch, b.epoch) })

	var sb strings.Builder
	sb.WriteString("# Earlier CRITICAL changes not mailed yet:\n\n")
	for _, l := range lines {
		sb.WriteString(l.text)
	}
	sb.WriteString("\n")
	return sb.String()
}

// recordNotification saves the current timestamp and a snapshot of all check states.
// Call this after successfully sending a notification email, with Pending reduced to
// the changes the mail did not report (see splitPending), so that all of it is saved
// at once.
func (ns *notifyState) recordNotification(currentState state) error {
	ns.LastNotifyEpoch = time.Now().Unix()
	ns.CheckStates = make(map[string]int)

	for name, cs := range currentState.checks {
		ns.CheckStates[name] = int(cs.Status)
	}

	return ns.persist()
}

// persist writes the notification state to disk atomically.
func (ns notifyState) persist() error {
	data, err := json.Marshal(ns)
	if err != nil {
		return err
	}
	return writeFileAtomic(ns.stateFile, data, 0o644)
}
