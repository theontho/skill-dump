package main

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestCheckHostsRanksMachinesThatCanStartTheJobFirst(t *testing.T) {
	stdoutBuf, _ := captureOutput(t)
	saved := commandOutput
	defer func() { commandOutput = saved }()
	var remote []string
	commandOutput = func(argv []string, _ time.Duration) (string, error) {
		remote = append(remote, argv[len(argv)-1])
		switch argv[len(argv)-2] {
		case "busy":
			return `{"ok":false,"reason":"1.0 of 12 cores free","free":{"cores":1,"mem":1073741824},"queue":3}` + "\n",
				errors.New("exit status 1")
		case "idle":
			return `{"ok":true,"reason":null,"free":{"cores":14.5,"mem":34359738368},"queue":0}` + "\n", nil
		case "roomy":
			return `{"ok":true,"reason":null,"free":{"cores":20,"mem":34359738368},"queue":0}` + "\n", nil
		}
		return "", errors.New("ssh: connect to host gone: Connection refused")
	}
	a, err := parseArgs([]string{"check", "--cores=4", "--mem=8G", "--label=it's a gate", "--hosts", "busy,gone,idle,roomy"})
	if err != nil {
		t.Fatal(err)
	}
	code, err := cmdCheck(a)
	if err != nil || code != 0 {
		t.Fatalf("code %d err %v", code, err)
	}
	lines := strings.Split(strings.TrimSpace(stdoutBuf.String()), "\n")
	order := []string{}
	for _, l := range lines[1:] {
		order = append(order, strings.Fields(l)[0])
	}
	if strings.Join(order, ",") != "roomy,idle,busy,gone" {
		t.Fatalf("order %v:\n%s", order, stdoutBuf.String())
	}
	if !strings.Contains(lines[3], "1.0 of 12 cores free") || !strings.Contains(lines[4], "Connection refused") {
		t.Fatalf("reasons:\n%s", stdoutBuf.String())
	}
	if !strings.Contains(remote[0], `'--label=it'\''s a gate'`) || !strings.Contains(remote[0], "'--json'") ||
		!strings.Contains(remote[0], `PATH="$HOME/.local/bin:$PATH"`) {
		t.Fatalf("remote command %q", remote[0])
	}
}

func TestCheckRepliesCarryFreeCapacity(t *testing.T) {
	f := newFixture(t)
	f.ask(3)
	r := f.c.Handle(m("op", "check", "agent", "a", "cores", 1.0, "mem", float64(GiB)))
	free, _ := r["free"].(map[string]any)
	if free == nil || fv(free["cores"]) != 5 || r["queue"] != 0 {
		t.Fatalf("check reply %v", r)
	}
}
