package internal

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// notifyStateFile is the notification state's file name in StateDir.
const notifyStateFile = "notify_state.json"

// transition is one status change of a check. Epoch is when the check result
// that brought it was taken.
type transition struct {
	From  nagiosCode
	To    nagiosCode
	Epoch int64
}

// lastChange returns the latest change of the check. It only means something
// when cs.changed().
func (cs checkState) lastChange() transition {
	return transition{From: cs.PrevStatus, To: cs.Status, Epoch: cs.Epoch}
}

// pendingChange is a transition into or out of CRITICAL that no mail has
// reported yet.
type pendingChange struct {
	transition
	Output string // the check's output at the transition
}

// handledStatus is the status of a check at the end of the last run that
// handled it. Hidden is set if the status began while a mute hid it, like
// checkState.Hidden. That one is not enough here: markHidden takes a change
// that is shown again for a new one. An alert shows its last change in every
// run while the Prometheus API is unreachable. If a mute starts or ends
// meanwhile, checkState.Hidden changes with it, although the status does not.
//
// Change is the last change that a federated instance reported for the check
// (see steps).
type handledStatus struct {
	Status nagiosCode
	Hidden bool       `json:"Hidden,omitempty"`
	Change transition `json:"Change,omitzero"`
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
	// was lost: the next run sees no change any more. The node that
	// recorded a transition mails it, whatever its role is by then.
	Pending map[string][]pendingChange `json:"Pending,omitempty"`
	// Handled is what the next run compares the checks with to find
	// transitions. It is saved together with Pending, so a transition is
	// either in Pending or found again. checkState.PrevStatus alone cannot
	// tell: it also differs in every run for a check that newState drops,
	// for an alert while the Prometheus API is unreachable and for a
	// federated instance that stopped.
	Handled map[string]handledStatus `json:"Handled"`

	found bool // the state was loaded from an existing file
	// blocked is why persist must not save: the file it would overwrite
	// could not be read (see loadNotifyState).
	blocked error
	// unsaved holds the checks with a transition in this run that could not
	// be saved (see recordPending).
	unsaved map[string]bool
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

// next returns the handled status that follows prev when the check name ends
// a run as cs, and whether the transition between them is to be mailed. Only
// transitions into or out of CRITICAL are, unless a mute makes them no news:
//   - The new status is suppressed, now or when it began (cs.Hidden, in case
//     the run that muted it could not save Handled). OK never is.
//   - The old status was hidden, and the new one is not CRITICAL. Nobody was
//     told about the old one, so its "recovery" would only mail every morning
//     after an overnight f3s shutdown. Entering CRITICAL still counts.
//
// An unchanged status stays as hidden as it was: neither the start nor the
// end of a mute makes a transition.
func (prev handledStatus) next(name string, cs checkState, conf config) (next handledStatus, news bool) {
	if cs.Status == prev.Status {
		return prev, false
	}
	next.Status, next.Change = cs.Status, prev.Change
	next.Hidden = cs.Hidden || (cs.Status != nagiosOk && isCheckSuppressed(name, conf))
	if cs.Status == nagiosCritical {
		return next, !next.Hidden
	}
	return next, prev.Status == nagiosCritical && !prev.Hidden && !next.Hidden
}

// provenChange returns the last change of the check name, if it was merged
// from a federated instance whose report proves it. PrevStatus is the status
// in the check's previous run, and the epoch is the time of its last run. So
// while a check lasts, the next run reports no change, and the same change
// with another epoch means that the check has changed back in between. (A
// check that did not run again, or an instance that has stopped, keeps the
// epoch.) Two kinds of checks are no proof, since they can show a change with
// a new epoch in every run, although nothing changes:
//   - The checks of the instance's own endpoints: it drops them on every load
//     (see newState), so their previous status is always UNKNOWN. They are
//     known by name, as older versions do not set FederatedFrom.
//   - Prometheus alerts: an instance that does not group them (see
//     mergeFiringAlerts) updates a check several times per run.
func (cs checkState) provenChange(name string) (transition, bool) {
	proven := cs.merged && cs.changed() &&
		!strings.HasPrefix(name, federatedEndpointPrefix) && !strings.HasPrefix(name, "Prometheus")
	return cs.lastChange(), proven
}

// steps returns the states that the check name went through since prev, as
// far as they are known, oldest first and ending with cs, and what to compare
// the first one with. Usually there is only cs. But a federated instance can
// run a check several times between two polls. A change that it has not
// reported before (see provenChange) proves that the check had the change's
// old status after prev, unless that is prev's status. This also finds a check
// that is back in prev's status. A report repeats the last one if it has the
// same epoch as before, the check's entry in state.json before the run, if
// found. This also works without a handled change (e.g. in a file from an
// older version, or after a takeover). After an outage of the endpoint there
// is no such entry, but the handled change is still known.
//
// An old status of UNKNOWN proves less: the instance may have had none (e.g.
// it lost its state). It only replaces prev's status if the check would look
// unchanged otherwise, and is no step.
func (prev handledStatus) steps(name string, cs, before checkState, found bool) (handledStatus, []checkState) {
	change, proven := cs.provenChange(name)
	if !proven {
		return prev, []checkState{cs}
	}
	repeated := change == prev.Change || (found && before.Epoch == cs.Epoch)
	prev.Change = change
	switch {
	case repeated || change.From == prev.Status:
	case change.From != nagiosUnknown:
		return prev, []checkState{{
			Status: change.From, Hidden: cs.PrevHidden, Epoch: cs.Epoch,
			Output: "(at some time before this; known only as the previous status in the report of the instance)",
		}, cs}
	case cs.Status == prev.Status:
		prev.Status, prev.Hidden = nagiosUnknown, false
	}
	return prev, []checkState{cs}
}

// lastHandled returns the status to compare the check name, which ended the
// run as cs, with. A check that is not in Handled is new. It comes from its
// previous status if that differs, which is UNKNOWN unless a federated
// instance has reported another one. Otherwise it comes from UNKNOWN, so that
// a federated check that is CRITICAL when it is first seen is mailed.
func (ns notifyState) lastHandled(name string, cs checkState) handledStatus {
	if prev, ok := ns.Handled[name]; ok {
		return prev
	}
	if cs.changed() {
		return handledStatus{Status: cs.PrevStatus, Hidden: cs.PrevHidden}
	}
	return handledStatus{Status: nagiosUnknown}
}

// updateUnowned updates Handled for everything but the checks in owned, which
// recordPending handles. s is the state at the end of the run:
//   - Without any handled status (a file from an older version, or a lost
//     one), the statuses in state.json before the run are used, so that
//     lasting CRITICALs are not mailed again.
//   - A check that this node does not own just follows its mirrored status,
//     as its transitions are mailed by the peer. When this node takes over, it
//     must not compare with the status from when it was last active: a stale
//     CRITICAL would hide a new one.
//   - A check that is gone is dropped, so that it is new when it comes back:
//     a resolved alert can fire again. The checks of a federated instance
//     are not gone while its endpoint is down (see federationDown).
func (ns *notifyState) updateUnowned(s, owned state) {
	if len(ns.Handled) == 0 {
		for name, cs := range s.previous {
			ns.Handled[name] = handledStatus{Status: cs.Status, Hidden: cs.Hidden}
		}
	}
	down := s.federationDown()
	for name := range ns.Handled {
		_, exists := s.checks[name]
		if !exists && (!down || strings.HasPrefix(name, "Prometheus")) {
			delete(ns.Handled, name)
		}
	}
	for name, cs := range s.checks {
		if _, own := owned.checks[name]; !own {
			ns.Handled[name] = handledStatus{Status: cs.Status, Hidden: cs.Hidden}
		}
	}
}

// recordPending adds the transitions to be mailed (see handledStatus.steps and
// next) of the checks in owned (see ownedBy) to Pending, updates Handled and
// saves both. If that fails, unsaved holds the checks whose transitions would be
// lost. They are mailed at once (see gateNotification), and state.json keeps
// their old state (see holdBack).
func (ns *notifyState) recordPending(owned state, conf config) error {
	recorded := make(map[string]bool)
	for name, cs := range owned.checks {
		before, found := owned.previous[name]
		prev, steps := ns.lastHandled(name, cs).steps(name, cs, before, found)
		for _, step := range steps {
			next, news := prev.next(name, step, conf)
			if news {
				ns.Pending[name] = append(ns.Pending[name], pendingChange{
					transition: transition{From: prev.Status, To: step.Status, Epoch: step.Epoch},
					Output:     step.Output,
				})
				recorded[name] = true
			}
			prev = next
		}
		ns.Handled[name] = prev
	}
	if err := ns.persist(); err != nil {
		ns.unsaved = recorded
		return err
	}
	return nil
}

// splitPending splits Pending into the changes due, which trigger a mail and
// are reported by the next one, and those kept for later. Both can be changes
// of any check: a node that has become passive still mails what it recorded
// while it was active. The new checker did not record it, unless it saw the
// transition itself; a duplicate is better than a lost CRITICAL.
//
// A mute that started after the change holds it back until the unmute,
// because the failure is not part of the muted maintenance. As in the
// reports, only a check known to be OK is not muted: a recovery during
// the mute makes its changes due. A check missing from s (a resolved
// Prometheus alert) is held back.
func (ns notifyState) splitPending(s state, conf config) (due, kept map[string][]pendingChange) {
	due = make(map[string][]pendingChange)
	kept = make(map[string][]pendingChange)
	for name, changes := range ns.Pending {
		cs, known := s.checks[name]
		isOk := known && cs.Status == nagiosOk
		if !isOk && isCheckSuppressed(name, conf) {
			kept[name] = changes
		} else {
			due[name] = changes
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

// shownAsChanged reports whether the "status changed" section of a report
// about s lists change (it leaves out stale checks that are not OK).
func (s state) shownAsChanged(name string, change transition) bool {
	cs, ok := s.checks[name]
	return ok && change == cs.lastChange() &&
		(cs.Status == nagiosOk || cs.Epoch >= s.staleEpoch)
}

// unlistedChanges renders the mail section with the due changes that the
// report about s does not list as changed, oldest first, or "" when there are
// none. Most are from before this run: a check that went CRITICAL and
// recovered between two mails is just OK in s. The report can also miss a
// change of this run, or list it with another old status (see Handled).
func unlistedChanges(due map[string][]pendingChange, s state) string {
	type line struct {
		epoch int64
		text  string
	}
	var lines []line
	for name, changes := range due {
		for _, change := range changes {
			if s.shownAsChanged(name, change.transition) {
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
	sb.WriteString("# CRITICAL changes not mailed yet:\n\n")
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

// persist writes the notification state to disk atomically, unless it would
// overwrite a file that could not be read (see blocked).
func (ns notifyState) persist() error {
	if ns.blocked != nil {
		return fmt.Errorf("not saving the notification state: %w", ns.blocked)
	}
	data, err := json.Marshal(ns)
	if err != nil {
		return err
	}
	return writeFileAtomic(ns.stateFile, data, 0o644)
}
