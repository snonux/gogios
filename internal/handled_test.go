package internal

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// These tests cover which status changes count as transitions (the status at
// the end of a run compared with the last handled one) and which node mails
// them after a role change.

// nextSecond waits until the clock shows another second, for results whose
// epoch must differ from the ones before.
func nextSecond() { time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second))) }

// testResponse is an HTTP server whose response body can be changed.
type testResponse struct {
	url  string
	body atomic.Value
}

func newTestResponse(t *testing.T) *testResponse {
	t.Helper()
	r := &testResponse{}
	r.body.Store("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, r.body.Load())
	}))
	t.Cleanup(srv.Close)
	r.url = srv.URL
	return r
}

// fire makes the Prometheus API report the Watchdog and one alert named
// "Disk" per severity, in this order.
func (r *testResponse) fire(severities ...string) {
	var sb strings.Builder
	for _, severity := range severities {
		fmt.Fprintf(&sb, `{"labels":{"alertname":"Disk","severity":"%s"},"annotations":{"summary":"s"},"state":"firing"},`, severity)
	}
	r.body.Store(fmt.Sprintf(`{"status":"success","data":{"alerts":[%s{"labels":{"alertname":"Watchdog"},"state":"firing"}]}}`, sb.String()))
}

// withPrometheus makes n query a Prometheus API without alerts.
func (n *testNode) withPrometheus() *testResponse {
	n.t.Helper()
	prom := newTestResponse(n.t)
	prom.fire()
	n.conf.PrometheusHosts = []string{strings.TrimPrefix(prom.url, "http://")}
	n.conf.PrometheusTimeoutS = 5
	n.run()
	return prom
}

// published returns the checks in n's JSON report, as its peer sees them.
func (n *testNode) published() map[string]checkState {
	n.t.Helper()
	f, err := os.Open(jsonReportPath(n.conf.HTMLStatusFile))
	if err != nil {
		n.t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	report, err := decodePeerReport(f)
	if err != nil {
		n.t.Fatal(err)
	}
	return checksFromSections(report.Sections)
}

// mirror is one run of n as the passive peer of active.
func (n *testNode) mirror(active *testNode) {
	n.t.Helper()
	n.runAs(passiveDecision(active.published()), false, false)
}

// The node that saw the transition mails it, also when it has become the
// passive one and stays passive. The new checker mails it too only when it
// saw the transition itself, i.e. had not mirrored it before.
func TestRoleChangeDeliversPending(t *testing.T) {
	for _, recovered := range []bool{false, true} {
		for _, mirrored := range []bool{false, true} {
			t.Run(fmt.Sprintf("recovered=%v mirrored=%v", recovered, mirrored), func(t *testing.T) {
				testRoleChange(t, recovered, mirrored)
			})
		}
	}
}

// testRoleChange is one case of TestRoleChangeDeliversPending: Shared fails
// (and recovers) on the old checker, and the taker then becomes active for
// good, having mirrored that or not.
func testRoleChange(t *testing.T, recovered, mirrored bool) {
	old := newTestNode(t, map[string]check{"Shared": {}})
	taker := newTestNode(t, map[string]check{"Shared": {}})
	old.conf.hostname, taker.conf.hostname = activeHost, passiveHost
	statuses := []nagiosCode{nagiosCritical}
	if recovered {
		statuses = append(statuses, nagiosOk)
	}
	for _, status := range statuses {
		old.set("Shared", status)
		taker.set("Shared", status)
		old.run()
		if mirrored {
			taker.mirror(old)
		}
	}
	old.wantMails("inside the window", 0)

	fromTaker := 0
	if !recovered && !mirrored {
		fromTaker = 1
	}
	old.age(pastWindow)
	taker.age(pastWindow)
	taker.run()
	old.mirror(taker)
	mail := old.wantMails("old checker, passive", 1)[0]
	if !strings.Contains(mail, change("Shared", nagiosOk, nagiosCritical)) {
		t.Errorf("the mail does not name the transition:\n%s", mail)
	}
	if up := change("Shared", nagiosCritical, nagiosOk); strings.Contains(mail, up) != recovered {
		t.Errorf("recovery in the mail, want %v:\n%s", recovered, mail)
	}
	taker.wantMails("new checker", fromTaker)

	for range 2 {
		old.age(pastWindow)
		taker.age(pastWindow)
		taker.run()
		old.mirror(taker)
	}
	old.age(pastWindow)
	old.run() // active again
	old.wantMails("old checker later", 0)
	taker.wantMails("new checker later", 0)
}

// The mute rules hold for a transition that a passive node still has to mail.
func TestPassiveNodeHoldsMutedPending(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "maintenance")
	n := newTestNode(t, map[string]check{"Shared": {OnlyIfNotExists: marker, Immediate: true}})
	n.smtp.down.Store(true)
	n.set("Shared", nagiosCritical)
	n.run()
	n.smtp.down.Store(false)
	n.age(pastWindow)

	down := change("Shared", nagiosOk, nagiosCritical)
	mirrored := func() peerDecision {
		return passiveDecision(map[string]checkState{
			"Shared": {Status: nagiosCritical, PrevStatus: nagiosCritical, Epoch: time.Now().Unix()},
		})
	}
	setMarker(t, marker, true)
	n.runAs(mirrored(), false, false)
	n.wantMails("muted", 0)
	n.runAs(mirrored(), false, true)
	if mail := n.wantMails("muted, -force", 1)[0]; strings.Contains(mail, down) {
		t.Errorf("the held change is in the mail:\n%s", mail)
	}

	setMarker(t, marker, false)
	n.runAs(mirrored(), false, false)
	n.wantOneMail("after the unmute", down)
	n.age(pastWindow)
	n.runAs(mirrored(), false, false)
	n.wantMails("after the mail", 0)
}

