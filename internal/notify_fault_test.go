package internal

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests cover a notify_state.json that cannot be saved or loaded. They
// do not rely on file modes, which do not stop root.

func (n *testNode) path(name string) string { return filepath.Join(n.dir, name) }

func (n *testNode) must(err error) {
	n.t.Helper()
	if err != nil {
		n.t.Fatal(err)
	}
}

// setAndBreakSave is set, but the check also puts a directory in the place of
// notify_state.json. That is after the run has loaded the file, so loading
// works and saving fails. unblock repairs it.
func (n *testNode) setAndBreakSave(name string, status nagiosCode) {
	n.t.Helper()
	n.set(name, status)
	script, err := os.ReadFile(n.plugin(name))
	n.must(err)
	file := n.path(notifyStateFile)
	n.must(os.WriteFile(n.plugin(name), fmt.Appendf(nil, "mv '%s' '%s.keep' && mkdir '%s'\n%s", file, file, file, script), 0o644))
}

// blockRead replaces file by a symlink to itself. Like a file of another
// user, it cannot be read, but it could be replaced. unblock repairs it.
func (n *testNode) blockRead(file string) {
	n.t.Helper()
	if err := os.Rename(n.path(file), n.path(file)+".keep"); !os.IsNotExist(err) {
		n.must(err)
	}
	n.must(os.Symlink(file, n.path(file)))
}

// unblock undoes setAndBreakSave or blockRead.
func (n *testNode) unblock(file string) {
	n.t.Helper()
	n.must(os.RemoveAll(n.path(file)))
	if err := os.Rename(n.path(file)+".keep", n.path(file)); !os.IsNotExist(err) {
		n.must(err)
	}
}

// wantBlocked fails unless file is still the symlink of blockRead.
func (n *testNode) wantBlocked(file string) {
	n.t.Helper()
	info, err := os.Lstat(n.path(file))
	n.must(err)
	if info.Mode()&os.ModeSymlink == 0 {
		n.t.Fatalf("the unreadable %s was overwritten", file)
	}
}

// wantState fails unless state.json has status for the check name.
func (n *testNode) wantState(name string, status nagiosCode) {
	n.t.Helper()
	s, err := newState(n.conf)
	n.must(err)
	if got := s.checks[name].Status; got != status {
		n.t.Fatalf("%s is %s in state.json, want %s", name, got.Str(), status.Str())
	}
}

// wantReportAndError fails unless exactly one report mail and one error mail
// that names the notification state were sent, and returns the report.
func (n *testNode) wantReportAndError(when string) string {
	n.t.Helper()
	mails := n.wantMails(when, 2)
	if strings.Contains(mails[1], "An error occured") {
		mails[0], mails[1] = mails[1], mails[0]
	}
	if !strings.Contains(mails[0], "An error occured") || !strings.Contains(mails[0], "notify_state") ||
		!strings.Contains(mails[1], "GOGIOS Report") {
		n.t.Fatalf("%s: want an error mail and a report, got %q", when, mails)
	}
	return mails[1]
}

// notify_state.json is saved before state.json: when saving it fails,
// state.json must still have the status from before the transition.
func TestNotifyStateSavedBeforeState(t *testing.T) {
	n := newTestNode(t, map[string]check{"Check A": {}})
	n.setAndBreakSave("Check A", nagiosCritical)
	n.run()
	n.wantState("Check A", nagiosOk)
}

