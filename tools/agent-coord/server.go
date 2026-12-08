package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// serve answers requests until SIGTERM or SIGINT. On Windows socketPath is
// the endpoint file, and a second server for the same endpoint exits at once.
func serve(socketPath, stateFile string, opts Options) error {
	// A long-running service: keep the heap near what it uses (GOMEMLIMIT
	// overrides).
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(ServiceMemoryLimit)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	// The service resizes elastic leases' scopes itself, on its worker, and
	// reads the optional elastic-lease configuration.
	if opts.ConfigFile == "" {
		opts.ConfigFile = ConfigFile
	}
	if opts.Resize == nil {
		opts.Resize = resizeScope
		opts.ResizeAsync = true
	}
	return serveContext(ctx, socketPath, stateFile, opts, nil)
}

// serveContext serves until ctx is done; ready (if any) is closed once the
// socket accepts requests.
//
// Requests are one JSON object per connection and line. They are decoded
// into map[string]any, so every number reaches Coordinator.Handle as a
// float64 (as Python's json would give int or float, Handle converts).
func serveContext(ctx context.Context, socketPath, stateFile string, opts Options, ready chan<- struct{}) error {
	if socketPath == "" {
		socketPath = SocketPath
	}
	if stateFile == "" {
		stateFile = StateFile
	}
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o700); err != nil {
		return fail("agent-coord: %v", err)
	}
	var releaseInstance func()
	if windows {
		var ok bool
		if releaseInstance, ok = claimInstance(socketPath); !ok {
			fmt.Fprintf(stdout, "agent-coord: already serving %s\n", socketPath)
			return nil
		}
		defer releaseInstance()
	} else {
		_ = os.Remove(socketPath)
	}
	if linux && socketPath == SocketPath && stateFile == StateFile &&
		os.Getenv("AGENT_COORD_RUNTIME_DIR") == "" && os.Getenv("AGENT_COORD_STATE_DIR") == "" &&
		opts.CommandGuard == nil {
		opts.CommandGuard = newCommandGuard()
	}
	coordinator := newCoordinator(stateFile, opts)
	// Load what was learned now, not on the first request; a rebuild from the
	// history leaves garbage behind, so hand that memory back to the system.
	coordinator.mu.Lock()
	coordinator.loadSamples()
	coordinator.mu.Unlock()
	debug.FreeOSMemory()

	var listener net.Listener
	var err error
	if windows {
		listener, err = net.Listen("tcp", "127.0.0.1:0")
	} else {
		listener, err = net.Listen("unix", socketPath)
	}
	if err != nil {
		return fail("agent-coord: cannot listen on %s: %v", socketPath, err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	token := ""
	if windows {
		buf := make([]byte, 16)
		_, _ = rand.Read(buf)
		token = hex.EncodeToString(buf)
		port := listener.Addr().(*net.TCPAddr).Port
		if err := writeEndpoint(socketPath, map[string]any{"port": port, "token": token, "pid": os.Getpid()}); err != nil {
			listener.Close()
			return fail("agent-coord: %v", err)
		}
		defer removeEndpoint(socketPath)
	} else {
		_ = os.Chmod(socketPath, 0o600)
	}

	// Measure before answering anyone: admission needs real numbers, and the
	// smoothed CPU starts from a real reading rather than zero.
	measureNow := opts.Measure
	if measureNow == nil {
		measureNow = func() Sample { return measure(1.0) }
	}
	coordinator.Prime(measureNow())
	sweepLeaseFiles(filepath.Join(filepath.Dir(socketPath), "leases"))
	if opts.ResizeAsync {
		go coordinator.runResizer(ctx.Done())
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // the ticker
		defer wg.Done()
		for {
			func() {
				defer func() {
					if r := recover(); r != nil {
						fmt.Fprintf(os.Stderr, "agent-coord: tick failed: %v\n", r)
					}
				}()
				coordinator.Tick()
			}()
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Duration(Tick * float64(time.Second))):
			}
		}
	}()
	go func() {
		<-ctx.Done()
		listener.Close()
	}()
	fmt.Fprintf(stdout, "agent-coord: serving on %s\n", socketPath)
	if ready != nil {
		close(ready)
	}
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				break
			}
			fmt.Fprintf(os.Stderr, "agent-coord: accept: %v\n", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		go handleConn(conn, coordinator, token, cancel)
	}
	wg.Wait()
	coordinator.FinishJobs() // records of leases that just ended
	coordinator.Flush()
	if windows {
		fmt.Fprintln(stdout, "agent-coord: stopped")
	}
	return nil
}

