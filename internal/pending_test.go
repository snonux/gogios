package internal

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// These tests drive whole runs (runElected) against real state files, shell
// plugins and a local SMTP server, since the bug they cover (a CRITICAL
// transition dropped by the minimum interval) only shows across runs. Time
// passes by moving LastNotifyEpoch back (see age).

const (
	testWindowS = 3600 // MinNotifyIntervalS of the test nodes
	inWindow    = 10 * time.Minute
	pastWindow  = 2 * time.Hour
)

// testNode is one Gogios installation.
type testNode struct {
	t    *testing.T
	conf config
	dir  string
	smtp *testMTA
}

// newTestNode returns a node with the given checks, all OK in a first run,
// whose last mail was sent inWindow ago.
func newTestNode(t *testing.T, checks map[string]check) *testNode {
	t.Helper()
	dir := t.TempDir()
	mta := newTestMTA(t)
	n := &testNode{t: t, dir: dir, smtp: mta, conf: config{
		hostname:                      passiveHost,
		EmailFrom:                     "from@example.org",
		EmailTo:                       "to@example.org",
		SMTPServer:                    mta.addr,
		StateDir:                      dir,
		HTMLStatusFile:                filepath.Join(dir, "index.html"),
		StaleThreshold:                3600,
		CheckTimeoutS:                 10,
		CheckConcurrency:              4,
		MinNotifyIntervalS:            testWindowS,
		PrometheusOnlyIfNotExistsMaxS: 86400,
		Checks:                        make(map[string]check),
	}}
	for name, chk := range checks {
		chk.Plugin, chk.Args = "/bin/sh", []string{n.plugin(name)}
		n.conf.Checks[name] = chk
		n.set(name, nagiosOk)
	}
	n.run()
	n.wantMails("setup", 0)
	n.recordMail(inWindow)
	return n
}

func (n *testNode) plugin(name string) string { return filepath.Join(n.dir, name+".sh") }

// set makes the check report status from now on, with the output
// "<name> is <status>".
func (n *testNode) set(name string, status nagiosCode) {
	n.t.Helper()
	script := fmt.Sprintf("echo '%s is %s'\nexit %d\n", name, status.Str(), status)
	if err := os.WriteFile(n.plugin(name), []byte(script), 0o644); err != nil {
		n.t.Fatal(err)
	}
}

// run is one plain run as the active node.
func (n *testNode) run() { n.runAs(peerDecision{Active: true}, false, false) }

func (n *testNode) runAs(decision peerDecision, renotify, force bool) {
	n.t.Helper()
	runElected(context.Background(), n.conf, decision, renotify, force)
}

// notifyState loads the node's notification state like a run does.
func (n *testNode) notifyState() notifyState {
	n.t.Helper()
	ns, err := newNotifyState(n.dir)
	if err != nil {
		n.t.Fatal(err)
	}
	return ns
}

// recordMail makes it look as if a mail with the current state was sent ago.
func (n *testNode) recordMail(ago time.Duration) {
	n.t.Helper()
	s, err := newState(n.conf)
	if err != nil {
		n.t.Fatal(err)
	}
	ns := n.notifyState()
	if err := ns.recordNotification(s); err != nil {
		n.t.Fatal(err)
	}
	n.age(ago)
}

// age lets d pass since the last mail, as recorded in notify_state.json and
// its substitute, whichever of them can be read.
func (n *testNode) age(d time.Duration) {
	n.t.Helper()
	for _, name := range []string{notifyStateFile, notifySubstituteFile} {
		data, err := os.ReadFile(n.path(name))
		if err != nil {
			continue
		}
		fields := make(map[string]json.RawMessage)
		n.must(json.Unmarshal(data, &fields))
		var last int64
		n.must(json.Unmarshal(fields["LastNotifyEpoch"], &last))
		fields["LastNotifyEpoch"] = fmt.Appendf(nil, "%d", last-int64(d/time.Second))
		data, err = json.Marshal(fields)
		n.must(err)
		n.must(os.WriteFile(n.path(name), data, 0o644))
	}
}

