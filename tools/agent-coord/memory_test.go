package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// endedRun is a history line for a successful run.
func endedRun(at float64, agent, label string, run float64) []byte {
	line, _ := json.Marshal(map[string]any{"time": at, "event": "ended", "id": "H", "agent": agent,
		"label": label, "cores": 2, "mem": GiB, "run": run, "code": 0, "held": false,
		"cores_peak": 1.5, "mem_peak": GiB / 2})
	return append(line, '\n')
}

func appendLines(t *testing.T, path string, lines ...[]byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, l := range lines {
		if _, err := f.Write(l); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEncodeStateMatchesMarshalAndSkipsLastSeenOnlyChanges(t *testing.T) {
	f := newFixture(t)
	wall := wallClock()
	f.clock.wall = &wall
	f.ask(1, m("agent", "a"))
	f.c.post("a", "b", "hello")
	f.c.seen("b", "/w/b")
	f.c.encoded = encodedState{}
	got, err := f.c.encodeState()
	want, _ := json.Marshal(f.c.State)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("encodeState differs from json.Marshal:\n%s\n%s", got, want)
	}
	f.c.save()
	saved, _ := os.ReadFile(f.state)
	// Only a last-seen time moved: not rewritten until AgentsSaveEvery.
	wall += 5
	f.c.seen("b", "/w/b")
	f.c.save()
	if now, _ := os.ReadFile(f.state); !bytes.Equal(now, saved) {
		t.Fatal("rewrote the state for a last-seen time alone")
	}
	// A new agent, a new directory and a message are saved at once.
	for _, change := range []func(){
		func() { f.c.seen("c", "") },
		func() { f.c.seen("b", "/w/elsewhere") },
		func() { f.c.post("c", "a", "hi") },
	} {
		change()
		f.c.save()
		now, _ := os.ReadFile(f.state)
		if bytes.Equal(now, saved) {
			t.Fatal("change not saved")
		}
		saved = now
	}
	f.c.Flush() // and the shutdown flush includes the newest last-seen times
	var disk State
	data, _ := os.ReadFile(f.state)
	if json.Unmarshal(data, &disk) != nil || disk.Agents["b"].LastSeen != f.c.State.Agents["b"].LastSeen {
		t.Fatal("flush did not save last-seen times")
	}
}

func TestLearnedSummaryIsSavedAndLoadedWithoutReplayingHistory(t *testing.T) {
	f := newFixture(t)
	history := filepath.Join(f.dir, "history.jsonl")
	for i := 0; i < 5; i++ {
		appendLines(t, history, endedRun(1000+float64(i), "a", "build", 60*float64(i+1)))
	}
	c := f.make(Options{})
	c.loadSamples()
	want, source := c.estimate("a", "build")
	if source != "history" {
		t.Fatalf("not learned: %v %s", want, source)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "learned.json")); err != nil {
		t.Fatal("summary not saved after the rebuild")
	}
	// The history is gone (rotated away): the summary still holds the runs.
	if err := os.Remove(history); err != nil {
		t.Fatal(err)
	}
	c2 := f.make(Options{})
	c2.loadSamples()
	if got, _ := c2.estimate("a", "build"); got != want {
		t.Fatalf("loaded %v, want %v", got, want)
	}
	// A run the summary missed (a crash before its save) triggers a rebuild.
	appendLines(t, history, endedRun(2000, "a", "test", 30))
	c3 := f.make(Options{})
	c3.loadSamples()
	if _, source := c3.estimate("a", "test"); source != "history" {
		t.Fatal("summary behind the history was used as is")
	}
}

func TestLearnedForgetsKeysUnusedForLong(t *testing.T) {
	f := newFixture(t)
	history := filepath.Join(f.dir, "history.jsonl")
	appendLines(t, history, endedRun(1000, "a", "old", 60), endedRun(1000+LearnedForget+86400, "a", "new", 60))
	c := f.make(Options{})
	c.loadSamples()
	if _, source := c.estimate("a", "old"); source != "default" {
		t.Fatal("a key unused for LearnedForget was kept")
	}
	if _, source := c.estimate("a", "new"); source != "history" {
		t.Fatal("a recent key was dropped")
	}
}

