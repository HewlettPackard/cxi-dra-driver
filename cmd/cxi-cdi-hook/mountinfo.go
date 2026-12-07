package main

import (
	"bufio"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// mountEntry is the subset of a /proc/self/mountinfo line the hook needs to
// decide which mounts below the container rootfs to detach.
type mountEntry struct {
	mountPoint string
	fsType     string
}

// parseMountinfo reads proc_pid_mountinfo(5) lines. Fields are
// space-separated with the mount point in field 5; a variable number of
// optional fields follows until a lone "-", after which the filesystem type
// is the first field. Mount points escape space, tab, newline and backslash
// as octal (\040 etc.), which is undone here so the paths can be passed to
// umount(2) and lstat(2) directly.
func parseMountinfo(r io.Reader) ([]mountEntry, error) {
	var entries []mountEntry
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Fields(line)
		sep := -1
		for i, f := range fields {
			if f == "-" {
				sep = i
				break
			}
		}
		if sep < 5 || sep+1 >= len(fields) {
			return nil, fmt.Errorf("malformed mountinfo line: %q", line)
		}
		entries = append(entries, mountEntry{
			mountPoint: unescapeMountinfo(fields[4]),
			fsType:     fields[sep+1],
		})
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("reading mountinfo: %w", err)
	}
	return entries, nil
}

func unescapeMountinfo(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// submountsToDetach returns the mount points strictly below rootPath that
// must be detached before ldconfig may chroot into it, deepest first. A
// mount is kept only when it sits under one of the folders ldconfig is asked
// to index, is a regular file (the per-library read-only binds the driver's
// CDI env spec creates) and is not procfs or sysfs - a hostPath volume could
// place either anywhere. Everything else, including directory binds, is
// detached: ldconfig has no business reading pod volumes, and a procfs
// anywhere beneath the chroot would expose /proc/<pid>/root magic links to
// the host filesystem.
func submountsToDetach(mounts []mountEntry, rootPath string, folders []string, isRegular func(string) bool) []string {
	rootPrefix := strings.TrimSuffix(rootPath, "/") + "/"
	var keepPrefixes []string
	for _, f := range folders {
		keepPrefixes = append(keepPrefixes, filepath.Join(rootPath, f)+"/")
	}

	var detach []string
	for _, m := range mounts {
		if !strings.HasPrefix(m.mountPoint, rootPrefix) {
			continue
		}
		if keepMount(m, keepPrefixes, isRegular) {
			continue
		}
		detach = append(detach, m.mountPoint)
	}
	sort.SliceStable(detach, func(i, j int) bool {
		di, dj := strings.Count(detach[i], "/"), strings.Count(detach[j], "/")
		if di != dj {
			return di > dj
		}
		return detach[i] < detach[j]
	})
	return detach
}

func keepMount(m mountEntry, keepPrefixes []string, isRegular func(string) bool) bool {
	if m.fsType == "proc" || m.fsType == "sysfs" {
		return false
	}
	for _, p := range keepPrefixes {
		if strings.HasPrefix(m.mountPoint, p) {
			return isRegular(m.mountPoint)
		}
	}
	return false
}
