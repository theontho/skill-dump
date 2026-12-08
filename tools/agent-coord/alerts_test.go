package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// alertEvents are the history's alert (or alert-cleared) events of kind.
func alertEvents(f *fixture, event, kind string) []map[string]any {
	out := []map[string]any{}
	for _, e := range eventsOf(f.history(), event) {
		if e["kind"] == kind {
			out = append(out, e)
		}
	}
	return out
}

func activeAlerts(f *fixture, kind string) []*Alert {
	out := []*Alert{}
	for _, a := range f.c.State.Alerts {
		if a.Kind == kind {
			out = append(out, a)
		}
	}
	return out
}

func TestIdleWithQueueAlert(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(wallClock())
	f.ask(1, m("agent", "holder", "label", "big", "locks", []any{"vm"}))
	waiter := f.ask(2, m("agent", "w", "label", "small", "locks", []any{"vm"}))
	assertEq(t, f.poll(waiter), "waiting")
	f.c.Tick()

	f.clock.advance(AlertIdleQueueAfter - 60)
	f.c.Tick()
	assertEq(t, len(alertEvents(f, "alert", alertIdleQueue)), 0, "under the threshold")

	f.clock.advance(120)
	f.c.Tick()
	f.c.Tick()
	if raised := alertEvents(f, "alert", alertIdleQueue); len(raised) != 1 || raised[0]["subject"] != "host" {
		t.Fatalf("raised: %v", raised)
	}
	status := roundTrip(f.c.Handle(m("op", "status")))
	if alerts, _ := status["alerts"].([]any); len(alerts) != 1 {
		t.Fatalf("status alerts: %v", status["alerts"])
	}

	f.setBusy(7) // the machine is busy after all
	f.c.Tick()
	assertEq(t, len(alertEvents(f, "alert-cleared", alertIdleQueue)), 1)
	assertEq(t, len(activeAlerts(f, alertIdleQueue)), 0)
}

func TestIdleWithQueueWaitsForStartsToStop(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(wallClock())
	f.ask(1, m("agent", "holder", "locks", []any{"vm"}))
	f.ask(2, m("agent", "w", "locks", []any{"vm"}))
	f.c.Tick()
	f.clock.advance(AlertIdleQueueAfter - 60)
	f.c.Tick()
	f.ask(1, m("agent", "io", "io", true)) // something started
	f.clock.advance(120)
	f.c.Tick()
	assertEq(t, len(alertEvents(f, "alert", alertIdleQueue)), 0, "a start resets the idle time")
}

func TestLongWaitAlert(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(wallClock())
	holder := f.ask(1, m("agent", "holder", "locks", []any{"vm"}))
	waiter := f.ask(2, m("agent", "w", "label", "gate", "locks", []any{"vm"}))
	assertEq(t, f.poll(waiter), "waiting")

	f.clock.advance(AlertLongWait - 60)
	f.c.Tick()
	assertEq(t, len(alertEvents(f, "alert", alertLongWait)), 0, "under the threshold")
	assertEq(t, messagesTo(f, "w", "has waited"), 0)

	f.clock.advance(120)
	f.c.Tick()
	f.c.Tick()
	raised := alertEvents(f, "alert", alertLongWait)
	if len(raised) != 1 || raised[0]["subject"] != waiter["id"] || raised[0]["agent"] != "w" {
		t.Fatalf("raised: %v", raised)
	}
	assertEq(t, messagesTo(f, "w", "has waited 31 min"), 1)

	f.release(holder)
	f.c.Tick()
	assertEq(t, f.poll(waiter), "granted")
	assertEq(t, len(alertEvents(f, "alert-cleared", alertLongWait)), 1)
	assertEq(t, len(activeAlerts(f, alertLongWait)), 0)
}

func TestStalledLeaseAlert(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(wallClock())
	secs := 100.0
	f.c.cpuSeconds = func(int) (float64, bool) { return secs, true }
	r := f.ask(2, m("agent", "worker", "label", "train"))
	f.ask(1, m("agent", "dl", "label", "download", "io", true))
	f.ask(1, m("agent", "gpu", "label", "bench", "exclusive_locks", []any{"gpu"}))
	f.ask(1, m("agent", "res", "label", "slot", "reserve", true, "expect", 7200.0))
	f.c.Tick()

	f.clock.advance(AlertStalledAfter - 60)
	secs += AlertStalledCPU / 2
	f.c.Tick()
	assertEq(t, len(alertEvents(f, "alert", alertStalled)), 0, "under the threshold")

	f.clock.advance(120)
	f.c.Tick()
	f.c.Tick()
	raised := alertEvents(f, "alert", alertStalled)
	if len(raised) != 1 || raised[0]["subject"] != r["id"] || raised[0]["agent"] != "worker" {
		t.Fatalf("raised (io, exclusive and reserve leases excluded): %v", raised)
	}
	assertEq(t, messagesTo(f, "worker", "release "+str(r["id"])), 1)

	// A restarted service carries the alert on instead of clearing and
	// raising it again.
	f.c.Flush()
	f.c = f.make(Options{CPUSeconds: func(int) (float64, bool) { return secs, true }})
	f.c.Tick()
	f.c.Tick()
	assertEq(t, len(activeAlerts(f, alertStalled)), 1)
	assertEq(t, len(alertEvents(f, "alert-cleared", alertStalled)), 0)
	assertEq(t, len(alertEvents(f, "alert", alertStalled)), 1)

	secs += 10 * AlertStalledCPU // it got going again
	f.c.Tick()
	assertEq(t, len(alertEvents(f, "alert-cleared", alertStalled)), 1)
	assertEq(t, len(activeAlerts(f, alertStalled)), 0)
}