// wantMails fails unless exactly want mails were accepted since the last
// call, and returns them.
func (n *testNode) wantMails(when string, want int) []string {
	n.t.Helper()
	var mails []string
	for len(n.smtp.data) > 0 {
		mails = append(mails, <-n.smtp.data)
	}
	if len(mails) != want {
		n.t.Fatalf("%s: got %d mails, want %d: %q", when, len(mails), want, mails)
	}
	return mails
}

// wantOneMail is wantMails for one mail that contains every string in texts.
func (n *testNode) wantOneMail(when string, texts ...string) string {
	n.t.Helper()
	mail := n.wantMails(when, 1)[0]
	for _, text := range texts {
		if strings.Count(mail, text) != 1 {
			n.t.Fatalf("%s: want %q exactly once in the mail:\n%s", when, text, mail)
		}
	}
	return mail
}

// wantNoRepeat fails if anything is mailed again, at once or after the window.
func (n *testNode) wantNoRepeat() {
	n.t.Helper()
	n.run()
	n.wantMails("run after the mail", 0)
	n.age(pastWindow)
	n.run()
	n.wantMails("run after the next window", 0)
}

// hasCriticalChange reports whether the last run brought a transition that
// recordPending makes pending, if the previous status was handled.
func (s state) hasCriticalChange(conf config) bool {
	for name, cs := range s.checks {
		prev := handledStatus{Status: cs.PrevStatus, Hidden: cs.PrevHidden}
		if _, news := prev.next(name, cs, conf); news {
			return true
		}
	}
	return false
}

// newNotifyState reads notify_state.json in stateDir without the handling of
// broken files in loadNotifyState.
func newNotifyState(stateDir string) (notifyState, error) {
	return readNotifyState(filepath.Join(stateDir, notifyStateFile))
}

// testMTA accepts any number of mails, or hangs up on every client while
// down is set.
type testMTA struct {
	addr string
	data chan string
	down atomic.Bool
}

func newTestMTA(t *testing.T) *testMTA {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	mta := &testMTA{addr: ln.Addr().String(), data: make(chan string, 100)}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			if !mta.down.Load() {
				serveSMTP(conn, mta.data)
			}
			_ = conn.Close()
		}
	}()
	return mta
}

// change is how a mail reports a transition of a test check.
func change(name string, from, to nagiosCode) string {
	return fmt.Sprintf("%s->%s: %s: %s is %s", from.Str(), to.Str(), name, name, to.Str())
}

// A CRITICAL inside the window is mailed once the window is over, once.
func TestPendingMailedAfterWindow(t *testing.T) {
	n := newTestNode(t, map[string]check{"Check A": {}})
	n.set("Check A", nagiosCritical)
	n.run()
	n.wantMails("inside the window", 0)
	n.run()
	n.wantMails("still inside the window", 0)

	n.age(pastWindow)
	n.run()
	n.wantOneMail("after the window", change("Check A", nagiosOk, nagiosCritical))
	n.wantNoRepeat()
}

// A CRITICAL that recovers inside the window is mailed as well. The mail
// names the check, which is OK by then and in no other section, and the order
// of events. A WARNING that comes and goes neither mails nor is listed.
func TestPendingQuickRecoveryMailed(t *testing.T) {
	n := newTestNode(t, map[string]check{"Check A": {}, "Check W": {}})
	for _, status := range []nagiosCode{nagiosCritical, nagiosOk} {
		n.set("Check A", status)
		n.run()
	}
	for _, status := range []nagiosCode{nagiosWarning, nagiosUnknown, nagiosOk} {
		n.set("Check W", status)
		n.run()
	}
	n.wantMails("inside the window", 0)

	n.age(pastWindow)
	n.run()
	down, up := change("Check A", nagiosOk, nagiosCritical), change("Check A", nagiosCritical, nagiosOk)
	mail := n.wantOneMail("after the window", down, up, "[C:0 W:0 U:0 ")
	if strings.Index(mail, down) > strings.Index(mail, up) {
		t.Errorf("CRITICAL listed after its recovery:\n%s", mail)
	}
	if strings.Contains(mail, "Check W") {
		t.Errorf("WARNING and UNKNOWN changes must not be listed:\n%s", mail)
	}
	n.wantNoRepeat()
}