// A node that takes over compares with the status it last mirrored, not with
// the one from when it was active itself: a failure after a mirrored recovery
// is new, a mirrored CRITICAL that lasts is not.
func TestTakeoverComparesWithMirroredStatus(t *testing.T) {
	n := newTestNode(t, map[string]check{"Shared": {}})
	mirror := func(status nagiosCode) {
		t.Helper()
		n.age(pastWindow)
		n.runAs(passiveDecision(map[string]checkState{
			"Shared": {Status: status, PrevStatus: status, Epoch: time.Now().Unix()},
		}), false, false)
		n.wantMails("mirrored "+status.Str(), 0)
	}
	n.age(pastWindow)
	n.set("Shared", nagiosCritical)
	n.run()
	n.wantOneMail("active", change("Shared", nagiosOk, nagiosCritical))

	mirror(nagiosOk)
	n.run()
	n.wantOneMail("failed again at the takeover", change("Shared", nagiosOk, nagiosCritical))

	n.set("Shared", nagiosOk)
	n.age(pastWindow)
	n.run()
	n.wantOneMail("recovered", change("Shared", nagiosCritical, nagiosOk))
	mirror(nagiosCritical)
	n.set("Shared", nagiosCritical)
	n.wantNoRepeat()
}

// A check that fails, recovers and fails again in the window is mailed with
// each of the three transitions.
func TestEveryTransitionMailedOnce(t *testing.T) {
	n := newTestNode(t, map[string]check{"Check A": {}})
	for _, status := range []nagiosCode{nagiosCritical, nagiosOk, nagiosCritical} {
		n.set("Check A", status)
		n.run()
	}
	n.run()
	n.age(pastWindow)
	n.run()
	mail := n.wantOneMail("after the window", change("Check A", nagiosCritical, nagiosOk))
	if got := strings.Count(mail, change("Check A", nagiosOk, nagiosCritical)); got != 2 {
		t.Errorf("got %d of the 2 transitions into CRITICAL:\n%s", got, mail)
	}
	n.wantNoRepeat()
}

