// cxi-cdi-hook is a standalone, statically-linked OCI runtime hook installed
// on every node by cxi-dra-driver (see internal/cdi.InstallHook). It replaces
// the CDI env spec's former dependency on NVIDIA's
// /usr/bin/nvidia-cdi-hook binary, which is only present on nodes with
// nvidia-container-toolkit installed and has no relationship to CXI hardware.
//
// Only the "update-ldcache" subcommand is implemented, matching the one
// operation cxi-dra-driver's CDI specs need: refreshing the ldconfig cache of
// a freshly created container's rootfs so libraries bind-mounted in by CDI
// are resolvable by the dynamic linker. It does not shell out to a bare
// "ldconfig" resolved from $PATH - that would just trade the nvidia-cdi-hook
// dependency for an equally external ldconfig one. Instead it execs the
// self-contained ldconfig cxi-dra-driver installs alongside this hook (see
// internal/cdi.DefaultLdconfigDir), via that ldconfig's own dynamic linker,
// so this never depends on anything pre-installed on the node.
//
// The hook runs as host root against an untrusted image, so ldconfig is
// never pointed at the rootfs directly. createContainer hooks run after the
// container's mounts exist but before pivot_root, when the rootfs's /proc is
// a live procfs whose /proc/1/root (the not-yet-pivoted runtime init) is a
// magic link to the host root that chroot(2) does not stop; a symlink in the
// image through it would let ldconfig read or write host files. Stage 1
// therefore re-executes the hook into private mount and PID namespaces with
// an empty environment, and stage 2 (see isolate_linux.go) detaches every
// mount below the rootfs except the library binds, pivot_roots into a tmpfs
// holding only the rootfs and the ldconfig runtime, drops capabilities and
// only then execs "ldconfig -X -r".
package main

import (
	"debug/elf"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/HewlettPackard/cxi-dra-driver/internal/cdi"
)

// stage2Command is the internal subcommand stage 1 re-executes itself with
// inside the new namespaces. It is not part of the hook's interface.
const stage2Command = "update-ldcache-stage2"

// ociState is the subset of the OCI runtime state JSON (delivered on stdin to
// createContainer hooks, per the OCI runtime spec) needed to locate the
// container's bundle directory.
type ociState struct {
	Bundle string `json:"bundle"`
}

// ociConfig is the subset of the bundle's config.json needed to locate the
// container's rootfs, whose path is not guaranteed to be "rootfs" even
// though that is the near-universal convention.
type ociConfig struct {
	Root struct {
		Path string `json:"path"`
	} `json:"root"`
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "update-ldcache":
		ldconfigDir, folders, _ := parseLdcacheFlags("update-ldcache", os.Args[2:], false)
		if err := updateLdcache(os.Stdin, ldconfigDir, folders); err != nil {
			fmt.Fprintf(os.Stderr, "cxi-cdi-hook: %v\n", err)
			os.Exit(1)
		}
	case stage2Command:
		ldconfigDir, folders, rootPath := parseLdcacheFlags(stage2Command, os.Args[2:], true)
		if err := runIsolatedLdconfig(rootPath, ldconfigDir, folders); err != nil {
			fmt.Fprintf(os.Stderr, "cxi-cdi-hook (stage 2): %v\n", err)
			os.Exit(1)
		}
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: cxi-cdi-hook update-ldcache --folder DIR [--folder DIR...]")
	os.Exit(1)
}