func TestForgetStaleAgentsMessagesAndInboxPositions(t *testing.T) {
	f := newFixture(t)
	now := 10 * AgentForget
	f.clock.wall = &now
	f.c.State.Agents = map[string]*AgentSeen{
		"gone": {LastSeen: now - AgentForget - 1}, "recent": {LastSeen: now - 60},
		"holder": {LastSeen: now - AgentForget - 1},
	}
	f.c.State.Read = map[string]int{"gone": 3, "recent": 3, "holder": 3}
	f.c.State.Locks = map[string]*Lock{"vm": {Agent: "holder", Since: now}}
	f.c.State.Messages = []*Message{{ID: 1, Time: now - MessageForget - 1}, {ID: 2, Time: now - 60}}
	if !f.c.forgetStale(now) {
		t.Fatal("nothing forgotten")
	}
	if _, ok := f.c.State.Agents["gone"]; ok || f.c.State.Agents["holder"] == nil || f.c.State.Agents["recent"] == nil {
		t.Fatalf("agents %v", sortedKeys(f.c.State.Agents))
	}
	if _, ok := f.c.State.Read["gone"]; ok || len(f.c.State.Read) != 2 {
		t.Fatalf("read %v", f.c.State.Read)
	}
	if len(f.c.State.Messages) != 1 || f.c.State.Messages[0].ID != 2 {
		t.Fatalf("messages %v", f.c.State.Messages)
	}
}

// Guard: a large history is learned in bounded memory, and the summary
// stays small however much history there is.
func TestLearningALargeHistoryStaysSmall(t *testing.T) {
	if testing.Short() {
		t.Skip("large history")
	}
	f := newFixture(t)
	history := filepath.Join(f.dir, "history.jsonl")
	lines := make([][]byte, 0, 60000)
	for i := 0; i < 60000; i++ {
		lines = append(lines, endedRun(1e6+float64(i), fmt.Sprintf("agent-%d", i%600),
			fmt.Sprintf("label-%d", i%3000), float64(10+i%50)))
	}
	appendLines(t, history, lines...)
	lines = nil
	heap := func() uint64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapInuse
	}
	before := heap()
	c := f.make(Options{})
	peak := peakHeapDuring(c.loadSamples) - before
	learned := heap() - min(before, heap())
	if learned > uint64(24*MiB) {
		t.Fatalf("learning a 60k-event history keeps %d MB live", learned/uint64(MiB))
	}
	// Replaying by loading every event at once peaks at about 66 MB here (SHOW_REPLAY_PEAK=1); streaming at about 14.
	if peak > uint64(40*MiB) {
		t.Fatalf("learning peaked at %d MB above the start", peak/uint64(MiB))
	}
	t.Logf("live %d MB, peak %d MB", learned/uint64(MiB), peak/uint64(MiB))
	if os.Getenv("SHOW_REPLAY_PEAK") != "" {
		events := 0
		replay := peakHeapDuring(func() { events = len(readHistory(0, history)) }) - before
		t.Logf("whole-history replay of %d events peaks at %d MB", events, replay/uint64(MiB))
	}
	st, err := os.Stat(filepath.Join(f.dir, "learned.json"))
	if err != nil || st.Size() > 4*MiB {
		t.Fatalf("summary %v: %v", st, err)
	}
	runtime.KeepAlive(c)
}

// peakHeapDuring runs fn and returns the largest heap seen meanwhile
// (sampled every millisecond).
func peakHeapDuring(fn func()) uint64 {
	done := make(chan struct{})
	result := make(chan uint64)
	go func() {
		var peak uint64
		var m runtime.MemStats
		for {
			runtime.ReadMemStats(&m)
			peak = max(peak, m.HeapAlloc)
			select {
			case <-done:
				result <- peak
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	fn()
	close(done)
	return <-result
}
