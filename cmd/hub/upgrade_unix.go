//go:build unix

package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"

	"wb2api/internal/updates"
)

const (
	envUpgradeFD           = "WB_UPGRADE_FD"
	envUpgradeBootstrapped = "WB_UPGRADE_BOOTSTRAPPED"
)

// bootstrapIfUpdated execs into a newer verified binary cached under
// <accountsDir>/.updates when a non-root Docker container restarts after an
// in-container self-update.
func bootstrapIfUpdated(accountsDir, currentVersion string) {
	if os.Getenv(envUpgradeBootstrapped) == "1" || os.Getenv(envUpgradeFD) != "" {
		return
	}
	target, ok := updates.BootstrapBinary(accountsDir, currentVersion)
	if !ok || target == "" {
		return
	}
	argv := append([]string{target}, os.Args[1:]...)
	env := withEnvOverrides(os.Environ(), map[string]string{
		envUpgradeBootstrapped: "1",
	})
	_ = syscall.Exec(target, argv, env)
}

// listenHTTP adopts an inherited listening socket FD across a zero-downtime
// execve upgrade when WB_UPGRADE_FD is present, or opens a fresh TCP listener.
func listenHTTP(addr string) (net.Listener, bool, error) {
	raw := strings.TrimSpace(os.Getenv(envUpgradeFD))
	if raw == "" {
		ln, err := net.Listen("tcp", addr)
		return ln, false, err
	}
	_ = os.Unsetenv(envUpgradeFD)
	fd, err := strconv.Atoi(raw)
	if err != nil || fd < 3 {
		ln, lerr := net.Listen("tcp", addr)
		return ln, false, lerr
	}
	f := os.NewFile(uintptr(fd), "wb2api-inherited-listener")
	if f == nil {
		ln, lerr := net.Listen("tcp", addr)
		return ln, false, lerr
	}
	ln, err := net.FileListener(f)
	_ = f.Close()
	if err != nil {
		ln, lerr := net.Listen("tcp", addr)
		return ln, false, lerr
	}
	return ln, true, nil
}

// execZeroDowntime preserves the active TCP listening socket across an
// in-place execve:
//  1. Duplicates the listening socket FD BEFORE srv.Shutdown closes tcpLn so
//     the kernel keeps accepting TCP SYNs into the socket backlog (zero
//     ECONNREFUSED during drain and restart).
//  2. Drains in-flight HTTP/SSE requests and flushes/closes sessions, SQLite,
//     Redis and PostgreSQL cleanly.
//  3. Calls POSIX dup(2) to obtain a non-CLOEXEC FD and invokes syscall.Exec,
//     replacing the process image in place (keeping PID 1 alive in Docker and
//     keeping MainPID unchanged under systemd).
func execZeroDowntime(targetBin string, ln net.Listener, shutdown func()) error {
	if _, err := os.Stat(targetBin); err != nil {
		return fmt.Errorf("target binary unavailable: %w", err)
	}
	tcpLn, ok := ln.(*net.TCPListener)
	if !ok {
		return errors.New("active listener is not a TCP listener")
	}
	lnFile, err := tcpLn.File()
	if err != nil {
		return fmt.Errorf("duplicate listener fd: %w", err)
	}

	// Drain in-flight requests and flush/close all storage while lnFile holds
	// the listening socket open in the kernel.
	shutdown()

	// POSIX dup(2) returns a new FD with FD_CLOEXEC cleared so it survives execve.
	inheritFD, err := syscall.Dup(int(lnFile.Fd()))
	_ = lnFile.Close()
	if err != nil {
		return fmt.Errorf("dup listener fd for exec: %w", err)
	}

	argv := append([]string{targetBin}, os.Args[1:]...)
	env := withEnvOverrides(os.Environ(), map[string]string{
		envUpgradeFD:           strconv.Itoa(inheritFD),
		envUpgradeBootstrapped: "1",
	})
	if err := syscall.Exec(targetBin, argv, env); err != nil {
		_ = syscall.Close(inheritFD)
		return fmt.Errorf("exec %s: %w", targetBin, err)
	}
	return nil
}

func withEnvOverrides(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if ok {
			if _, drop := overrides[k]; drop {
				continue
			}
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}