// A transition that cannot be saved is mailed in the same run, inside the
// window, since nothing would remember it if the check recovered. Other
// changes are not held back in state.json. If the check is still CRITICAL
// after the fault it is mailed once more (a duplicate, not a loss).
func TestFailedSaveMailsAtOnce(t *testing.T) {
	for _, after := range []nagiosCode{nagiosOk, nagiosCritical} {
		t.Run(after.Str()+" after the fault", func(t *testing.T) {
			n := newTestNode(t, map[string]check{"Check A": {}, "Check W": {}})
			n.setAndBreakSave("Check A", nagiosCritical)
			n.set("Check W", nagiosWarning)
			n.run()
			down := change("Check A", nagiosOk, nagiosCritical)
			if mail := n.wantReportAndError("save failed"); strings.Count(mail, down) != 1 {
				t.Errorf("want %q once in the mail:\n%s", down, mail)
			}
			n.wantState("Check A", nagiosOk)
			n.wantState("Check W", nagiosWarning)

			n.unblock(notifyStateFile)
			n.set("Check A", after)
			n.age(pastWindow)
			n.run()
			if after == nagiosCritical {
				n.wantOneMail("save works again", down)
			}
			n.wantNoRepeat()
		})
	}
}

// When the mail about an unsaved transition fails as well, a later run still
// finds it, as long as the check stays CRITICAL.
func TestFailedSaveAndMailRetries(t *testing.T) {
	n := newTestNode(t, map[string]check{"Check A": {}})
	n.smtp.down.Store(true)
	n.setAndBreakSave("Check A", nagiosCritical)
	n.run()
	n.smtp.down.Store(false)
	n.unblock(notifyStateFile)
	n.set("Check A", nagiosCritical)
	n.run()
	n.wantMails("saved, inside the window", 0)
	n.age(pastWindow)
	n.run()
	n.wantOneMail("after the window", change("Check A", nagiosOk, nagiosCritical))
	n.wantNoRepeat()
}

// Mutes and ownership also apply when saving fails: a muted or mirrored
// CRITICAL is not mailed, and an unmute after the fault makes no transition
// of the muted one. The Local check of the passive node is mailed.
func TestFailedSaveRespectsMuteAndOwnership(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "maintenance")
	n := newTestNode(t, map[string]check{
		"Check Local": {Local: true},
		"Check Muted": {Local: true, OnlyIfNotExists: marker},
		"Shared":      {},
	})
	mirrored := func(prev nagiosCode) peerDecision {
		return passiveDecision(map[string]checkState{
			"Shared": {Status: nagiosCritical, PrevStatus: prev, Epoch: time.Now().Unix()},
		})
	}
	setMarker(t, marker, true)
	n.set("Check Muted", nagiosCritical)
	n.setAndBreakSave("Check Local", nagiosCritical)
	n.runAs(mirrored(nagiosOk), false, false)
	mail := n.wantReportAndError("save failed")
	if !strings.Contains(mail, change("Check Local", nagiosOk, nagiosCritical)) {
		t.Errorf("the Local check's transition is not in the mail:\n%s", mail)
	}
	if strings.Contains(mail, "->CRITICAL: Check Muted") {
		t.Errorf("the muted transition is in the mail:\n%s", mail)
	}

	n.unblock(notifyStateFile)
	setMarker(t, marker, false)
	n.set("Check Local", nagiosOk)
	n.age(pastWindow)
	for range 2 {
		n.runAs(mirrored(nagiosCritical), false, false)
	}
	n.set("Check Muted", nagiosOk)
	n.runAs(mirrored(nagiosCritical), false, false)
	n.wantMails("after the fault and the unmute", 0)

	// Only a muted or mirrored change is unsaved: an error mail at most.
	setMarker(t, marker, true)
	n.set("Check Muted", nagiosCritical)
	n.setAndBreakSave("Check Local", nagiosOk)
	n.runAs(mirrored(nagiosOk), false, false)
	for _, mail := range n.wantMails("nothing to deliver", len(n.smtp.data)) {
		if strings.Contains(mail, "GOGIOS Report") {
			t.Errorf("report mailed without a transition of its own:\n%s", mail)
		}
	}
}