// WARNING and UNKNOWN changes trigger no mail, not even after the window,
// but a CRITICAL in between does and then clears only itself.
func TestPendingOnlyCritical(t *testing.T) {
	n := newTestNode(t, map[string]check{"Check A": {}, "Check W": {}})
	n.set("Check A", nagiosCritical)
	n.run()
	n.set("Check W", nagiosWarning)
	n.age(pastWindow)
	n.run()
	n.wantOneMail("pending CRITICAL", change("Check A", nagiosOk, nagiosCritical))

	n.age(pastWindow)
	for _, status := range []nagiosCode{nagiosUnknown, nagiosWarning, nagiosOk} {
		n.set("Check W", status)
		n.run()
		n.wantMails("only "+status.Str()+" changed", 0)
	}
}

// A failed delivery keeps the change pending, whatever let the mail through:
// the next runs retry, even after the check has recovered.
func TestPendingSurvivesFailedSMTP(t *testing.T) {
	tests := []struct {
		name      string
		intervalS int
		age       time.Duration
		check     check
	}{
		{"batching off", 0, 0, check{}},
		{"window over", testWindowS, pastWindow, check{}},
		{"Immediate inside the window", testWindowS, 0, check{Immediate: true}},
	}
	for _, tt := range tests {
		for _, retryAt := range []nagiosCode{nagiosCritical, nagiosOk} {
			t.Run(tt.name+", "+retryAt.Str()+" at the retry", func(t *testing.T) {
				n := newTestNode(t, map[string]check{"Check A": tt.check})
				n.conf.MinNotifyIntervalS = tt.intervalS
				n.age(tt.age)
				n.smtp.down.Store(true)
				n.set("Check A", nagiosCritical)
				n.run()
				n.run() // fails as well
				n.wantMails("SMTP down", 0)

				n.smtp.down.Store(false)
				n.set("Check A", retryAt)
				n.run()
				n.wantOneMail("SMTP back", change("Check A", nagiosOk, nagiosCritical))
				n.wantNoRepeat()
			})
		}
	}
}

// The change is on disk before the delivery starts, so it also survives a
// run that dies while mailing (e.g. ended by the watchdog).
func TestPendingSavedBeforeMailing(t *testing.T) {
	n := newTestNode(t, map[string]check{"Check A": {}})
	n.age(pastWindow)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	saved := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		data, _ := os.ReadFile(filepath.Join(n.dir, notifyStateFile))
		saved <- string(data)
		_ = conn.Close()
	}()
	n.conf.SMTPServer = ln.Addr().String()
	n.set("Check A", nagiosCritical)
	n.run()
	select {
	case got := <-saved:
		if !strings.Contains(got, "Check A is CRITICAL") {
			t.Fatalf("not saved when the delivery started: %s", got)
		}
	default:
		t.Fatal("no delivery attempted")
	}
}

// -renotify and -force mails report the pending changes and clear them.
func TestPendingMailedByRenotifyAndForce(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprintf("force=%v", force), func(t *testing.T) {
			n := newTestNode(t, map[string]check{"Check A": {}, "Check W": {}})
			n.set("Check W", nagiosWarning)
			n.set("Check A", nagiosCritical)
			n.run()
			n.set("Check A", nagiosOk)
			n.run()
			n.runAs(peerDecision{Active: true}, true, false)
			n.wantMails("-renotify honours the window", 0)
			if !force {
				n.age(pastWindow)
			}
			n.runAs(peerDecision{Active: true}, !force, force)
			n.wantOneMail("renotify or force", change("Check A", nagiosOk, nagiosCritical))
			n.wantNoRepeat()
		})
	}
}