func TestFailingUnattendedAlert(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(wallClock())
	runUnit := func(code float64, extra ...map[string]any) {
		r := f.ask(1, m("agent", "nightly", "label", "backup", "run_unit", "backup.service"))
		f.clock.advance(60)
		f.release(r, append([]map[string]any{m("code", code)}, extra...)...)
	}
	// Attended runs failing never count.
	for range 3 {
		f.release(f.ask(1, m("agent", "nightly", "label", "backup")), m("code", 1.0))
	}
	runUnit(1)
	assertEq(t, len(alertEvents(f, "alert", alertFailing)), 0, "one failure")

	runUnit(137, m("signal", 9.0))
	raised := alertEvents(f, "alert", alertFailing)
	if len(raised) != 1 || raised[0]["subject"] != "unit backup.service" {
		t.Fatalf("raised: %v", raised)
	}
	assertContains(t, raised[0]["detail"], "signal 9")
	assertEq(t, messagesTo(f, "nightly", "failed 2 times in a row"), 1)
	runUnit(1)
	assertEq(t, len(alertEvents(f, "alert", alertFailing)), 1, "raised once")

	runUnit(0)
	assertEq(t, len(alertEvents(f, "alert-cleared", alertFailing)), 1)
	assertEq(t, len(activeAlerts(f, alertFailing)), 0)

	// Failures a day apart are not in a row; an alert ends a day after the last.
	runUnit(1)
	f.clock.advance(AlertFailWindow)
	runUnit(1)
	assertEq(t, len(alertEvents(f, "alert", alertFailing)), 1)
	runUnit(2)
	assertEq(t, len(alertEvents(f, "alert", alertFailing)), 2)
	f.clock.advance(AlertFailWindow)
	f.c.Tick()
	assertEq(t, len(alertEvents(f, "alert-cleared", alertFailing)), 2)
}

func TestAlertsCommand(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(wallClock())
	holder := f.ask(1, m("agent", "holder", "locks", []any{"vm"}))
	waiter := f.ask(2, m("agent", "w", "label", "gate", "locks", []any{"vm"}))
	f.clock.advance(AlertLongWait + 60)
	f.c.Tick()

	setConst(t, &nowFn, f.clock.now)
	o, _ := captureOutput(t)
	fakeCall(t, func(req map[string]any) map[string]any { return roundTrip(f.c.Handle(req)) })
	if code := run([]string{"--as", "x", "status"}); code != 0 {
		t.Fatalf("status exit %d", code)
	}
	assertContains(t, o.String(), "alerts:\n  long-wait "+str(waiter["id"])+" (31 min) -- ")

	f.release(holder)
	f.c.Tick()
	setConst(t, &readHistoryFn, func(since float64, _ string) []map[string]any {
		return readHistory(since, filepath.Join(f.dir, "history.jsonl"))
	})
	o.Reset()
	if code := run([]string{"alerts", "--since", "2h"}); code != 0 {
		t.Fatalf("alerts exit %d", code)
	}
	lines := strings.Split(strings.TrimSpace(o.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], " raised  long-wait "+str(waiter["id"])+" -- ") ||
		!strings.Contains(lines[1], " cleared long-wait "+str(waiter["id"])+" -- condition ended") {
		t.Fatalf("alerts:\n%s", o)
	}
	o.Reset()
	if code := run([]string{"alerts", "--json"}); code != 0 {
		t.Fatalf("alerts --json exit %d", code)
	}
	for _, line := range strings.Split(strings.TrimSpace(o.String()), "\n") {
		var e map[string]any
		if err := json.Unmarshal([]byte(line), &e); err != nil || e["kind"] != alertLongWait {
			t.Fatalf("alerts --json line %q: %v", line, err)
		}
	}
	o.Reset()
	setConst(t, &readHistoryFn, func(float64, string) []map[string]any { return nil })
	if code := run([]string{"alerts"}); code != 0 || !strings.Contains(o.String(), "no alerts in that time") {
		t.Fatalf("no alerts: %d %s", code, o)
	}
}
