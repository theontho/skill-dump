package main

import (
	"bufio"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