// A muted transition is never pending and bypasses nothing, not even for an
// Immediate check. Check A shows that unmuted changes are mailed meanwhile.
func TestMutedTransitionNeverPending(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "maintenance")
	n := newTestNode(t, map[string]check{
		"Check A":     {},
		"Check Muted": {OnlyIfNotExists: marker, Immediate: true},
	})
	setMarker(t, marker, true)
	n.set("Check Muted", nagiosCritical)
	n.run()
	n.wantMails("muted Immediate CRITICAL", 0)

	setMarker(t, marker, false)
	n.run() // still CRITICAL, hidden
	n.set("Check Muted", nagiosOk)
	n.set("Check A", nagiosCritical)
	n.run()
	n.wantMails("recovery from a hidden CRITICAL", 0)

	n.age(pastWindow)
	n.run()
	mail := n.wantOneMail("after the window", change("Check A", nagiosOk, nagiosCritical))
	if strings.Contains(mail, "Check Muted") {
		t.Errorf("the muted transition is in the mail:\n%s", mail)
	}
	n.wantNoRepeat()
}

// A mute that starts after the change holds it back while the check is not
// OK: it triggers no mail, is in no other mail, and is mailed after the
// unmute.
func TestPendingHeldByLaterMute(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "maintenance")
	n := newTestNode(t, map[string]check{
		"Check A":     {},
		"Check Muted": {OnlyIfNotExists: marker, Immediate: true},
	})
	n.smtp.down.Store(true)
	n.set("Check Muted", nagiosCritical)
	n.run()
	n.smtp.down.Store(false)
	setMarker(t, marker, true)
	n.age(pastWindow)
	n.run()
	n.wantMails("only a held change", 0)

	down := change("Check Muted", nagiosOk, nagiosCritical)
	n.set("Check A", nagiosCritical)
	n.run()
	if mail := n.wantOneMail("another check's change", change("Check A", nagiosOk, nagiosCritical)); strings.Contains(mail, down) {
		t.Errorf("the held change is in the mail:\n%s", mail)
	}

	setMarker(t, marker, false)
	n.run()
	n.wantOneMail("after the unmute", down)
	n.wantNoRepeat()
}

// An OK check is never muted: when a check with a pending change recovers
// during the mute, both changes are mailed then, like any recovery of a
// CRITICAL older than the mute.
func TestPendingRecoveryDuringMuteMailed(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "maintenance")
	n := newTestNode(t, map[string]check{"Check Muted": {OnlyIfNotExists: marker}})
	n.set("Check Muted", nagiosCritical)
	n.run()
	setMarker(t, marker, true)
	n.set("Check Muted", nagiosOk)
	n.run()
	n.wantMails("inside the window", 0)

	n.age(pastWindow)
	n.run()
	n.wantOneMail("after the window", change("Check Muted", nagiosOk, nagiosCritical),
		change("Check Muted", nagiosCritical, nagiosOk))
	n.wantNoRepeat()
}

// A resolved Prometheus alert disappears from the state. It counts as muted
// while the marker exists, and is mailed without the mute.
func TestPendingOfVanishedCheck(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "maintenance")
	n := newTestNode(t, nil)
	n.conf.PrometheusOnlyIfNotExists = marker
	var alerts atomic.Value
	alerts.Store(`{"labels":{"alertname":"Gone","severity":"critical"},"annotations":{"summary":"s"},"state":"firing"},`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"alerts":[%s{"labels":{"alertname":"Watchdog"},"state":"firing"}]}}`, alerts.Load())
	}))
	defer srv.Close()
	n.conf.PrometheusHosts = []string{strings.TrimPrefix(srv.URL, "http://")}
	n.conf.PrometheusTimeoutS = 5
	n.run()
	alerts.Store("")
	n.run()
	n.wantMails("inside the window", 0)

	setMarker(t, marker, true)
	n.age(pastWindow)
	n.run()
	n.wantMails("muted", 0)
	setMarker(t, marker, false)
	n.run()
	n.wantOneMail("after the unmute", "UNKNOWN->CRITICAL: Prometheus: Gone: Gone [critical]: s")
	n.wantNoRepeat()
}

// An alert that fired during a mute keeps its changed status while the
// Prometheus API is unreachable, also after the unmute. It must not become
// pending then (the overnight shutdown case).
func TestMutedTransitionNotPendingAfterUnmute(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "maintenance")
	n := newTestNode(t, map[string]check{"Check A": {}})
	n.conf.PrometheusOnlyIfNotExists = marker
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"status":"success","data":{"alerts":[
			{"labels":{"alertname":"Late","severity":"critical"},"annotations":{"summary":"s"},"state":"firing"}]}}`)
	}))
	defer srv.Close()
	n.conf.PrometheusHosts = []string{strings.TrimPrefix(srv.URL, "http://")}
	n.conf.PrometheusTimeoutS = 5
	n.age(pastWindow)
	setMarker(t, marker, true)
	n.run()
	srv.Close() // cluster off
	n.run()
	setMarker(t, marker, false)
	n.run()
	n.wantMails("unmuted, API still unreachable", 0)

	n.set("Check A", nagiosCritical)
	n.run()
	n.wantOneMail("a real change", change("Check A", nagiosOk, nagiosCritical))
	n.wantNoRepeat()
}

