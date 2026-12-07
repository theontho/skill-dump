package main

// TEMPORARY: stubs of the coordinator and history reader so other parts
// compile while they are being written. Deleted once they exist.

type Coordinator struct{}

func newCoordinator(stateFile string, opts Options) *Coordinator { return &Coordinator{} }
func (c *Coordinator) Handle(req map[string]any) map[string]any  { return map[string]any{} }
func (c *Coordinator) Tick()                                     {}
func (c *Coordinator) FinishJobs()                               {}
func (c *Coordinator) Prime(s Sample)                            {}
func compactJobs(dir, current string, keep int) error            { return nil }
func readHistory(since float64, path string) []map[string]any    { return nil }
func historyFiles(path string) []string                          { return nil }
func main()                                                      {}
