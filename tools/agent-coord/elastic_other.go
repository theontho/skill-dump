//go:build !linux

package main

// Elastic leases are resized through systemd user scopes, so only on Linux.
// Elsewhere a MIN:MAX request is granted its MIN and is fixed from the start.

func hasScopes() bool                              { return false }
func resizeScope(scope string, cores float64) bool { return false }
func scopeExists(pid int, scope string) bool       { return false }
func processCwd(pid int) string                    { return "" }