// passiveDecision is the election result of a passive node whose active peer
// reports sharedChecks.
func passiveDecision(shared map[string]checkState) peerDecision {
	return peerDecision{Peer: peerSnapshot{LastUpdated: time.Now(), ChecksActive: true, Checks: shared}}
}

// A passive node keeps and mails the pending changes of its own Local checks
// and none of the mirrored checks, Immediate or not.
func TestPendingPassiveNode(t *testing.T) {
	now := time.Now().Unix()
	mirrored := func(prev nagiosCode) peerDecision {
		return passiveDecision(map[string]checkState{
			"Check Shared": {Status: nagiosCritical, PrevStatus: prev, Epoch: now, Output: "mirrored"},
		})
	}
	n := newTestNode(t, map[string]check{"Check Local": {Local: true}, "Check Shared": {Immediate: true}})
	n.runAs(mirrored(nagiosOk), false, false)
	n.age(pastWindow)
	n.runAs(mirrored(nagiosCritical), false, false)
	n.wantMails("mirrored CRITICAL", 0)

	n.recordMail(inWindow)
	for _, status := range []nagiosCode{nagiosCritical, nagiosOk} {
		n.set("Check Local", status)
		n.runAs(mirrored(nagiosCritical), false, false)
	}
	n.wantMails("inside the window", 0)

	n.age(pastWindow)
	n.runAs(mirrored(nagiosCritical), false, false)
	mail := n.wantOneMail("after the window", change("Check Local", nagiosOk, nagiosCritical))
	if strings.Contains(mail, "->CRITICAL: Check Shared") {
		t.Errorf("the peer's change is in the mail:\n%s", mail)
	}
	n.age(pastWindow)
	n.runAs(mirrored(nagiosCritical), false, false)
	n.wantMails("after the mail", 0)
}

// A node that turns passive stays responsible for the transitions it recorded
// while it was active, of shared checks as well as of its Local ones. It mails
// them while it is passive, and not again after that.
func TestPendingMailedWhilePassive(t *testing.T) {
	n := newTestNode(t, map[string]check{"Check Local": {Local: true}, "Check Shared": {}})
	n.set("Check Shared", nagiosCritical)
	n.set("Check Local", nagiosCritical)
	n.run()
	passive := func() peerDecision {
		return passiveDecision(map[string]checkState{"Check Shared": {Epoch: time.Now().Unix()}})
	}
	n.runAs(passive(), false, false)
	n.wantMails("passive, inside the window", 0)

	n.age(pastWindow)
	n.runAs(passive(), false, false)
	shared, local := change("Check Shared", nagiosOk, nagiosCritical), change("Check Local", nagiosOk, nagiosCritical)
	n.wantOneMail("passive, after the window", shared, local)
	n.age(pastWindow)
	n.runAs(passive(), false, false)
	n.wantMails("passive, nothing new", 0)
	n.runAs(passive(), false, true)
	if mail := n.wantMails("passive with -force", 1)[0]; strings.Contains(mail, shared) || strings.Contains(mail, local) {
		t.Errorf("a mailed change is in the mail again:\n%s", mail)
	}

	n.set("Check Shared", nagiosOk)
	n.age(pastWindow)
	n.run()
	n.wantMails("active again", 0)
	n.wantNoRepeat()
}

