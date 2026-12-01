package internal

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// These tests cover firing alerts that share a name, and so a check.

// testAlert returns a firing alert. Without a summary it has no annotations.
func testAlert(name, severity, summary string) prometheusAlert {
	alert := prometheusAlert{
		State:  "firing",
		Labels: map[string]string{"alertname": name, "severity": severity},
	}
	if summary != "" {
		alert.Annotations = map[string]string{"summary": summary}
	}
	return alert
}

// A critical alert that joins a warning of the same name is mailed, and so is
// its end while the warning keeps firing. Each is mailed once, in whatever
// order Prometheus returns the alerts.
func TestCriticalJoinsWarning(t *testing.T) {
	for _, intervalS := range []int{0, testWindowS} {
		for _, both := range [][]string{{"warning", "critical"}, {"critical", "warning"}} {
			t.Run(fmt.Sprintf("interval %d, %s first", intervalS, both[0]), func(t *testing.T) {
				n := newTestNode(t, map[string]check{"Check A": {}})
				n.conf.MinNotifyIntervalS = intervalS
				prom := n.withPrometheus()
				prom.fire("warning")
				n.age(pastWindow)
				n.run()
				n.wantMails("only the warning", 0)

				prom.fire(both...)
				n.run()
				n.wantOneMail("the critical joins", "WARNING->CRITICAL: Prometheus: Disk: Disk [critical]: 2 firing: ")
				n.wantNoRepeat()
				n.age(pastWindow)
				slices.Reverse(both)
				prom.fire(both...)
				n.run()
				n.wantMails("other order", 0)

				prom.fire("warning")
				n.run()
				n.wantOneMail("the critical resolves", "CRITICAL->WARNING: Prometheus: Disk: Disk [warning]: s")
				n.wantNoRepeat()
			})
		}
	}
}

// Alerts of one name that start together make one transition, from UNKNOWN to
// the worst severity.
func TestAlertsStartTogether(t *testing.T) {
	for _, severities := range [][]string{{"warning", "critical"}, {"critical", "warning"}, {"critical", "critical"}} {
		t.Run(strings.Join(severities, "+"), func(t *testing.T) {
			n := newTestNode(t, map[string]check{"Check A": {}})
			prom := n.withPrometheus()
			n.age(pastWindow)
			prom.fire(severities...)
			n.run()
			n.wantOneMail("started", "UNKNOWN->CRITICAL: Prometheus: Disk: Disk [critical]: 2 firing: ")
			n.wantNoRepeat()
		})
	}
}

// Alerts that join or resolve without a change of the worst severity make no
// transition. Those that change it do.
func TestAlertsJoinAndResolve(t *testing.T) {
	const warning, critical = "warning", "critical"
	steps := []struct {
		firing []string
		want   string // the transition in the mail, if any
	}{
		{[]string{critical}, "UNKNOWN->CRITICAL"},
		{[]string{critical, critical}, ""},
		{[]string{critical}, ""},
		{[]string{critical, warning}, ""},
		{[]string{warning, critical}, ""},
		{[]string{critical}, ""},                 // the warning resolves
		{[]string{critical, warning}, ""},        //
		{[]string{warning}, "CRITICAL->WARNING"}, // the critical resolves
		{[]string{warning, warning}, ""},         //
		{[]string{critical, warning, warning}, "WARNING->CRITICAL"},
		{[]string{warning, critical, critical}, ""},
	}
	n := newTestNode(t, map[string]check{"Check A": {}})
	prom := n.withPrometheus()
	for i, step := range steps {
		n.age(pastWindow)
		prom.fire(step.firing...)
		n.run()
		when := fmt.Sprintf("step %d, %v", i, step.firing)
		if step.want == "" {
			n.wantMails(when, 0)
		} else {
			n.wantOneMail(when, step.want+": Prometheus: Disk:")
		}
	}
}

// mergedAlert returns the check of the alerts named Disk after one merge into
// an empty state. It must have been updated only once.
func mergedAlert(t *testing.T, alerts ...prometheusAlert) checkState {
	t.Helper()
	s := state{checks: make(map[string]checkState)}
	mergeFiringAlerts(s, alerts, 42)
	cs := s.checks["Prometheus: Disk"]
	if cs.PrevStatus != nagiosUnknown {
		t.Errorf("PrevStatus = %s, want UNKNOWN: updated more than once", cs.PrevStatus.Str())
	}
	return cs
}