func handleConn(conn net.Conn, coordinator *Coordinator, token string, shutdown func()) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Minute))
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	var reply map[string]any
	if err != nil && len(line) == 0 {
		reply = map[string]any{"error": fmt.Sprintf("bad request: %v", err)}
	} else {
		reply = answer(line, coordinator, token, shutdown)
	}
	data, err := marshal(reply)
	if err != nil {
		data, _ = marshal(map[string]any{"error": fmt.Sprintf("bad reply: %v", err)})
	}
	_, _ = conn.Write(append(data, '\n'))
}

func answer(line []byte, coordinator *Coordinator, token string, shutdown func()) (reply map[string]any) {
	var req map[string]any
	if err := json.Unmarshal(line, &req); err != nil {
		return map[string]any{"error": fmt.Sprintf("bad request: %v", err)}
	}
	if req == nil {
		return map[string]any{"error": "bad request: not an object"}
	}
	if windows {
		given := str(req["token"])
		delete(req, "token")
		if subtle.ConstantTimeCompare([]byte(given), []byte(token)) != 1 {
			return map[string]any{"error": "bad token (is another service using this endpoint?)"}
		}
		if req["op"] == "shutdown" {
			go shutdown()
			return map[string]any{"stopping": os.Getpid()}
		}
	}
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "agent-coord: request failed: %v\n", r)
			reply = map[string]any{"error": fmt.Sprintf("bad request: %v", r)}
		}
	}()
	op := str(req["op"])
	requests.count(op)
	if op == "profile" {
		return profile(coordinator, req)
	}
	return coordinator.Handle(req)
}

// requests counts requests by op, for profile.
var requests = &opCounter{counts: map[string]int64{}}

type opCounter struct {
	sync.Mutex
	counts map[string]int64
}

func (o *opCounter) count(op string) {
	o.Lock()
	o.counts[op]++
	o.Unlock()
}

func (o *opCounter) snapshot() map[string]int64 {
	o.Lock()
	defer o.Unlock()
	out := map[string]int64{}
	for k, v := range o.counts {
		out[k] = v
	}
	return out
}

// profile writes a CPU profile of the next "seconds" (1-300, default 30) to
// the state directory and returns its path with the requests by op that
// arrived meanwhile; with "kind":"heap", a heap profile (after a GC) at once
// with the service's memory. It runs outside the coordinator's lock.
func profile(c *Coordinator, req map[string]any) map[string]any {
	if req["kind"] == "heap" {
		runtime.GC()
		path := filepath.Join(filepath.Dir(c.stateFile), fmt.Sprintf("heap-%d.pprof", time.Now().Unix()))
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return map[string]any{"error": err.Error()}
		}
		defer f.Close()
		if err := pprof.WriteHeapProfile(f); err != nil {
			return map[string]any{"error": err.Error()}
		}
		return map[string]any{"path": path, "memory": serviceMemory()}
	}
	seconds := 30.0
	if v, ok := req["seconds"].(float64); ok {
		seconds = v
	}
	if seconds < 1 || seconds > 300 {
		return map[string]any{"error": "seconds must be 1-300"}
	}
	path := filepath.Join(filepath.Dir(c.stateFile), fmt.Sprintf("cpu-%d.pprof", time.Now().Unix()))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	defer f.Close()
	if err := pprof.StartCPUProfile(f); err != nil {
		os.Remove(path)
		return map[string]any{"error": err.Error()}
	}
	before := requests.snapshot()
	time.Sleep(time.Duration(seconds * float64(time.Second)))
	pprof.StopCPUProfile()
	after := requests.snapshot()
	counts := map[string]any{}
	for op, n := range after {
		if d := n - before[op]; d > 0 && op != "profile" {
			counts[op] = float64(d)
		}
	}
	return map[string]any{"path": path, "seconds": seconds, "requests": counts}
}

func writeEndpoint(path string, data map[string]any) error {
	payload, err := json.Marshal(data)
	if err != nil {
		return err
	}
	tmp := path + "." + strconv.Itoa(os.Getpid()) + ".tmp"
	if err := os.WriteFile(tmp, payload, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// removeEndpoint removes the endpoint file if it still names this process.
func removeEndpoint(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var endpoint map[string]any
	if json.Unmarshal(data, &endpoint) != nil {
		return
	}
	if pid, ok := num(endpoint["pid"]); ok && int(pid) == os.Getpid() {
		_ = os.Remove(path)
	}
}
