package main

// TEMPORARY: stubs of the platform layer so other parts compile while it is
// being written. Deleted once platform*.go exist.

import "os"

func alive(pid int) bool                                               { return pid > 0 }
func processStart(pid int) string                                      { return "" }
func signalProcess(pid int, start string, sig os.Signal, scope string) {}
func unitPID(name string) int                                          { return 0 }
func unitName(name string) (string, error)                             { return name, nil }
func readPidfile(path string) int                                      { return 0 }
func gpuUtilization() (float64, bool)                                  { return 0, false }
func gpuStats() (float64, int64, bool)                                 { return 0, 0, false }
func memTotal() int64                                                  { return 16 * GiB }
func memAvailable() int64                                              { return 8 * GiB }
func capacity() (float64, int64)                                       { return 8, memTotal() - ReserveMem }
func treePIDs(pid int) []int                                           { return []int{pid} }
func treeFootprint(pid int) int64                                      { return 0 }
func treeCPUSeconds(pid int) (float64, bool)                           { return 0, false }
func scopeMemory(pid int) (int64, *int64, bool)                        { return 0, nil, false }
func cpuPressure() *float64                                            { return nil }
func leaseCgroups(pid int, managed bool) map[string]bool               { return nil }
func cgroupStats(group string) map[string]int64                        { return nil }
func measure(sample float64) Sample                                    { return Sample{} }
func loadAverage() []float64                                           { return nil }
func mountOf(path string) string                                       { return "/" }
func diskFree(mount string) int64                                      { return 0 }
func archiveMounts() []string                                          { return nil }
func archiveWrites(cmd []string, cwd string, mounts []string) []string { return nil }
func treeBytes(path string) int64                                      { return 0 }
func removeTree(path string)                                           {}
func ownedDir(path string) bool                                        { return false }
func privateTmp(leaseID, root string) string                           { return "" }
func gitRepo(cwd string) string                                        { return "" }
func defaultAgent() string                                             { return "unknown" }
func noCoreDumps()                                                     {}
func newCommandGuard() CommandGuard                                    { return nil }
func lowPriority(cmd []string) []string                                { return cmd }
func systemdLimits(cores float64, mem int64) []string                  { return nil }
func spawnBackground(cmd []string, cwd string, log *os.File) error     { return nil }
func startCaps(root int, cores float64, mem int64, notify func(kind, text string)) Caps {
	return nil
}
func spawnLimited(cmd []string, cores float64, mem int64, env []string, opts SpawnOptions) (*os.Process, func(), error) {
	return nil, func() {}, nil
}
