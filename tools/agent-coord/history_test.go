package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func reportRecord(label string, extra map[string]any) map[string]any {
	r := map[string]any{"v": 1.0, "id": "L1", "t": 1.0, "as": "a", "lb": label, "repo": "r", "c": 4.0,
		"m": float64(8 * GiB), "w": 60.0, "wk": "cores", "r": 120.0, "x": 0.0}
	for k, v := range extra {
		r[k] = v
	}
	return r
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-7 }

func TestSummaryAndSuggestions(t *testing.T) {
	var records []map[string]any
	for _, cp := range []float64{1, 1, 1, 1, 2} {
		records = append(records, reportRecord("t", map[string]any{"cp": cp, "ca": cp / 2, "mu": float64(GiB)}))
	}
	rows := summarizeJobs(records, "label")
	if len(rows) != 1 {
		t.Fatalf("rows: %v", rows)
	}
	row := rows[0]
	if row["group"] != "t" || row["jobs"] != 5 || row["wait_total_s"] != 300.0 || row["cores_peak_p90"] != 2.0 {
		t.Fatalf("row: %v", row)
	}
	if by := row["wait_by_reason_s"].(map[string]any); len(by) != 1 || by["cores"] != 300.0 {
		t.Fatalf("wait_by_reason_s: %v", by)
	}
	if row["suggest_cores"] != 2.5 { // 2.0 + 15%, rounded up to a half core
		t.Fatalf("suggest_cores: %v", row["suggest_cores"])
	}
	if row["suggest_mem"] != int64(1.5*float64(GiB)) { // 1G x 1.25 -> 1.5G
		t.Fatalf("suggest_mem: %v", row["suggest_mem"])
	}
	if !near(row["efficiency"].(float64), 0.15) || row["cores_used_avg"] != 0.6 {
		t.Fatalf("efficiency/used: %v %v", row["efficiency"], row["cores_used_avg"])
	}
}

func TestSuggestionsConservativeAfterKillsAndCappedAtRequest(t *testing.T) {
	var records []map[string]any
	for i := 0; i < 4; i++ {
		records = append(records, reportRecord("t", map[string]any{"cp": 4.0, "mu": float64(GiB)}))
	}
	records = append(records, reportRecord("t", map[string]any{"x": 137.0, "sg": 9.0, "ok": 1.0, "mu": float64(GiB)}))
	row := summarizeJobs(records, "label")[0]
	if row["suggest_cores"] != 4.0 || row["suggest_mem"] != 10*GiB {
		t.Fatalf("suggestions: %v %v", row["suggest_cores"], row["suggest_mem"])
	}
	if row["oom_kills"] != 1.0 || row["killed"] != 1 {
		t.Fatalf("kills: %v %v", row["oom_kills"], row["killed"])
	}
	if sig := row["signals"].(map[string]any); len(sig) != 1 || sig["KILL"] != 1 {
		t.Fatalf("signals: %v", sig)
	}
	few := []map[string]any{reportRecord("t", map[string]any{"cp": 1.0}), reportRecord("t", map[string]any{"cp": 1.0})}
	if _, ok := summarizeJobs(few, "label")[0]["suggest_cores"]; ok {
		t.Fatal("suggested cores from two runs")
	}
}

func TestReservedLeasesAndGrouping(t *testing.T) {
	records := []map[string]any{
		reportRecord("t", map[string]any{"cp": 0.0, "mu": 0.0, "rs": 1.0}),
		reportRecord("u", map[string]any{"as": "b", "repo": "q"}),
	}
	rows := map[string]map[string]any{}
	for _, row := range summarizeJobs(records, "label") {
		rows[row["group"].(string)] = row
	}
	if rows["t"]["cores_peak_p90"] != nil {
		t.Fatalf("reserved lease counted: %v", rows["t"])
	}
	groups := func(by string) string {
		var names []string
		for _, row := range summarizeJobs(records, by) {
			names = append(names, row["group"].(string))
		}
		sortStrings(names)
		return strings.Join(names, ",")
	}
	if groups("as") != "a,b" || groups("repo") != "q,r" {
		t.Fatalf("grouping: %s %s", groups("as"), groups("repo"))
	}
}