// An alert that fires with two severities changes its status within every
// run. While it lasts that is no new transition; after it was resolved, it is.
func TestMixedSeverityAlertMailedOnce(t *testing.T) {
	n := newTestNode(t, map[string]check{"Check A": {}})
	prom := n.withPrometheus()
	for _, when := range []string{"first", "after it was resolved"} {
		n.age(pastWindow)
		prom.fire("warning", "critical")
		n.run()
		n.wantOneMail(when, "->CRITICAL: Prometheus: Disk: Disk [critical]: s")
		for range 2 {
			nextSecond()
			n.run()
			n.age(pastWindow)
			n.run()
			n.wantMails(when+", still firing", 0)
		}
		prom.fire()
		n.run()
		n.wantMails(when+", resolved", 0)
	}
}

// Two critical alerts of one name leave PrevStatus CRITICAL, but the check is
// new, so it is mailed.
func TestSameNameCriticalAlertsMailed(t *testing.T) {
	n := newTestNode(t, map[string]check{"Check A": {}})
	prom := n.withPrometheus()
	n.age(pastWindow)
	prom.fire("critical", "critical")
	n.run()
	n.wantOneMail("two critical alerts", "UNKNOWN->CRITICAL: Prometheus: Disk: Disk [critical]: s")
	nextSecond()
	n.wantNoRepeat()
}

// The check of an unreachable federated endpoint is not in the config, so
// newState drops it on every load. It is mailed once, and so is its recovery.
func TestUnreachableFederatedMailedOnce(t *testing.T) {
	n := newTestNode(t, map[string]check{"Check A": {}})
	remote := newTestResponse(t)
	n.conf.Federated = []string{remote.url}
	n.age(pastWindow)
	n.run()
	n.wantOneMail("unreachable", "UNKNOWN->CRITICAL: Federated endpoint "+remote.url)
	for range 2 {
		nextSecond()
		n.run()
		n.age(pastWindow)
		n.run()
		n.wantMails("still unreachable", 0)
	}
	remote.body.Store(`{}`)
	n.run()
	n.wantOneMail("reachable", "CRITICAL->OK: Federated endpoint "+remote.url)
	n.wantNoRepeat()
}

// The checks of an unreachable federated endpoint are missing from the state.
// They did not go away: a change that happened meanwhile is mailed, and
// an unchanged CRITICAL is not mailed again.
func TestFederatedChecksAcrossOutage(t *testing.T) {
	n := newTestNode(t, map[string]check{"Check A": {}})
	remote := newTestResponse(t)
	n.conf.Federated = []string{remote.url}
	up := func(status, prev nagiosCode) {
		remote.body.Store(fmt.Sprintf(`{"Remote A":{"Status":%d,"PrevStatus":%d,"Epoch":%d,"Output":"o"}}`,
			status, prev, time.Now().Unix()))
	}
	up(nagiosOk, nagiosOk)
	n.run()
	for _, when := range []string{"changed during the outage", "unchanged during the outage"} {
		remote.body.Store("unreachable")
		n.age(pastWindow)
		n.run()
		n.wantOneMail(when + ": down")

		up(nagiosCritical, nagiosCritical)
		n.age(pastWindow)
		n.run()
		mail := n.wantOneMail(when + ": up")
		wantChange := when == "changed during the outage"
		if strings.Contains(mail, "OK->CRITICAL: Remote A: o") != wantChange ||
			strings.Contains(mail, "->CRITICAL: Remote A") != wantChange {
			t.Errorf("%s: transition in the mail, want %v:\n%s", when, wantChange, mail)
		}
	}
	n.wantNoRepeat()
}

// A check that is gone is new when it comes back, so its CRITICAL is mailed
// again: a check that was removed from the config, or an alert that was
// resolved, even while a federated endpoint is down.
func TestGoneCheckIsNewAgain(t *testing.T) {
	t.Run("removed from the config", func(t *testing.T) {
		n := newTestNode(t, map[string]check{"Check A": {}, "Check B": {}})
		removed := n.conf.Checks["Check A"]
		n.age(pastWindow)
		n.set("Check A", nagiosCritical)
		n.run()
		n.wantOneMail("first", "->CRITICAL: Check A")
		delete(n.conf.Checks, "Check A")
		n.age(pastWindow)
		n.run()
		n.wantMails("removed", 0)
		n.conf.Checks["Check A"] = removed
		n.run()
		n.wantOneMail("added again", change("Check A", nagiosUnknown, nagiosCritical))
		n.wantNoRepeat()
	})
	t.Run("resolved during a federated outage", func(t *testing.T) {
		n := newTestNode(t, map[string]check{"Check A": {}})
		prom := n.withPrometheus()
		n.conf.Federated = []string{newTestResponse(t).url} // no JSON, so it counts as down
		n.age(pastWindow)
		prom.fire("critical")
		n.run()
		n.wantOneMail("first", "UNKNOWN->CRITICAL: Prometheus: Disk")
		prom.fire()
		n.age(pastWindow)
		n.run()
		n.wantMails("resolved", 0)
		prom.fire("critical")
		n.run()
		n.wantOneMail("fires again", "UNKNOWN->CRITICAL: Prometheus: Disk")
		n.wantNoRepeat()
	})
}

