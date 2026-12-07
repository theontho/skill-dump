package main

import (
	"bufio"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestServeSpeaksOneJSONLinePerConnection(t *testing.T) {
	if windows {
		t.Skip("Unix socket")
	}
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "sock")
	ctx, cancel := context.WithCancel(context.Background())
	ready, done := make(chan struct{}), make(chan error, 1)
	captureOutput(t)
	go func() {
		done <- serveContext(ctx, sock, filepath.Join(dir, "state.json"), Options{
			Measure: func() Sample { return Sample{Available: 64 * GiB} },
		}, ready)
	}()
	<-ready
	defer func() { cancel(); <-done }()
	if info, err := os.Stat(sock); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("socket: %v %v", info, err)
	}
	if _, err := rawCall(map[string]any{"op": "ping"}, sock); err != nil {
		t.Fatalf("ping: %v", err)
	}
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	conn.Write([]byte("not json\n"))
	line, _ := bufio.NewReader(conn).ReadString('\n')
	conn.Close()
	if !strings.Contains(line, `"error":"bad request:`) {
		t.Fatalf("reply: %q", line)
	}
}

func TestProfileOpWritesACPUProfileAndCountsRequests(t *testing.T) {
	c := newCoordinator(filepath.Join(t.TempDir(), "state.json"), Options{
		Measure:  func() Sample { return Sample{Available: 64 * GiB} },
		Capacity: func() (float64, int64) { return 8, 16 * GiB },
	})
	done := make(chan map[string]any)
	go func() { done <- answer([]byte(`{"op":"profile","seconds":1}`), c, "", func() {}) }()
	time.Sleep(200 * time.Millisecond)
	answer([]byte(`{"op":"ping","agent":"a"}`), c, "", func() {})
	answer([]byte(`{"op":"ping","agent":"a"}`), c, "", func() {})
	r := <-done
	info, err := os.Stat(str(r["path"]))
	if err != nil || info.Size() == 0 {
		t.Fatalf("profile %v: %v", r, err)
	}
	if counts, _ := r["requests"].(map[string]any); counts["ping"] != 2.0 {
		t.Fatalf("requests %v", r["requests"])
	}
	if r := answer([]byte(`{"op":"profile","seconds":0}`), c, "", func() {}); r["error"] == nil {
		t.Fatalf("seconds 0 accepted: %v", r)
	}
}