func sortStrings(s []string) {
	for i := range s {
		for j := i + 1; j < len(s); j++ {
			if s[j] < s[i] {
				s[i], s[j] = s[j], s[i]
			}
		}
	}
}

func event(base map[string]any, extra map[string]any) map[string]any {
	e := map[string]any{}
	for k, v := range base {
		e[k] = v
	}
	for k, v := range extra {
		e[k] = v
	}
	return e
}

func TestHistoryEventsBecomeRecords(t *testing.T) {
	base := map[string]any{"id": "L7", "agent": "a", "label": "t", "cores": 4.0, "mem": float64(GiB)}
	events := []map[string]any{
		event(base, map[string]any{"time": 100.0, "event": "requested"}),
		event(base, map[string]any{"time": 101.0, "event": "waiting", "kind": "mem"}),
		event(base, map[string]any{"time": 110.0, "event": "waiting", "kind": "cores"}),
		event(base, map[string]any{"time": 200.0, "event": "started", "wait": 100.0}),
		event(base, map[string]any{"time": 290.0, "event": "ended", "wait": 100.0, "run": 90.0, "code": 134.0,
			"cores_peak": 2.5, "mem_peak": float64(GiB)}),
	}
	recs := jobsFromHistory(events)
	if len(recs) != 1 {
		t.Fatalf("records: %v", recs)
	}
	rec := recs[0]
	if rec["wk"] != "cores" || rec["sg"] != 6 || rec["cps"] != 2.5 || rec["mu"] != float64(GiB) ||
		rec["w"] != 100.0 || rec["r"] != 90.0 {
		t.Fatalf("record: %v", rec)
	}
}

func captureOutput(t *testing.T) (*bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	var o, e bytes.Buffer
	oldOut, oldErr := stdout, stderr
	stdout, stderr = &o, &e
	t.Cleanup(func() { stdout, stderr = oldOut, oldErr })
	return &o, &e
}

func TestReportCommandMergesJobRecordsAndHistory(t *testing.T) {
	now := float64(time.Now().Unix())
	jobs := []map[string]any{reportRecord("t", map[string]any{"id": "L1", "t": now, "cp": 2.0, "ca": 1.0, "mu": float64(GiB)})}
	ended := func(id string) map[string]any {
		return map[string]any{"time": now, "event": "ended", "id": id, "agent": "a", "label": "t", "cores": 4.0,
			"mem": float64(GiB), "wait": 5.0, "run": 5.0, "code": 0.0}
	}
	events := []map[string]any{ended("L1"), ended("L2")}
	oldJobs, oldHistory := readJobsFn, readHistoryFn
	readJobsFn = func(float64, string) []map[string]any { return append([]map[string]any(nil), jobs...) }
	readHistoryFn = func(float64, string) []map[string]any { return events }
	t.Cleanup(func() { readJobsFn, readHistoryFn = oldJobs, oldHistory })
	t.Setenv("AGENT_COORD_AS", "tester")
	for _, argv := range [][]string{{"report", "--json"}, {"report", "--by", "as"}} {
		o, _ := captureOutput(t)
		if code := run(argv); code != 0 {
			t.Fatalf("%v: exit %d", argv, code)
		}
		if argv[1] == "--json" {
			var report map[string]any
			if err := json.Unmarshal(o.Bytes(), &report); err != nil {
				t.Fatal(err)
			}
			groups := report["groups"].([]any)
			if report["jobs"] != 2.0 || groups[0].(map[string]any)["jobs"] != 2.0 {
				t.Fatalf("report: %v", report)
			}
		} else if !strings.Contains(o.String(), "2 jobs in 30 days") || !strings.Contains(o.String(), "SUGGEST") {
			t.Fatalf("report text: %s", o.String())
		}
	}
}

