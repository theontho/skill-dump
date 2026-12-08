package main

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
)

// Lease is a request in the line (queue) or a granted lease. Optional keys
// are omitted when unset so the state stays close to what older versions
// wrote; fields whose presence matters are pointers.
type Lease struct {
	ID           string           `json:"id"`
	Agent        string           `json:"agent"`
	PID          int              `json:"pid"`
	Cores        float64          `json:"cores"`
	Mem          int64            `json:"mem"`
	Label        string           `json:"label"`
	Exclusive    bool             `json:"exclusive"`
	Asked        float64          `json:"asked"`
	Cwd          string           `json:"cwd"`
	Locks        []string         `json:"locks"`
	Expect       float64          `json:"expect"`
	ExpectSource string           `json:"expect_source"`
	Disk         map[string]int64 `json:"disk"`

	ExclusiveLocks  []string `json:"exclusive_locks,omitempty"`
	IO              bool     `json:"io,omitempty"`
	Reserve         bool     `json:"reserve,omitempty"`
	FromReservation string   `json:"from_reservation,omitempty"` // started in this --reserve lease's capacity
	Peak            int64    `json:"peak,omitempty"`             // --peak: a measured peak; admission counts it (plus PeakSizingMargin), not Mem
	Repo            string   `json:"repo,omitempty"`
	PrivateTmp      bool     `json:"private_tmp,omitempty"`
	Priority        string   `json:"priority,omitempty"`
	Headroom        float64  `json:"headroom,omitempty"`
	Pidfile         string   `json:"pidfile,omitempty"`
	Unit            string   `json:"unit,omitempty"`
	RunUnit         string   `json:"run_unit,omitempty"`

	Granted      *float64 `json:"granted,omitempty"`
	Running      bool     `json:"running,omitempty"`
	MissingSince *float64 `json:"missing_since,omitempty"`
	Tmp          string   `json:"tmp,omitempty"`

	// Locks taken for a phase of the run (agent-coord phase): name -> whether
	// the lease already held it as a plain lock before the phase.
	PhaseLocks           map[string]bool   `json:"phase_locks,omitempty"`
	ExclusiveUsage       map[string]*Usage `json:"exclusive_usage,omitempty"`
	ExclusiveWarnings    map[string]string `json:"exclusive_warnings,omitempty"`
	ExclusiveOverrunTold bool              `json:"exclusive_overrun_told,omitempty"`
	OverrunTold          string            `json:"overrun_told,omitempty"`
	OverrunReason        string            `json:"overrun_reason,omitempty"`

	BackfillReason  string             `json:"backfill_reason,omitempty"`
	BackfillHead    string             `json:"backfill_head,omitempty"`
	Reason          string             `json:"reason,omitempty"`
	ReasonKind      string             `json:"reason_kind,omitempty"`
	HeadSince       *float64           `json:"head_since,omitempty"`
	ProjectedStart  *float64           `json:"projected_start,omitempty"`
	ProjectedEnding []string           `json:"projected_ending,omitempty"`
	Nudged          bool               `json:"nudged,omitempty"`
	StuckTold       bool               `json:"stuck_told,omitempty"`
	SizeTold        bool               `json:"size_told,omitempty"`  // told it would start at its label's peak
	BlockTold       bool               `json:"block_told,omitempty"` // an --exclusive holder: told it blocks the line
	Demoted         string             `json:"demoted,omitempty"`    // was --exclusive: why it no longer is
	IOHint          bool               `json:"io_hint,omitempty"`
	WaitKinds       map[string]float64 `json:"wait_kinds,omitempty"`
	WaitKindAt      *WaitKindAt        `json:"wait_kind_at,omitempty"`

	// Elastic (--cores MIN:MAX) leases and projects (elastic.go). Cores is
	// the size in force: MIN while queued, the grant once running.
	Project        string   `json:"project,omitempty"` // the --project name the client sent
	Client         int      `json:"client,omitempty"`  // client protocol version (ClientVersion)
	MinCores       float64  `json:"min_cores,omitempty"`
	MaxCores       float64  `json:"max_cores,omitempty"`
	Elastic        bool     `json:"elastic,omitempty"` // resizable: runs in a scope the service names
	Scope          string   `json:"scope,omitempty"`
	ScopeReady     bool     `json:"scope_ready,omitempty"`
	ResizedAt      *float64 `json:"resized_at,omitempty"`
	ResizeKind     string   `json:"resize_kind,omitempty"`
	ResizeNote     string   `json:"resize_note,omitempty"`
	ResizeFailures int      `json:"resize_failures,omitempty"`
	ResizeRetryAt  float64  `json:"resize_retry_at,omitempty"`
	ShrinkTold     string   `json:"shrink_told,omitempty"`
	UnfairTold     bool     `json:"unfair_told,omitempty"`

	atMin bool // planning only: a backfilled request starts at its MIN
}

// Usage tracks how a lease used an exclusive resource.
type Usage struct {
	Since     float64  `json:"since"`
	Observed  float64  `json:"observed"`
	Active    float64  `json:"active"`
	SampleAt  *float64 `json:"sample_at,omitempty"`
	IdleSince *float64 `json:"idle_since,omitempty"`
	Busy      *bool    `json:"busy,omitempty"`
}

// WaitKindAt is the current wait reason and when it began: [kind, time].
type WaitKindAt struct {
	Kind string
	At   float64
}