// A status that was muted stays muted after the unmute, also when the alert
// changes its status within every run: neither the lasting CRITICAL nor
// leaving it is news. Check A shows that other changes are mailed.
func TestUnmuteIsNoTransition(t *testing.T) {
	for _, severities := range [][]string{{"warning", "critical"}, {"critical", "critical"}} {
		t.Run(strings.Join(severities, "+"), func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "maintenance")
			n := newTestNode(t, map[string]check{"Check A": {}})
			n.conf.PrometheusOnlyIfNotExists = marker
			prom := n.withPrometheus()
			n.age(pastWindow)
			setMarker(t, marker, true)
			prom.fire(severities...)
			n.run()
			setMarker(t, marker, false)
			for range 2 {
				nextSecond()
				n.run()
				n.wantMails("unmuted, still CRITICAL", 0)
			}
			prom.fire("warning")
			n.run()
			n.wantMails("left the muted CRITICAL", 0)

			n.set("Check A", nagiosCritical)
			n.run()
			n.wantOneMail("a real change", change("Check A", nagiosOk, nagiosCritical))
			prom.fire("critical")
			n.age(pastWindow)
			n.run()
			n.wantOneMail("CRITICAL again, not muted", "WARNING->CRITICAL: Prometheus: Disk")
		})
	}
}

// A CRITICAL that is older than the mute is not muted by it, also when the
// alert changes its status within every run: leaving it is mailed.
func TestMixedSeverityOlderThanMute(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "maintenance")
	n := newTestNode(t, map[string]check{"Check A": {}})
	n.conf.PrometheusOnlyIfNotExists = marker
	prom := n.withPrometheus()
	n.age(pastWindow)
	prom.fire("warning", "critical")
	n.run()
	n.wantOneMail("before the mute", "->CRITICAL: Prometheus: Disk")
	n.age(pastWindow)
	setMarker(t, marker, true)
	n.run()
	n.wantMails("muted", 0)
	setMarker(t, marker, false)
	prom.fire("warning")
	n.run()
	n.wantOneMail("left CRITICAL after the unmute", "CRITICAL->WARNING: Prometheus: Disk")
}

// After an upgrade, notify_state.json has no handled statuses yet. The ones
// in state.json take their place: a lasting CRITICAL is not mailed again,
// even if its check changes within every run or is dropped by newState, and
// a transition in the first run is mailed.
func TestUpgradeStartsFromState(t *testing.T) {
	n := newTestNode(t, map[string]check{"Check A": {}, "Check Old": {}})
	prom := n.withPrometheus()
	prom.fire("warning", "critical")
	remote := newTestResponse(t)
	n.conf.Federated = []string{remote.url}
	n.set("Check Old", nagiosCritical)
	n.run()
	old := fmt.Sprintf(`{"LastNotifyEpoch":%d,"CheckStates":{"Check A":0}}`, time.Now().Add(-pastWindow).Unix())
	if err := os.WriteFile(filepath.Join(n.dir, notifyStateFile), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}

	nextSecond()
	n.run()
	n.wantMails("only lasting CRITICALs", 0)
	if err := os.WriteFile(filepath.Join(n.dir, notifyStateFile), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	n.set("Check A", nagiosCritical)
	n.run()
	n.wantOneMail("a transition in the first run", change("Check A", nagiosOk, nagiosCritical))
	n.wantNoRepeat()
}
