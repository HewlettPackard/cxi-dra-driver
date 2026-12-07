//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// ldcacheRootDir is the host directory stage 2 mounts its private tmpfs root
// on. It only ever carries a mount inside stage 2's own mount namespace, so
// concurrent hook invocations (and the host itself) never see each other's
// trees; the directory simply has to exist.
const ldcacheRootDir = "/var/run/cxi/ldcache-root"

// Paths inside the pivoted tmpfs root.
const (
	isolatedRootfsDir   = "/rootfs"
	isolatedLdconfigDir = "/ldconfig"
)

// ldconfigCapabilities is the complete capability set ldconfig runs with.
// CAP_SYS_CHROOT is needed for -r; the DAC/FOWNER caps let it read library
// directories and replace /etc/ld.so.cache in images whose files are not
// owned by uid 0. Everything else - in particular CAP_SYS_ADMIN (mounts),
// CAP_SYS_PTRACE and CAP_SETUID/SETGID - is dropped from the bounding set.
var ldconfigCapabilities = []uintptr{
	unix.CAP_SYS_CHROOT,
	unix.CAP_DAC_OVERRIDE,
	unix.CAP_DAC_READ_SEARCH,
	unix.CAP_FOWNER,
}

// reexecIsolated re-executes this binary as the stage-2 subcommand in new
// mount and PID namespaces, with an empty environment and cwd /. The
// environment matters: createContainer hooks can inherit the container's
// own env from the runtime, and LD_PRELOAD or LD_LIBRARY_PATH from an
// untrusted image must never reach the dynamic linker that loads ldconfig.
func reexecIsolated(rootPath, ldconfigDir string, folders []string) error {
	self, err := os.Executable()
	if err != nil {
		if len(os.Args) == 0 || !filepath.IsAbs(os.Args[0]) {
			return fmt.Errorf("locating own executable for re-exec: %w", err)
		}
		self = os.Args[0]
	}

	args := []string{stage2Command, "--rootfs", rootPath, "--ldconfig-dir", ldconfigDir}
	for _, f := range folders {
		args = append(args, "--folder", f)
	}
	cmd := exec.Command(self, args...)
	cmd.Env = []string{}
	cmd.Dir = "/"
	cmd.Stdin = nil
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWNS | syscall.CLONE_NEWPID,
	}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("isolated ldconfig stage: %w", err)
	}
	return nil
}

// runIsolatedLdconfig is stage 2. It runs as PID 1 of a fresh PID namespace
// inside a private copy of the hook's mount namespace and never returns on
// success: it execs ldconfig.
//
// The hardening, in order:
//  1. Every mount below the container rootfs is detached - the container's
//     procfs, sysfs, devtmpfs and all pod volumes - except the read-only
//     regular-file binds of the host libraries under the --folder
//     directories, which are the very files ldconfig must index. With no
//     procfs reachable, /proc/1/root and the other magic links that
//     bypass chroot(2) do not exist.
//  2. A tmpfs root is assembled holding only the rootfs (bind) and the
//     ldconfig runtime (read-only bind), and the process pivot_roots into
//     it. Even outside ldconfig's chroot there is nothing of the host left.
//  3. Capabilities are reduced to ldconfigCapabilities with no_new_privs set.
//  4. ldconfig is exec'd with -X (never create or update symlinks in the
//     scanned directories, only rebuild the cache) and an empty environment.
func runIsolatedLdconfig(rootPath, ldconfigDir string, folders []string) error {
	rootPath, err := filepath.EvalSymlinks(rootPath)
	if err != nil {
		return fmt.Errorf("resolving rootfs path: %w", err)
	}

	// Keep every mount change private to this namespace, whatever
	// propagation the runtime left on the parent tree.
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("making / rprivate: %w", err)
	}

	if err := detachRootfsSubmounts(rootPath, folders); err != nil {
		return err
	}

	if err := os.MkdirAll(ldcacheRootDir, 0o755); err != nil {
		return fmt.Errorf("creating %s: %w", ldcacheRootDir, err)
	}
	if err := unix.Mount("tmpfs", ldcacheRootDir, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=0755"); err != nil {
		return fmt.Errorf("mounting tmpfs root: %w", err)
	}
	newRootfs := filepath.Join(ldcacheRootDir, isolatedRootfsDir)
	newLdconfig := filepath.Join(ldcacheRootDir, isolatedLdconfigDir)
	for _, d := range []string{newRootfs, newLdconfig} {
		if err := os.Mkdir(d, 0o755); err != nil {
			return fmt.Errorf("creating %s: %w", d, err)
		}
	}
	// MS_REC carries the library file binds kept by detachRootfsSubmounts.
	if err := unix.Mount(rootPath, newRootfs, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
		return fmt.Errorf("binding rootfs into tmpfs root: %w", err)
	}
	if err := unix.Mount(ldconfigDir, newLdconfig, "", unix.MS_BIND, ""); err != nil {
		return fmt.Errorf("binding ldconfig dir into tmpfs root: %w", err)
	}
	roFlags := uintptr(unix.MS_REMOUNT | unix.MS_BIND | unix.MS_RDONLY | unix.MS_NOSUID | unix.MS_NODEV)
	if err := unix.Mount("", newLdconfig, "", roFlags, ""); err != nil {
		return fmt.Errorf("remounting ldconfig dir read-only: %w", err)
	}

	if err := pivotInto(ldcacheRootDir); err != nil {
		return err
	}
	if err := unix.Mount("", "/", "", unix.MS_REMOUNT|unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV, ""); err != nil {
		return fmt.Errorf("remounting tmpfs root read-only: %w", err)
	}

	if err := dropCapabilities(ldconfigCapabilities); err != nil {
		return err
	}

	ldconfigBin := filepath.Join(isolatedLdconfigDir, "ldconfig")
	ldconfigArgs := append([]string{"-X", "-r", isolatedRootfsDir}, folders...)
	var argv []string
	if isStaticELF(ldconfigBin) {
		// A static ldconfig has no PT_INTERP, so running it through ld.so fails.
		argv = append([]string{ldconfigBin}, ldconfigArgs...)
	} else {
		interp := filepath.Join(isolatedLdconfigDir, "ld.so")
		argv = append([]string{interp, "--library-path", isolatedLdconfigDir, ldconfigBin}, ldconfigArgs...)
	}
	if err := unix.Exec(argv[0], argv, []string{}); err != nil {
		return fmt.Errorf("exec %v: %w", argv, err)
	}
	return nil
}