func (w WaitKindAt) MarshalJSON() ([]byte, error) { return json.Marshal([]any{w.Kind, w.At}) }

func (w *WaitKindAt) UnmarshalJSON(data []byte) error {
	var pair []json.RawMessage
	if err := json.Unmarshal(data, &pair); err != nil || len(pair) != 2 {
		return fmt.Errorf("wait_kind_at: want [kind, time]")
	}
	if err := json.Unmarshal(pair[0], &w.Kind); err != nil {
		return err
	}
	return json.Unmarshal(pair[1], &w.At)
}

// Message is an inbox message.
type Message struct {
	ID   int     `json:"id"`
	Time float64 `json:"time"`
	From string  `json:"from"`
	To   string  `json:"to"`
	Text string  `json:"text"`
}

// Lock is a named resource owned outside any lease (agent-coord lock).
type Lock struct {
	Agent   string   `json:"agent"`
	Reason  string   `json:"reason"`
	Since   float64  `json:"since"`
	PID     *int     `json:"pid"`
	Expires *float64 `json:"expires"`
}

// Watcher is an agent-wait process registered without a compute lease.
type Watcher struct {
	ID         string   `json:"id"`
	Agent      string   `json:"agent"`
	Label      string   `json:"label"`
	PID        int      `json:"pid"`
	Start      string   `json:"start"`
	OwnerPID   int      `json:"owner_pid"`
	OwnerStart string   `json:"owner_start"`
	Expires    float64  `json:"expires"`
	Expect     float64  `json:"expect"`
	Cores      float64  `json:"cores"`
	Mem        int64    `json:"mem"`
	KillAfter  *float64 `json:"kill_after,omitempty"`
}

// AgentSeen records when an agent last talked to the service.
type AgentSeen struct {
	LastSeen float64 `json:"last_seen"`
	Cwd      string  `json:"cwd,omitempty"`
}

// State is everything the service keeps: state.json, plus messages.jsonl
// and agents.json for its two bulky parts (sidefiles.go).
type State struct {
	Leases   []*Lease              `json:"leases"`
	Queue    []*Lease              `json:"queue"`
	Messages []*Message            `json:"messages,omitempty"` // messages.jsonl (read from older state files)
	Read     map[string]int        `json:"read"`
	Agents   map[string]*AgentSeen `json:"agents,omitempty"` // agents.json (read from older state files)
	Locks    map[string]*Lock      `json:"locks"`
	Watchers []*Watcher            `json:"watchers"`
	Next     int                   `json:"next"`
	Alerts   []*Alert              `json:"alerts,omitempty"`   // active alerts (alerts.go)
	Failures map[string][]float64  `json:"failures,omitempty"` // unattended runs' recent failures in a row
}

func newState() *State {
	return &State{Leases: []*Lease{}, Queue: []*Lease{}, Messages: []*Message{},
		Read: map[string]int{}, Agents: map[string]*AgentSeen{}, Locks: map[string]*Lock{},
		Watchers: []*Watcher{}, Next: 1}
}

// VM is a measured guest (QEMU, or WSL2/Hyper-V workers on Windows).
type VM struct {
	PID   int     `json:"pid"`
	Name  string  `json:"name"`
	Cores float64 `json:"cores"`
	Mem   int64   `json:"mem"`
}

// Sample is one host measurement (see measure).
type Sample struct {
	VMs       []VM
	Busy      float64
	Available int64
	CPUPSI    *float64
}

// ---------------------------------------------------------------- helpers

func ptr[T any](v T) *T { return &v }

// lastN is the last n items of list (all of them when n <= 0 or there are fewer).
func lastN[T any](list []T, n int) []T {
	if n > 0 && len(list) > n {
		return list[len(list)-n:]
	}
	return list
}

func human(size float64) string { return fmt.Sprintf("%.1fG", size/float64(GiB)) }

// g formats a number like Python's "{:g}".
func g(v float64) string {
	if v == math.Trunc(v) && math.Abs(v) < 1e15 {
		return fmt.Sprintf("%d", int64(v))
	}
	s := fmt.Sprintf("%.6g", v)
	if strings.Contains(s, "e") {
		return s
	}
	return s
}

func round(v float64, places int) float64 {
	p := math.Pow(10, float64(places))
	return math.RoundToEven(v*p) / p
}

// exclusiveMode is "machine" for --exclusive, "lock" for --exclusive-lock, else "".
func exclusiveMode(x *Lease) string {
	if x.Exclusive {
		return "machine"
	}
	if len(x.ExclusiveLocks) > 0 {
		return "lock"
	}
	return ""
}

func contains[T comparable](list []T, v T) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func intersects(a, b []string) bool {
	for _, x := range a {
		if contains(b, x) {
			return true
		}
	}
	return false
}

func dedupe(list []string) []string {
	out := []string{}
	for _, x := range list {
		if !contains(out, x) {
			out = append(out, x)
		}
	}
	return out
}

func remove[T comparable](list []T, v T) []T {
	for i, x := range list {
		if x == v {
			return append(list[:i:i], list[i+1:]...)
		}
	}
	return list
}

// waitKind is a stable category for a wait: the head's kind, or why a later
// request is held back (backfill rules, ship priority, the line).
func waitKind(kind string) string {
	if strings.HasPrefix(kind, "backfill held") {
		if strings.Contains(kind, "(ship priority)") {
			return "priority"
		}
		return "backfill"
	}
	if strings.HasPrefix(kind, "backfill") {
		return "line"
	}
	return kind
}