// Only an Immediate check's transition into CRITICAL bypasses the window:
// not its recovery, its WARNING, or another check's CRITICAL.
func TestImmediateBypassesWindow(t *testing.T) {
	n := newTestNode(t, map[string]check{"Check A": {}, "Check Now": {Immediate: true}})
	n.set("Check A", nagiosCritical)
	n.run()
	n.wantMails("not Immediate", 0)
	n.set("Check Now", nagiosWarning)
	n.run()
	n.wantMails("Immediate, WARNING", 0)
	n.set("Check Now", nagiosCritical)
	n.run()
	n.wantOneMail("Immediate, CRITICAL", change("Check Now", nagiosWarning, nagiosCritical),
		change("Check A", nagiosOk, nagiosCritical))

	n.set("Check Now", nagiosOk)
	n.run()
	n.run()
	n.wantMails("Immediate, recovery", 0)
	n.age(pastWindow)
	n.run()
	mail := n.wantOneMail("recovery after the window", change("Check Now", nagiosCritical, nagiosOk))
	if strings.Contains(mail, "->CRITICAL") {
		t.Errorf("a mailed CRITICAL is in the mail again:\n%s", mail)
	}
	n.wantNoRepeat()
}

// A passive node's Immediate Local check bypasses the window as well.
func TestImmediateLocalOnPassiveNode(t *testing.T) {
	n := newTestNode(t, map[string]check{"Check Local": {Local: true, Immediate: true}})
	n.set("Check Local", nagiosCritical)
	n.runAs(passiveDecision(nil), false, false)
	n.wantOneMail("passive", change("Check Local", nagiosOk, nagiosCritical))
	n.runAs(passiveDecision(nil), false, false)
	n.wantMails("unchanged", 0)
}

// The config key is "Immediate".
func TestImmediateConfigKey(t *testing.T) {
	var conf config
	if err := json.Unmarshal([]byte(`{"Checks":{"A":{"Immediate":true},"B":{}}}`), &conf); err != nil {
		t.Fatal(err)
	}
	if !conf.Checks["A"].Immediate || conf.Checks["B"].Immediate {
		t.Fatalf("got %+v", conf.Checks)
	}
}

// A state file from before the pending changes still loads and keeps its
// last-mail time; changes become pending on top of it.
func TestPendingWithOldStateFile(t *testing.T) {
	n := newTestNode(t, map[string]check{"Check A": {}})
	old := fmt.Sprintf(`{"LastNotifyEpoch":%d,"CheckStates":{"Check A":0}}`, time.Now().Add(-inWindow).Unix())
	if err := os.WriteFile(filepath.Join(n.dir, notifyStateFile), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, status := range []nagiosCode{nagiosCritical, nagiosOk} {
		n.set("Check A", status)
		n.run()
	}
	n.wantMails("inside the old file's window", 0)
	n.age(pastWindow)
	n.run()
	n.wantOneMail("after the window", change("Check A", nagiosOk, nagiosCritical))
	n.wantNoRepeat()
}

// A check can show the same transition for several runs: a federated
// instance that stopped updating, or a Prometheus alert while the API is
// unreachable. It is mailed once, with and without batching.
func TestRepeatedTransitionMailedOnce(t *testing.T) {
	frozen := fmt.Sprintf(`{"Remote A":{"Status":2,"PrevStatus":0,"Epoch":%d,"Output":"down"}}`, time.Now().Unix())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, frozen)
	}))
	defer srv.Close()
	for _, intervalS := range []int{0, testWindowS} {
		t.Run(fmt.Sprintf("interval %d", intervalS), func(t *testing.T) {
			n := newTestNode(t, map[string]check{"Check W": {}})
			n.conf.MinNotifyIntervalS = intervalS
			n.conf.Federated = []string{srv.URL}
			if intervalS > 0 {
				n.run()
				n.run()
				n.wantMails("inside the window", 0)
				n.age(pastWindow)
			}
			n.run()
			n.wantOneMail("first mail", "OK->CRITICAL: Remote A: down")
			n.run()
			n.wantMails("run after the mail", 0)
			n.age(pastWindow)
			n.set("Check W", nagiosWarning) // hasChanges alone must not let it through
			n.run()
			n.wantMails("run after the next window", 0)
		})
	}
}
