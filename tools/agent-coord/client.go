package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"time"
)

// exitError ends the CLI: msg (if any) goes to stderr and the process exits
// with code. It is Python's SystemExit: SystemExit("text") exits 1 after
// printing, SystemExit(75) exits 75 silently.
type exitError struct {
	msg     string
	code    int
	service bool // the service answered with an error: not worth retrying
}

func (e *exitError) Error() string { return e.msg }

func fail(format string, args ...any) *exitError {
	return &exitError{msg: fmt.Sprintf(format, args...), code: 1}
}

// startHint tells how to start the service on this OS.
func startHint() string {
	switch goos {
	case "windows":
		return "Start it: agent-coord service start (agent-coord service status shows its log)"
	case "darwin":
		return "Start it: launchctl kickstart gui/$(id -u)/com.theontho.agent-coord"
	}
	return "Start it: systemctl --user start agent-coord"
}

// callFn is call, replaceable in tests.
var callFn = call

// call sends request; it retries for up to retry seconds while the service
// restarts. On Windows the default service is started on demand (never a
// private instance named by AGENT_COORD_RUNTIME_DIR: tests and trials start
// their own, and one started here would outlive them).
func call(request map[string]any, socketPath string, retry float64, autostart bool) (map[string]any, error) {
	deadline := time.Now().Add(time.Duration(retry * float64(time.Second)))
	started := false
	for {
		path := socketPath
		if path == "" {
			path = SocketPath
		}
		reply, err := rawCall(request, path)
		if err == nil {
			return reply, nil
		}
		if e, ok := err.(*exitError); ok && e.service {
			return nil, err
		}
		if windows && autostart && !started && socketPath == "" && SocketPath == defaultSocket &&
			os.Getenv("AGENT_COORD_RUNTIME_DIR") == "" {
			started = true
			startService()
			if d := time.Now().Add(20 * time.Second); d.After(deadline) {
				deadline = d
			}
		} else if !time.Now().Before(deadline) {
			return nil, err
		}
		if started {
			time.Sleep(500 * time.Millisecond)
		} else {
			time.Sleep(time.Second)
		}
	}
}

// request is call with the CLI's usual arguments (default socket, no retry).
func request(req map[string]any) (map[string]any, error) {
	return callFn(req, "", 0, true)
}

func rawCall(request map[string]any, socketPath string) (map[string]any, error) {
	unreachable := func(err error) error {
		return fail("agent-coord: the service isn't reachable (%v). %s", err, startHint())
	}
	var conn net.Conn
	var err error
	if windows {
		var endpoint struct {
			Port  json.Number `json:"port"`
			Token string      `json:"token"`
		}
		data, rerr := os.ReadFile(socketPath)
		if rerr != nil {
			return nil, unreachable(rerr)
		}
		if rerr = json.Unmarshal(data, &endpoint); rerr != nil {
			return nil, unreachable(rerr)
		}
		withToken := make(map[string]any, len(request)+1)
		for k, v := range request {
			withToken[k] = v
		}
		withToken["token"] = endpoint.Token
		request = withToken
		port, perr := strconv.Atoi(endpoint.Port.String())
		if perr != nil {
			return nil, unreachable(perr)
		}
		conn, err = net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 30*time.Second)
	} else {
		conn, err = net.DialTimeout("unix", socketPath, 30*time.Second)
	}
	if err != nil {
		return nil, unreachable(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	payload, err := marshal(request)
	if err != nil {
		return nil, unreachable(err)
	}
	if _, err = conn.Write(append(payload, '\n')); err != nil {
		return nil, unreachable(err)
	}
	data, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil && err != io.EOF {
		return nil, unreachable(err)
	}
	var reply map[string]any
	if err := json.Unmarshal(data, &reply); err != nil || reply == nil {
		if err == nil {
			err = fmt.Errorf("not an object")
		}
		// Cut off mid-reply, e.g. by a service restart.
		return nil, fail("agent-coord: no answer from the service (%v)", err)
	}
	if msg, ok := reply["error"]; ok {
		return nil, &exitError{msg: fmt.Sprintf("agent-coord: %v", msg), code: 1, service: true}
	}
	return reply, nil
}

// marshal encodes like json.dumps would for our purposes, without HTML escaping.
func marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func marshalIndent(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
	return string(bytes.TrimRight(buf.Bytes(), "\n"))
}
