package main

import (
	"strings"
	"testing"
)

func TestGrantsWhatFitsAndQueuesTheRest(t *testing.T) {
	f := newFixture(t)
	assertEq(t, f.ask(6)["state"], any("granted"))
	waiting := f.ask(4, m("agent", "b"))
	assertEq(t, waiting["state"], any("waiting"))
	if !strings.Contains(waiting["reason"].(string), "2.0 of 8 cores free") {
		t.Fatal(waiting["reason"])
	}
}

func TestReleaseLetsTheNextInLineStart(t *testing.T) {
	f := newFixture(t)
	first := f.ask(6)
	second := f.ask(4, m("agent", "b"))
	f.c.Handle(m("op", "release", "id", first["id"]))
	assertEq(t, f.poll(second), "granted")
}