func TestReadJobsReadsGzippedMonthsSince(t *testing.T) {
	dir := t.TempDir()
	write := func(name, id string, ts float64) {
		data, _ := json.Marshal(map[string]any{"id": id, "t": ts})
		path := filepath.Join(dir, name)
		if strings.HasSuffix(name, ".gz") {
			f, _ := os.Create(path)
			gz := gzip.NewWriter(f)
			gz.Write(append(data, '\n'))
			gz.Close()
			f.Close()
			return
		}
		os.WriteFile(path, append(data, '\n'), 0o600)
	}
	oct := float64(time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC).Unix())
	nov := float64(time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC).Unix())
	write("2026-10.jsonl.gz", "oct", oct)
	write("2026-11.jsonl", "nov", nov)
	write("notes.jsonl", "junk", nov)
	if got := readJobs(0, dir); len(got) != 2 || got[0]["id"] != "oct" || got[1]["id"] != "nov" {
		t.Fatalf("all: %v", got)
	}
	since := float64(time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC).Unix())
	if got := readJobs(since, dir); len(got) != 1 || got[0]["id"] != "nov" {
		t.Fatalf("since: %v", got)
	}
}

func TestReadHistoryOldestFirstAcrossRotations(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "history.jsonl")
	os.WriteFile(path+".2", []byte(`{"time": 1, "event": "a"}`+"\n"), 0o600)
	os.WriteFile(path+".1", []byte(`{"time": 2, "event": "b"}`+"\nnot json\n"), 0o600)
	os.WriteFile(path, []byte(`{"time": 3, "event": "c"}`+"\n"), 0o600)
	var names []string
	for _, e := range readHistory(0, path) {
		names = append(names, e["event"].(string))
	}
	if strings.Join(names, "") != "abc" {
		t.Fatalf("order: %v", names)
	}
	if got := readHistory(2, path); len(got) != 2 {
		t.Fatalf("since: %v", got)
	}
}

func TestPeaksSuggestsMemoryPerLabel(t *testing.T) {
	ended := func(label string, peak float64, extra map[string]any) map[string]any {
		e := map[string]any{"event": "ended", "label": label, "mem_peak": peak, "mem": float64(4 * GiB),
			"code": 0.0, "time": 1.0}
		for k, v := range extra {
			e[k] = v
		}
		return e
	}
	events := []map[string]any{
		ended("gate:a", float64(GiB), map[string]any{"cores_peak": 1.5}),
		ended("gate:a", float64(2*GiB), nil),
		ended("gate:b", float64(GiB), map[string]any{"reserve": true}),
		ended("other", float64(GiB), nil),
		{"event": "started", "label": "gate:a"},
	}
	found := peaks(events, "gate:", 10)
	if len(found) != 1 {
		t.Fatalf("labels: %v", found)
	}
	p := found["gate:a"]
	if p["runs"] != 2 || p["ok"] != 2 || p["mem_peak_max"] != float64(2*GiB) || p["cores_peak_max"] != 1.5 ||
		p["suggest_mem"] != math.Ceil(float64(2*GiB)*1.15) {
		t.Fatalf("peaks: %v", p)
	}
	if got := peaks(events, "gate:", 1)["gate:a"]; got["runs"] != 1 || got["mem_peak_last"] != float64(2*GiB) {
		t.Fatalf("last: %v", got)
	}
}

func TestReportListsTheLongestWaitsAndWhatHeldThemUp(t *testing.T) {
	stdoutBuf, _ := captureOutput(t)
	longestWaits([]map[string]any{
		{"id": "L1", "lb": "short", "as": "a", "w": 30.0},
		{"id": "L2", "lb": "gate", "as": "ship", "w": 1800.0, "wk": "exclusive",
			"wq": map[string]any{"exclusive": 1500.0, "cores": 300.0}},
		{"id": "L3", "lb": "build", "as": "b", "w": 600.0, "wk": "mem"},
	}, 5)
	got := stdoutBuf.String()
	if !strings.Contains(got, "LONGEST WAITS") || strings.Contains(got, "L1 ") ||
		!strings.Contains(got, "cores 5m, exclusive 25m") ||
		strings.Index(got, "L2") > strings.Index(got, "L3") {
		t.Fatalf("report:\n%s", got)
	}
}
