//go:build !linux

package main

import "errors"

var errIsolationUnsupported = errors.New("update-ldcache isolation requires Linux (mount/PID namespaces, pivot_root)")

func reexecIsolated(_, _ string, _ []string) error { return errIsolationUnsupported }

func runIsolatedLdconfig(_, _ string, _ []string) error { return errIsolationUnsupported }
