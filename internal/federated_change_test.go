package internal

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests cover what the previous status and epoch in the report of a
// federated instance prove about the time between two polls.

// remoteEpoch is the base of the epochs in the reports. It is not stale.
var remoteEpoch = time.Now().Add(-10 * time.Minute).Unix()

// remote makes r report the check "Remote", which ran n seconds after
// remoteEpoch, with its status in the run before and in that run.
func (r *testResponse) remote(prev, status nagiosCode, n int64) { r.remoteWith(prev, status, n, "") }

// remoteWith is remote with more JSON fields, each with a leading comma.
func (r *testResponse) remoteWith(prev, status nagiosCode, n int64, fields string) {
	r.body.Store(fmt.Sprintf(`{"Remote":{"Status":%d,"PrevStatus":%d,"Epoch":%d,"Output":"seen"%s}}`, status, prev, remoteEpoch+n, fields))
}

// newPoller returns a node that has polled an instance that reports "Remote"
// as OK. The last mail was inWindow ago.
func newPoller(t *testing.T, intervalS int) (*testNode, *testResponse) {
	t.Helper()
	n := newTestNode(t, map[string]check{"Check A": {}})
	n.conf.MinNotifyIntervalS = intervalS
	remote := newTestResponse(t)
	n.conf.Federated = []string{remote.url}
	remote.remote(nagiosOk, nagiosOk, 0)
	n.run()
	n.wantMails("setup", 0)
	return n, remote
}

// poll is a run that must send exactly one mail, after the window if there is
// one. In that case, a second run polls the same report again. It returns
// the transitions of "Remote" in the mail, in order.
func (n *testNode) poll(when string) []string {
	n.t.Helper()
	n.run()
	if n.conf.MinNotifyIntervalS > 0 {
		n.wantMails(when+", inside the window", 0)
		n.age(pastWindow)
		n.run()
	}
	return remoteTransitions(n.wantMails(when, 1)[0])
}

// remoteTransitions returns every "<from>-><to>" of "Remote" in mail.
func remoteTransitions(mail string) []string {
	var transitions []string
	for line := range strings.Lines(mail) {
		if before, _, ok := strings.Cut(line, ": Remote: "); ok && strings.Contains(before, "->") {
			transitions = append(transitions, before[strings.LastIndex(before, " ")+1:])
		}
	}
	return transitions
}

// wantQuiet polls the same report for several windows without a mail.
func (n *testNode) wantQuiet(when string) {
	n.t.Helper()
	for range 3 {
		n.age(pastWindow)
		n.run()
		n.wantMails(when, 0)
	}
}

func wantTransitions(t *testing.T, when string, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("%s: transitions %v in the mail, want %v", when, got, want)
	}
}

// A check that failed and recovered between two polls, and one that recovered
// and failed again, are each mailed exactly once, although the status is the
// one of the last poll. Repeats of a report and later ones without a change
// are not mailed, whatever their epoch is.
func TestFederatedChangeBetweenPolls(t *testing.T) {
	for _, intervalS := range []int{0, testWindowS} {
		t.Run(fmt.Sprintf("interval %d", intervalS), func(t *testing.T) {
			n, remote := newPoller(t, intervalS)
			remote.remote(nagiosCritical, nagiosOk, 10)
			wantTransitions(t, "failed and recovered", n.poll("failed and recovered"), "OK->CRITICAL", "CRITICAL->OK")
			n.wantQuiet("same report")
			remote.remote(nagiosOk, nagiosOk, 20)
			n.wantQuiet("still OK")
			remote.remote(nagiosCritical, nagiosOk, 30)
			n.recordMail(0)
			wantTransitions(t, "once more", n.poll("once more"), "OK->CRITICAL", "CRITICAL->OK")

			remote.remote(nagiosOk, nagiosCritical, 40)
			n.recordMail(0)
			wantTransitions(t, "failed", n.poll("failed"), "OK->CRITICAL")
			n.wantQuiet("same CRITICAL report")
			remote.remote(nagiosOk, nagiosCritical, 50)
			n.recordMail(0)
			wantTransitions(t, "failed again", n.poll("failed again"), "CRITICAL->OK", "OK->CRITICAL")
			n.wantQuiet("same second report")
			for i := range int64(3) {
				remote.remote(nagiosCritical, nagiosCritical, 60+i)
				n.wantQuiet("lasting CRITICAL with a new epoch")
			}
		})
	}
}

