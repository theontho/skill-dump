package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// What the service learns from finished runs (run times, memory and CPU
// peaks per agent and label) is a small summary of the history. It is saved
// to learned.json, next to the state, and loaded at startup, rather than
// recomputed by replaying the whole history: a replay parses every event and
// briefly needs many times the history's size in memory. The history stays
// the full record that history, report and --peaks read.
//
// The summary is rebuilt from the history (one event at a time) only when it
// is missing, unreadable or behind the history (a crash before its last
// save). Keys with no run in the LearnedForget before the newest run are dropped, so what is learned stays
// bounded however long the service runs, and outlives rotated history files.

const (
	learnedVersion = 1
	// LearnedSaveEvery bounds how often the ~1 MB summary is rewritten. A
	// crash before a save loses nothing: the summary is then behind the
	// history, and startup rebuilds it (well under a second). Shutdown saves.
	LearnedSaveEvery = 15 * time.Minute
	LearnedForget    = 90 * 86400.0 // seconds without a run before a key is dropped
)

type learnedOnDisk struct {
	Version int          `json:"version"`
	Through float64      `json:"through"` // newest history event folded in
	Keys    []learnedKey `json:"keys"`
}

type learnedKey struct {
	Agent string    `json:"agent,omitempty"`
	Any   bool      `json:"any,omitempty"`
	Label string    `json:"label"`
	Repo  string    `json:"project,omitempty"`
	Last  float64   `json:"last"`
	Runs  []float64 `json:"runs,omitempty"`
	Peaks []int64   `json:"peaks,omitempty"`
	Cores []float64 `json:"cores,omitempty"`
}

func (c *Coordinator) learnedPath() string {
	if c.learnedFile != "" {
		return c.learnedFile
	}
	return filepath.Join(filepath.Dir(c.stateFile), "learned.json")
}

func (c *Coordinator) resetLearned() {
	c.samples = map[runKey][]float64{}
	c.peakSamples = map[runKey][]int64{}
	c.coresSamples = map[runKey][]float64{}
	c.lastRun = map[runKey]float64{}
	c.learnedTo = 0
}

// loadSamples loads the learned summary once: from learned.json when it is
// current, else by replaying the history.
func (c *Coordinator) loadSamples() {
	if c.samples != nil {
		return
	}
	c.resetLearned()
	if c.loadLearned() {
		c.forgetLearned()
		return
	}
	c.resetLearned()
	eachHistory(0, c.historyFile, func(e map[string]any) {
		c.remember(e)
		c.learnedTo = math.Max(c.learnedTo, numOr(e, "time", 0))
	})
	c.forgetLearned()
	c.learnedDirty = true
	c.saveLearned(true)
}

// loadLearned reads learned.json; false if it is missing, unreadable, of
// another version, or behind the history's newest event.
func (c *Coordinator) loadLearned() bool {
	data, err := os.ReadFile(c.learnedPath())
	if err != nil {
		return false
	}
	var disk learnedOnDisk
	if json.Unmarshal(data, &disk) != nil || disk.Version != learnedVersion {
		return false
	}
	if newest, ok := newestHistoryTime(c.historyFile); ok && newest > disk.Through {
		return false
	}
	for _, k := range disk.Keys {
		key := runKey{Agent: k.Agent, Any: k.Any, Label: k.Label, Repo: k.Repo}
		c.lastRun[key] = k.Last
		if len(k.Runs) > 0 {
			c.samples[key] = k.Runs
		}
		if len(k.Peaks) > 0 {
			c.peakSamples[key] = k.Peaks
		}
		if len(k.Cores) > 0 {
			c.coresSamples[key] = k.Cores
		}
	}
	c.learnedTo = disk.Through
	return true
}

// forgetLearned drops keys whose newest run is LearnedForget older than the
// newest run of all: an idle host forgets nothing just because time passed.
func (c *Coordinator) forgetLearned() {
	newest := c.learnedTo
	for _, last := range c.lastRun {
		newest = math.Max(newest, last)
	}
	cutoff := newest - LearnedForget
	for key, last := range c.lastRun {
		if last < cutoff {
			delete(c.lastRun, key)
			delete(c.samples, key)
			delete(c.peakSamples, key)
			delete(c.coresSamples, key)
			c.learnedDirty = true
		}
	}
}

// saveLearned writes learned.json if it changed, at most every
// LearnedSaveEvery unless now is set.
func (c *Coordinator) saveLearned(now bool) {
	if c.samples == nil || !c.learnedDirty || (!now && time.Since(c.learnedAt) < LearnedSaveEvery) {
		return
	}
	c.forgetLearned()
	disk := learnedOnDisk{Version: learnedVersion, Through: c.learnedTo, Keys: []learnedKey{}}
	keys := make([]runKey, 0, len(c.lastRun))
	for key := range c.lastRun {
		keys = append(keys, key)
	}
	sortRunKeys(keys)
	for _, key := range keys {
		disk.Keys = append(disk.Keys, learnedKey{Agent: key.Agent, Any: key.Any, Label: key.Label, Repo: key.Repo,
			Last: c.lastRun[key], Runs: c.samples[key], Peaks: c.peakSamples[key], Cores: c.coresSamples[key]})
	}
	data, err := json.Marshal(disk)
	if err != nil {
		return
	}
	path := c.learnedPath()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		c.stderr("agent-coord: learned: %v", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		c.stderr("agent-coord: learned: %v", err)
		return
	}
	c.learnedDirty = false
	c.learnedAt = time.Now()
}

func sortRunKeys(keys []runKey) {
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.Repo != b.Repo {
			return a.Repo < b.Repo
		}
		if a.Label != b.Label {
			return a.Label < b.Label
		}
		if a.Any != b.Any {
			return a.Any
		}
		return a.Agent < b.Agent
	})
}

// newestHistoryTime is the time of the last event in the current history
// file, reading only its tail.
func newestHistoryTime(path string) (float64, bool) {
	if path == "" {
		path = HistoryFile
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() == 0 {
		return 0, false
	}
	const tail = 64 * 1024
	start := max(0, st.Size()-tail)
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return 0, false
	}
	data, err := io.ReadAll(bufio.NewReader(f))
	if err != nil {
		return 0, false
	}
	lines := bytes.Split(bytes.TrimRight(data, "\n"), []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		var e map[string]any
		if json.Unmarshal(lines[i], &e) == nil && e != nil {
			return numOr(e, "time", 0), true
		}
	}
	return 0, false
}