// parseLdcacheFlags parses the flags shared by both stages; --rootfs is only
// accepted (and required) by stage 2.
func parseLdcacheFlags(name string, args []string, withRootfs bool) (ldconfigDir string, folders []string, rootPath string) {
	var fl folderFlag
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	fs.Var(&fl, "folder", "directory to add to the container's ldconfig cache (repeatable)")
	dir := fs.String("ldconfig-dir", cdi.DefaultLdconfigDir,
		"Host directory containing the ldconfig binary installed alongside this hook, plus its dynamic linker and libc")
	var root *string
	if withRootfs {
		root = fs.String("rootfs", "", "container rootfs path (internal)")
	}
	if err := fs.Parse(args); err != nil {
		os.Exit(1)
	}
	if len(fl) == 0 {
		fmt.Fprintln(os.Stderr, "cxi-cdi-hook: at least one --folder is required")
		os.Exit(1)
	}
	if withRootfs {
		if *root == "" {
			fmt.Fprintln(os.Stderr, "cxi-cdi-hook: --rootfs is required")
			os.Exit(1)
		}
		rootPath = *root
	}
	return *dir, fl, rootPath
}

// updateLdcache is stage 1. It reads the OCI runtime state from stdin,
// resolves the container's rootfs, checks the ldconfig runtime is installed
// at ldconfigDir, and hands over to the isolated stage 2, which rebuilds
// /etc/ld.so.cache inside the rootfs including the given folders. ldconfig
// is ultimately invoked through its own dynamic linker (also installed at
// ldconfigDir) with an explicit --library-path, so it resolves libc entirely
// from ldconfigDir rather than the node's own library layout - the same
// trick this repo's own Dockerfile uses to run cxi-dra-driver itself without
// depending on the runtime environment's glibc.
func updateLdcache(stdin *os.File, ldconfigDir string, folders []string) error {
	var state ociState
	if err := json.NewDecoder(stdin).Decode(&state); err != nil {
		return fmt.Errorf("decoding OCI state: %w", err)
	}

	rootPath, err := resolveRootfs(state.Bundle)
	if err != nil {
		return err
	}

	if _, _, err := resolveLdconfig(ldconfigDir); err != nil {
		return err
	}

	return reexecIsolated(rootPath, ldconfigDir, folders)
}

// isStaticELF reports whether path is an ELF executable with no dynamic
// interpreter. Anything unreadable or not ELF is treated as dynamic.
func isStaticELF(path string) bool {
	f, err := elf.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP {
			return false
		}
	}
	return true
}

// resolveLdconfig locates the dynamic linker and ldconfig binary that
// cxi-dra-driver installs at dir (see internal/cdi.InstallHook), alongside
// the libc.so.6 they both depend on. The driver controls the destination
// filenames itself, so unlike the ldconfig binary's own name they don't vary
// by architecture and no on-node introspection is needed to find them.
func resolveLdconfig(dir string) (interp, ldconfigBin string, err error) {
	interp = filepath.Join(dir, "ld.so")
	ldconfigBin = filepath.Join(dir, "ldconfig")
	if _, err := os.Stat(ldconfigBin); err != nil {
		return "", "", fmt.Errorf("ldconfig not found in %s (has cxi-dra-driver installed it on this node?): %w", dir, err)
	}
	return interp, ldconfigBin, nil
}

// resolveRootfs reads bundle/config.json to find the container's rootfs path,
// which is conventionally "rootfs" but per the OCI runtime spec may be any
// value, absolute or relative to bundle.
func resolveRootfs(bundle string) (string, error) {
	if bundle == "" {
		return "", fmt.Errorf("OCI state has no bundle path")
	}

	configData, err := os.ReadFile(filepath.Join(bundle, "config.json"))
	if err != nil {
		return "", fmt.Errorf("reading bundle config.json: %w", err)
	}
	var config ociConfig
	if err := json.Unmarshal(configData, &config); err != nil {
		return "", fmt.Errorf("parsing bundle config.json: %w", err)
	}
	rootPath := config.Root.Path
	if rootPath == "" {
		rootPath = "rootfs"
	}
	if !filepath.IsAbs(rootPath) {
		rootPath = filepath.Join(bundle, rootPath)
	}
	return rootPath, nil
}

type folderFlag []string

func (f *folderFlag) String() string { return fmt.Sprint([]string(*f)) }

func (f *folderFlag) Set(v string) error {
	*f = append(*f, v)
	return nil
}