// detachRootfsSubmounts lazily unmounts everything mounted below rootPath
// except the regular-file binds under the folders (see
// submountsToDetach), then re-reads mountinfo and fails if anything else is
// still mounted there, so a parsing gap can never leave a procfs reachable
// from ldconfig's chroot.
func detachRootfsSubmounts(rootPath string, folders []string) error {
	mounts, err := readMountinfo()
	if err != nil {
		return err
	}
	for _, mp := range submountsToDetach(mounts, rootPath, folders, isRegularFile) {
		if err := unix.Unmount(mp, unix.MNT_DETACH); err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("detaching %s: %w", mp, err)
		}
	}

	mounts, err = readMountinfo()
	if err != nil {
		return err
	}
	if left := submountsToDetach(mounts, rootPath, folders, isRegularFile); len(left) > 0 {
		return fmt.Errorf("mounts still present under rootfs after detaching: %v", left)
	}
	return nil
}

// pivotInto makes newRoot the root filesystem and drops the old root using
// the pivot_root(".", ".") idiom, which needs no put_old directory inside
// newRoot: the old root is stacked underneath and lazily unmounted.
func pivotInto(newRoot string) error {
	if err := unix.Chdir(newRoot); err != nil {
		return fmt.Errorf("chdir %s: %w", newRoot, err)
	}
	if err := unix.PivotRoot(".", "."); err != nil {
		return fmt.Errorf("pivot_root into %s: %w", newRoot, err)
	}
	if err := unix.Unmount(".", unix.MNT_DETACH); err != nil {
		return fmt.Errorf("unmounting old root: %w", err)
	}
	if err := unix.Chdir("/"); err != nil {
		return fmt.Errorf("chdir /: %w", err)
	}
	return nil
}

// dropCapabilities reduces the bounding, inheritable, permitted and
// effective sets to keep, clears the ambient set and sets no_new_privs.
// The hook runs as uid 0, for which execve grants bounding ∪ inheritable,
// so after this the exec'd ldconfig holds exactly keep.
func dropCapabilities(keep []uintptr) error {
	keepSet := make(map[uintptr]bool, len(keep))
	for _, c := range keep {
		keepSet[c] = true
	}
	if err := unix.Prctl(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_CLEAR_ALL, 0, 0, 0); err != nil {
		return fmt.Errorf("clearing ambient capabilities: %w", err)
	}
	for c := uintptr(0); c <= unix.CAP_LAST_CAP; c++ {
		if keepSet[c] {
			continue
		}
		// EINVAL: the running kernel predates this capability number.
		if err := unix.Prctl(unix.PR_CAPBSET_DROP, c, 0, 0, 0); err != nil && !errors.Is(err, unix.EINVAL) {
			return fmt.Errorf("dropping capability %d from bounding set: %w", c, err)
		}
	}

	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var data [2]unix.CapUserData
	for _, c := range keep {
		bit := uint32(1) << (c % 32)
		data[c/32].Effective |= bit
		data[c/32].Permitted |= bit
		data[c/32].Inheritable |= bit
	}
	if err := unix.Capset(&hdr, &data[0]); err != nil {
		return fmt.Errorf("setting capabilities: %w", err)
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("setting no_new_privs: %w", err)
	}
	return nil
}

func readMountinfo() ([]mountEntry, error) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, fmt.Errorf("opening mountinfo: %w", err)
	}
	defer func() { _ = f.Close() }()
	return parseMountinfo(f)
}

func isRegularFile(path string) bool {
	st, err := os.Lstat(path)
	return err == nil && st.Mode().IsRegular()
}