// Only what the last poll and the new report prove is recorded. A previous
// status of UNKNOWN can also mean that the instance had none (e.g. it lost
// its state), so it does not prove that the check became UNKNOWN.
func TestFederatedReportProvesNoMore(t *testing.T) {
	tests := []struct {
		polled, prev, status nagiosCode
		want                 []string // with the one that the report shows as changed
	}{
		{nagiosOk, nagiosCritical, nagiosWarning, []string{"OK->CRITICAL", "CRITICAL->WARNING"}},
		{nagiosCritical, nagiosOk, nagiosWarning, []string{"CRITICAL->OK", "OK->WARNING"}},
		{nagiosCritical, nagiosWarning, nagiosOk, []string{"CRITICAL->WARNING", "WARNING->OK"}},
		{nagiosCritical, nagiosWarning, nagiosCritical, []string{"CRITICAL->WARNING", "WARNING->CRITICAL"}},
		{nagiosWarning, nagiosOk, nagiosCritical, []string{"OK->CRITICAL"}},
		{nagiosCritical, nagiosUnknown, nagiosCritical, []string{"UNKNOWN->CRITICAL"}},
		{nagiosCritical, nagiosUnknown, nagiosOk, []string{"CRITICAL->OK", "UNKNOWN->OK"}},
		{nagiosOk, nagiosUnknown, nagiosCritical, []string{"OK->CRITICAL", "UNKNOWN->CRITICAL"}},
		{nagiosOk, nagiosWarning, nagiosOk, nil},
		{nagiosOk, nagiosUnknown, nagiosOk, nil},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s then %s->%s", tt.polled.Str(), tt.prev.Str(), tt.status.Str()), func(t *testing.T) {
			n, remote := newPoller(t, 0)
			remote.remote(tt.polled, tt.polled, 10)
			n.run()
			_ = n.wantMails("setup", len(n.smtp.data))
			remote.remote(tt.prev, tt.status, 20)
			if tt.want == nil {
				n.wantQuiet("no CRITICAL")
				return
			}
			wantTransitions(t, "report", n.poll("report"), tt.want...)
			n.wantQuiet("same report")
		})
	}
}

// A real instance publishes a new epoch in every run while its checks last.
// For the check of its own unreachable endpoint, PrevStatus is UNKNOWN in
// every run as well, since newState drops that check on every load.
func TestFederatedEpochWithoutChange(t *testing.T) {
	instance := newTestNode(t, map[string]check{"Plain": {}, "Interval": {RunInterval: 3600}})
	instance.conf.SMTPDisable = true
	instance.conf.Federated = []string{"http://127.0.0.1:1/nested"}
	srv := httptest.NewServer(http.FileServer(http.Dir(instance.dir)))
	defer srv.Close()
	n := newTestNode(t, map[string]check{"Check A": {}})
	n.conf.Federated = []string{srv.URL + "/state.json"}
	n.age(pastWindow)
	instance.set("Plain", nagiosCritical)
	instance.run()
	n.run()
	n.wantOneMail("failed", "OK->CRITICAL: Plain:", "UNKNOWN->CRITICAL: Federated endpoint http://127.0.0.1:1/nested:")
	for range 3 {
		nextSecond()
		instance.run()
		n.age(pastWindow)
		n.run()
		n.wantMails("lasting", 0)
	}
	instance.set("Plain", nagiosOk)
	nextSecond()
	instance.run()
	n.age(pastWindow)
	n.run()
	n.wantOneMail("recovered", "CRITICAL->OK: Plain:")
}

// The alerts of an older instance can change within every run, so their
// previous status proves nothing either. (With the other Prometheus checks of
// a real instance, merging them fails because of duplicate names.)
func TestFederatedAlertWithoutChange(t *testing.T) {
	n, remote := newPoller(t, testWindowS)
	n.withPrometheus() // clears the remote alert before each poll
	alert := func(i int64) {
		remote.body.Store(fmt.Sprintf(`{"Prometheus: Remote":{"Status":2,"PrevStatus":1,"Epoch":%d,"Output":"o"}}`, time.Now().Unix()+i))
	}
	n.age(pastWindow)
	alert(0)
	n.run()
	n.wantOneMail("first", "WARNING->CRITICAL: Prometheus: Remote:")
	for i := range int64(3) {
		alert(i + 1)
		n.age(pastWindow)
		n.run()
		n.wantMails("lasting", 0)
	}
}

// A CRITICAL that was muted on the federated instance (PrevHidden) is no
// news, like its recovery in any other report. One that was not muted is.
func TestFederatedChangeMutedOnInstance(t *testing.T) {
	n, remote := newPoller(t, 0)
	remote.remoteWith(nagiosCritical, nagiosOk, 10, `,"PrevHidden":true`)
	n.wantQuiet("muted")
	remote.remote(nagiosCritical, nagiosOk, 20)
	wantTransitions(t, "not muted", n.poll("not muted"), "OK->CRITICAL", "CRITICAL->OK")
	n.wantQuiet("same report")
}

// A notify_state.json of v1.7.1 (no handled statuses) or of a version before
// the handled changes does not say which report was handled. The last one is
// in state.json: it is not mailed again, but a newer change is.
func TestFederatedChangeAfterUpgrade(t *testing.T) {
	for name, handled := range map[string]string{
		"v1.7.1":  "",
		"1b62d22": `,"Handled":{"Check A":{"Status":0},"Remote":{"Status":2}}`,
	} {
		t.Run(name, func(t *testing.T) {
			n, remote := newPoller(t, testWindowS)
			remote.remote(nagiosOk, nagiosCritical, 10)
			wantTransitions(t, "before the upgrade", n.poll("before the upgrade"), "OK->CRITICAL")
			old := fmt.Sprintf(`{"LastNotifyEpoch":%d,"CheckStates":{"Remote":2}%s}`, time.Now().Add(-pastWindow).Unix(), handled)
			n.must(os.WriteFile(n.path(notifyStateFile), []byte(old), 0o644))
			n.wantQuiet("same report after the upgrade")

			n.must(os.WriteFile(n.path(notifyStateFile), []byte(old), 0o644))
			remote.remote(nagiosOk, nagiosCritical, 20)
			n.run()
			got := remoteTransitions(n.wantMails("newer change in the first run", 1)[0])
			wantTransitions(t, "newer change", got, "CRITICAL->OK", "OK->CRITICAL")
			n.wantQuiet("same report again")
		})
	}
}