// The output of several alerts has their number and a limited list of
// summaries, the worst first, and does not depend on the order of the alerts.
// The output of a single alert is as it always was.
func TestAlertOutput(t *testing.T) {
	long := strings.Repeat("ä", 250)
	tests := []struct {
		name   string
		alerts []prometheusAlert
		status nagiosCode
		want   string
	}{
		{"single critical", []prometheusAlert{testAlert("Disk", "critical", "full")}, nagiosCritical, "Disk [critical]: full"},
		{"single other severity", []prometheusAlert{testAlert("Disk", "info", "x; y")}, nagiosWarning, "Disk [info]: x; y"},
		{"single without annotations", []prometheusAlert{testAlert("Disk", "", "")}, nagiosWarning, "Disk []: no description"},
		{"single long", []prometheusAlert{testAlert("Disk", "warning", long)}, nagiosWarning, "Disk [warning]: " + long},
		{"worst first", []prometheusAlert{
			testAlert("Disk", "warning", "a"), testAlert("Disk", "critical", "z"),
			testAlert("Disk", "info", "b"), testAlert("Disk", "critical", "y"),
		}, nagiosCritical, "Disk [critical]: 4 firing: [critical] y; [critical] z; [info] b; [warning] a"},
		{"only warnings", []prometheusAlert{
			testAlert("Disk", "warning", "b"), testAlert("Disk", "warning", ""), testAlert("Disk", "warning", "a"),
		}, nagiosWarning, "Disk [warning]: 3 firing: [warning] a; [warning] b; [warning] no description"},
		{"exactly at the limit", []prometheusAlert{
			testAlert("Disk", "warning", "5"), testAlert("Disk", "warning", "4"), testAlert("Disk", "warning", "3"),
			testAlert("Disk", "warning", "2"), testAlert("Disk", "critical", "1"),
		}, nagiosCritical, "Disk [critical]: 5 firing: [critical] 1; [warning] 2; [warning] 3; [warning] 4; [warning] 5"},
		{"over the limit", []prometheusAlert{
			testAlert("Disk", "warning", "g"), testAlert("Disk", "warning", "f"), testAlert("Disk", "warning", "e"),
			testAlert("Disk", "warning", "d"), testAlert("Disk", "warning", "c"), testAlert("Disk", "warning", "b"),
			testAlert("Disk", "critical", "a"),
		}, nagiosCritical, "Disk [critical]: 7 firing: [critical] a; [warning] b; [warning] c; [warning] d; [warning] e; and 2 more"},
		{"long summaries", []prometheusAlert{testAlert("Disk", "warning", long), testAlert("Disk", "critical", "a")}, nagiosCritical,
			"Disk [critical]: 2 firing: [critical] a; [warning] " + strings.Repeat("ä", 200) + "..."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for range tt.alerts { // every rotation, in both directions
				tt.alerts = append(tt.alerts[1:], tt.alerts[0])
				for range 2 {
					slices.Reverse(tt.alerts)
					if cs := mergedAlert(t, slices.Clone(tt.alerts)...); cs.Status != tt.status || cs.Output != tt.want || cs.Epoch != 42 {
						t.Errorf("got %s %q (epoch %d), want %s %q", cs.Status.Str(), cs.Output, cs.Epoch, tt.status.Str(), tt.want)
					}
				}
			}
		})
	}
}

// The Watchdog stays inverted and is never grouped, alerts that are not firing
// count for nothing, each name has its own check, and only resolved alerts
// are cleared.
func TestGroupedAlertsKeepOtherRules(t *testing.T) {
	watchdog := testAlert("Watchdog", "critical", "w")
	pending := testAlert("Disk", "critical", "pending")
	pending.State = "pending"
	onlyPending := testAlert("Pending", "critical", "p")
	onlyPending.State = "pending"
	s := state{checks: map[string]checkState{
		"Prometheus: Gone":      {Status: nagiosCritical},
		prometheusConnCheck:     {Status: nagiosOk},
		prometheusWatchdogCheck: {Status: nagiosOk},
	}}
	firing := mergeFiringAlerts(s, []prometheusAlert{
		watchdog, testAlert("Disk", "warning", "b"), pending, testAlert("Load", "critical", "l"),
		watchdog, testAlert("Disk", "warning", "a"), onlyPending,
	}, 42)
	clearResolvedPrometheusAlerts(s, firing)

	want := map[string]string{
		prometheusWatchdogCheck: "OK OK [none]: Alertmanager is working properly",
		prometheusConnCheck:     "OK ",
		"Prometheus: Disk":      "WARNING Disk [warning]: 2 firing: [warning] a; [warning] b",
		"Prometheus: Load":      "CRITICAL Load [critical]: l",
	}
	for name, text := range want {
		if cs := s.checks[name]; cs.Status.Str()+" "+cs.Output != text {
			t.Errorf("%s = %s %q, want %q", name, cs.Status.Str(), cs.Output, text)
		}
	}
	if cs := s.checks[prometheusWatchdogCheck]; cs.PrevStatus != nagiosOk {
		t.Errorf("Watchdog = %+v, want it updated only once (PrevStatus OK)", cs)
	}
	if len(s.checks) != len(want) {
		t.Errorf("checks = %v, want only %v", s.checks, want)
	}

	mergeFiringAlerts(s, []prometheusAlert{testAlert("Disk", "warning", "a")}, 43)
	if cs := s.checks[prometheusWatchdogCheck]; cs.Status != nagiosCritical || cs.PrevStatus != nagiosOk {
		t.Errorf("Watchdog not firing = %+v, want OK->CRITICAL", cs)
	}
}