// While state.json cannot be saved, a lasting CRITICAL of this node's own check
// shows the same change with a new epoch in every run. Only a report from a
// federated instance makes that a new one, so it is mailed once.
func TestStaleStateMailsOnce(t *testing.T) {
	n := newTestNode(t, map[string]check{"Check A": {}})
	stale, err := os.ReadFile(n.path("state.json"))
	n.must(err)
	n.age(pastWindow)
	n.set("Check A", nagiosCritical)
	n.run()
	n.wantOneMail("failed", change("Check A", nagiosOk, nagiosCritical))
	for range 2 {
		n.must(os.WriteFile(n.path("state.json"), stale, 0o644))
		nextSecond()
		n.age(pastWindow)
		n.run()
		n.wantMails("lasting", 0)
	}
}

// An unreadable notify_state.json is left alone and reported once, not in
// every run. Transitions are kept in the substitute meanwhile, even if their
// mail fails and the check recovers. Once the file can be read again, its own
// pending changes and the new ones are all mailed, each once.
func TestUnreadableNotifyState(t *testing.T) {
	n := newTestNode(t, map[string]check{"Check A": {}, "Check B": {}, "Check C": {}})
	for _, status := range []nagiosCode{nagiosCritical, nagiosOk} {
		n.set("Check A", status)
		n.run()
	}
	n.blockRead(notifyStateFile)
	n.set("Check C", nagiosCritical)
	n.run()
	mail := n.wantReportAndError("unreadable")
	if !strings.Contains(mail, change("Check C", nagiosOk, nagiosCritical)) {
		t.Errorf("the new CRITICAL is not in the mail:\n%s", mail)
	}
	n.wantBlocked(notifyStateFile)

	n.age(pastWindow)
	n.smtp.down.Store(true)
	for _, status := range []nagiosCode{nagiosCritical, nagiosOk} {
		n.set("Check B", status)
		n.run()
	}
	n.smtp.down.Store(false)
	n.wantBlocked(notifyStateFile)

	n.unblock(notifyStateFile)
	n.age(pastWindow)
	n.run()
	mail = n.wantOneMail("readable again",
		change("Check A", nagiosOk, nagiosCritical), change("Check A", nagiosCritical, nagiosOk),
		change("Check B", nagiosOk, nagiosCritical), change("Check B", nagiosCritical, nagiosOk))
	if strings.Contains(mail, "->CRITICAL: Check C") {
		t.Errorf("Check C is mailed twice:\n%s", mail)
	}
	if _, err := os.Lstat(n.path(notifySubstituteFile)); !os.IsNotExist(err) {
		t.Errorf("the substitute is still there: %v", err)
	}
	n.wantNoRepeat()
}

// While the file stays unreadable, runs go on as usual with the substitute: a
// lasting CRITICAL is mailed once, a new one after the window, and a change
// in the first run after the fault is compared with the substitute.
func TestLastingUnreadableNotifyState(t *testing.T) {
	n := newTestNode(t, map[string]check{"Check A": {}, "Check B": {}})
	prom := n.withPrometheus()
	n.age(pastWindow) // only the mails sent meanwhile start a new window
	n.blockRead(notifyStateFile)
	prom.fire("warning", "critical")
	n.set("Check A", nagiosCritical)
	n.run()
	n.wantReportAndError("unreadable")
	for range 2 {
		nextSecond()
		n.run()
		n.wantMails("nothing new", 0)
		n.age(pastWindow)
	}
	n.set("Check A", nagiosOk)
	n.run()
	n.wantOneMail("recovery", change("Check A", nagiosCritical, nagiosOk))
	n.set("Check A", nagiosCritical)
	n.run()
	n.wantMails("inside the window", 0)

	n.unblock(notifyStateFile)
	n.set("Check A", nagiosOk)
	n.run()
	n.wantMails("readable, inside the window", 0)
	n.age(pastWindow)
	n.run()
	mail := n.wantOneMail("after the window", change("Check A", nagiosOk, nagiosCritical), change("Check A", nagiosCritical, nagiosOk))
	if strings.Contains(mail, "->CRITICAL: Prometheus: Disk") {
		t.Errorf("the lasting alert is mailed again:\n%s", mail)
	}
	n.wantNoRepeat()
}