// When saving fails, a change between two polls is mailed at once, inside the
// window, and state.json keeps the report from before it. If the mail fails as
// well, the next poll of the same report finds the change again.
func TestFederatedChangeWithFailedSave(t *testing.T) {
	for _, mailFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("mail fails=%v", mailFails), func(t *testing.T) {
			n, remote := newPoller(t, testWindowS)
			n.smtp.down.Store(mailFails)
			n.setAndBreakSave("Check A", nagiosOk)
			remote.remote(nagiosCritical, nagiosOk, 10)
			n.run()
			n.smtp.down.Store(false)
			if !mailFails {
				got := remoteTransitions(n.wantReportAndError("save failed"))
				wantTransitions(t, "save failed", got, "OK->CRITICAL", "CRITICAL->OK")
			}
			s, err := newState(n.conf)
			n.must(err)
			if cs := s.previous["Remote"]; cs.PrevStatus != nagiosOk {
				t.Errorf("state.json advanced past the change: %+v", cs)
			}

			n.unblock(notifyStateFile)
			n.set("Check A", nagiosOk)
			if mailFails {
				wantTransitions(t, "saved", n.poll("saved"), "OK->CRITICAL", "CRITICAL->OK")
			} else {
				remote.remote(nagiosOk, nagiosOk, 20)
			}
			n.wantQuiet("after the fault")
		})
	}
}

// After an outage of the endpoint, the report from before it is a repeat, and
// a newer change is not.
func TestFederatedChangeAcrossOutage(t *testing.T) {
	n, remote := newPoller(t, 0)
	remote.remote(nagiosOk, nagiosCritical, 10)
	wantTransitions(t, "failed", n.poll("failed"), "OK->CRITICAL")
	for _, tt := range []struct {
		epoch int64
		want  []string
	}{
		{10, nil},
		{20, []string{"CRITICAL->OK", "OK->CRITICAL"}},
	} {
		remote.body.Store("unreachable")
		wantTransitions(t, "outage", n.poll("outage"))
		n.wantQuiet("lasting outage")
		remote.remote(nagiosOk, nagiosCritical, tt.epoch)
		n.run()
		mail := n.wantOneMail("back", "CRITICAL->OK: Federated endpoint "+remote.url)
		pending, _, _ := strings.Cut(mail, "This is the recent Gogios report!")
		if got := remoteTransitions(pending); len(tt.want) == 0 && len(got) > 0 {
			t.Errorf("repeated report: transitions %v are pending", got)
		}
		if len(tt.want) > 0 {
			wantTransitions(t, "newer change", remoteTransitions(mail), tt.want...)
		}
		n.wantQuiet("after the outage")
	}
}

// A passive node does not mail what a mirrored report proves. When it takes
// over, the report that it mirrored last is a repeat, even if the mirror left
// out the previous status (as for a stale check). A newer change is mailed.
func TestFederatedChangeAfterTakeover(t *testing.T) {
	for _, prev := range []nagiosCode{nagiosOk, nagiosCritical} {
		t.Run("mirrored "+prev.Str()+"->CRITICAL", func(t *testing.T) {
			n, remote := newPoller(t, 0)
			remote.remote(nagiosOk, nagiosCritical, 10)
			n.runAs(passiveDecision(map[string]checkState{
				"Remote": {Status: nagiosCritical, PrevStatus: prev, Epoch: remoteEpoch + 10},
			}), false, false)
			n.wantMails("passive", 0)
			n.run()
			n.wantQuiet("same report after the takeover")
			remote.remote(nagiosOk, nagiosCritical, 20)
			wantTransitions(t, "newer change", n.poll("newer change"), "CRITICAL->OK", "OK->CRITICAL")
		})
	}
}

// A federated check that is CRITICAL when it is first seen is new, even if
// its instance reports no change. It is mailed once.
func TestNewFederatedCriticalMailed(t *testing.T) {
	n := newTestNode(t, map[string]check{"Check A": {}})
	remote := newTestResponse(t)
	n.conf.Federated = []string{remote.url}
	remote.remote(nagiosCritical, nagiosCritical, 10)
	wantTransitions(t, "first poll", n.poll("first poll"), "UNKNOWN->CRITICAL")
	remote.remote(nagiosCritical, nagiosCritical, 20)
	n.wantQuiet("still CRITICAL")
	if matches, _ := filepath.Glob(n.path("*.stamp")); len(matches) > 0 {
		t.Errorf("unexpected faults: %v", matches)
	}
}
