//go:build !windows

package main

// The service command and on-demand start are Windows-only: elsewhere
// systemd (Linux) or launchd (macOS) runs the service.

func startService() {}

func claimInstance(string) (func(), bool) { return func() {}, true }

func cmdService(action string) (int, error) {
	return 0, fail("agent-coord service is for Windows; here use systemctl --user %s agent-coord", action)
}