// A run that dies after it merged the substitute, but before it removed it,
// must not make the changes pending twice.
func TestSubstituteMergedTwice(t *testing.T) {
	n := newTestNode(t, map[string]check{"Check A": {}})
	n.blockRead(notifyStateFile)
	n.smtp.down.Store(true)
	n.set("Check A", nagiosCritical)
	n.run()
	n.smtp.down.Store(false)
	substitute, err := os.ReadFile(n.path(notifySubstituteFile))
	n.must(err)
	n.unblock(notifyStateFile)
	n.run() // merges it, inside the window
	n.must(os.WriteFile(n.path(notifySubstituteFile), substitute, 0o644))
	n.run()
	n.wantMails("inside the window", 0)
	n.age(pastWindow)
	n.run()
	n.wantOneMail("after the window", change("Check A", nagiosOk, nagiosCritical))
	n.wantNoRepeat()
}

// With the substitute unreadable too, nothing can be saved: both files are
// left alone and a new transition is mailed at once. If that fails, the next
// run tries again.
func TestUnreadableNotifyStateAndSubstitute(t *testing.T) {
	n := newTestNode(t, map[string]check{"Check A": {}})
	n.blockRead(notifyStateFile)
	n.blockRead(notifySubstituteFile)
	n.smtp.down.Store(true)
	n.set("Check A", nagiosCritical)
	n.run()
	n.smtp.down.Store(false)
	n.run()
	if mails := strings.Join(n.wantMails("retry", len(n.smtp.data)), ""); !strings.Contains(mails, change("Check A", nagiosOk, nagiosCritical)) {
		t.Errorf("the transition is not mailed: %q", mails)
	}
	n.wantBlocked(notifyStateFile)
	n.wantBlocked(notifySubstituteFile)
}

// A corrupt notify_state.json is moved aside, never over an earlier one, and
// reported. The run goes on with an empty state, so a new CRITICAL is mailed.
func TestCorruptNotifyStateSetAside(t *testing.T) {
	n := newTestNode(t, map[string]check{"Check A": {}})
	contents := []string{`{"LastNotifyEpoch":`, "", `{"LastNotifyEpoch":1,"Pending":[]}`, `{"LastNotifyEpoch":`}
	for i, content := range contents {
		n.must(os.WriteFile(n.path(notifyStateFile), []byte(content), 0o644))
		status := nagiosCritical
		if i%2 == 1 {
			status = nagiosOk
		}
		n.set("Check A", status)
		n.run()
		mail := n.wantReportAndError(fmt.Sprintf("corrupt file %d", i))
		if !strings.Contains(mail, "->"+status.Str()+": Check A") {
			t.Errorf("the transition is not in the mail:\n%s", mail)
		}
	}

	aside, err := filepath.Glob(n.path(notifyStateFile) + ".corrupt.*")
	n.must(err)
	got := make(map[string]int)
	for _, file := range aside {
		data, err := os.ReadFile(file)
		n.must(err)
		got[string(data)]++
	}
	if len(aside) != len(contents) || got[contents[0]] != 2 || got[contents[1]] != 1 || got[contents[2]] != 1 {
		t.Errorf("set aside %d files with the contents %v, want all of %q", len(aside), got, contents)
	}
	n.wantNoRepeat()
}

// A valid file with null in the place of its maps must not crash the run.
func TestNullNotifyState(t *testing.T) {
	n := newTestNode(t, map[string]check{"Check A": {}})
	n.must(os.WriteFile(n.path(notifyStateFile), []byte(`{"CheckStates":null,"Pending":null,"Handled":null}`), 0o644))
	n.set("Check A", nagiosCritical)
	n.run()
	n.wantOneMail("null maps", change("Check A", nagiosOk, nagiosCritical))
	n.wantNoRepeat()
}
