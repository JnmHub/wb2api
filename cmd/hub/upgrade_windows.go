//go:build windows

package main

import (
	"fmt"
	"net"
	"os"
	"os/exec"

	"wb2api/internal/updates"
)

// bootstrapIfUpdated removes any leftover ".old" backup binary from a previous
// Windows self-update.
func bootstrapIfUpdated(_, _ string) {
	updates.CleanupOldExecutable()
}

func listenHTTP(addr string) (net.Listener, bool, error) {
	ln, err := net.Listen("tcp", addr)
	return ln, false, err
}

// execZeroDowntime drains all in-flight HTTP requests, flushes/closes all
// stores (releasing the listening port), spawns the newly installed binary with
// the exact same arguments and environment, and exits cleanly.
func execZeroDowntime(targetBin string, _ net.Listener, shutdown func()) error {
	if _, err := os.Stat(targetBin); err != nil {
		return fmt.Errorf("target binary unavailable: %w", err)
	}
	shutdown()

	cmd := exec.Command(targetBin, os.Args[1:]...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = os.Environ()
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start updated binary %s: %w", targetBin, err)
	}
	os.Exit(0)
	return nil
}
