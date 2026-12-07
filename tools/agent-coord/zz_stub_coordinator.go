package main

// TEMPORARY: stubs of the coordinator so other parts compile while it is
// being written. Deleted once it exists.

type Coordinator struct{}

func newCoordinator(stateFile string, opts Options) *Coordinator { return &Coordinator{} }
func (c *Coordinator) Handle(req map[string]any) map[string]any  { return map[string]any{} }
func (c *Coordinator) Tick()                                     {}
func (c *Coordinator) FinishJobs()                               {}
func (c *Coordinator) Prime(s Sample)                            {}
func compactJobs(dir, current string, keep int) error            { return nil }
