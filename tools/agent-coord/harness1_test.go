package main

import (
	"strings"
	"testing"
)

// ageLease moves a lease's field back by seconds (asked, granted, head_since).
func (f *fixture) ageLease(x *Lease, seconds float64, key string) {
	switch key {
	case "", "asked":
		x.Asked -= seconds
	case "granted":
		*x.Granted -= seconds
	case "head_since":
		*x.HeadSince -= seconds
	default:
		f.t.Fatalf("ageLease: unknown key %s", key)
	}
}

func (f *fixture) ageKey(r reply, seconds float64, key string) {
	f.ageLease(f.lease(r), seconds, key)
}

func (f *fixture) setAvailable(v int64) { f.available = v }

// logRuns records ended events for a partial lease like the Python tests'
// self.c._log("ended", x, run=..., **extra).
func (f *fixture) logEnded(x *Lease, extra map[string]any) {
	f.c.log("ended", x, extra)
}

func assertContains(t *testing.T, s any, sub string) {
	t.Helper()
	str, _ := s.(string)
	if !strings.Contains(str, sub) {
		t.Fatalf("%q does not contain %q", s, sub)
	}
}

func assertState(t *testing.T, r reply, want string) {
	t.Helper()
	if r["state"] != want {
		t.Fatalf("state %v, want %s (reply %v)", r["state"], want, r)
	}
}

func states(rs []reply) []string {
	out := []string{}
	for _, r := range rs {
		out = append(out, r["state"].(string))
	}
	return out
}

func assertStrings(t *testing.T, got, want []string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v, want %v", got, want)
	}
}
