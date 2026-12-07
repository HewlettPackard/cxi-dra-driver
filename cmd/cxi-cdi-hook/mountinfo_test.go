package main

import (
	"reflect"
	"strings"
	"testing"
)

const sampleMountinfo = `22 1 0:21 / / rw,relatime - overlay overlay rw,lowerdir=/a
30 22 0:5 / /proc rw,nosuid - proc proc rw
40 22 0:30 / /run/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs rw,relatime - overlay overlay rw
41 40 0:5 / /run/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs/proc rw,nosuid,nodev,noexec,relatime - proc proc rw
42 40 0:31 / /run/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs/sys ro,nosuid - sysfs sysfs ro
43 40 0:32 / /run/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs/dev rw,nosuid - tmpfs tmpfs rw,mode=755
44 43 0:33 / /run/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs/dev/pts rw,nosuid,noexec - devpts devpts rw
45 40 8:1 /var/lib/kubelet/pods/u/volumes/kubernetes.io~empty-dir/scratch /run/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs/scratch rw,relatime shared:1 - xfs /dev/sda1 rw
46 40 8:1 /opt/cray/libfabric/lib64/libfabric.so.1 /run/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs/host/env/libfabric.so.1 ro,nosuid,nodev,relatime - xfs /dev/sda1 rw
47 40 8:1 /usr/lib64/libcxi.so.1 /run/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs/host/env/libcxi.so.1 ro,nosuid,nodev,relatime - xfs /dev/sda1 rw
48 40 0:5 / /run/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs/host/env/sneaky-proc rw - proc proc rw
49 40 8:1 /srv/dir /run/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs/host/env/dirbind rw - xfs /dev/sda1 rw
50 40 8:1 /srv/with\040space /run/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs/mnt/with\040space rw - xfs /dev/sda1 rw
51 22 0:40 / /run/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs-other/proc rw - proc proc rw
`

const rootfs = "/run/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs"

func TestParseMountinfo(t *testing.T) {
	entries, err := parseMountinfo(strings.NewReader(sampleMountinfo))
	if err != nil {
		t.Fatalf("parseMountinfo: %v", err)
	}
	if len(entries) != 14 {
		t.Fatalf("got %d entries, want 14", len(entries))
	}
	byPoint := map[string]string{}
	for _, e := range entries {
		byPoint[e.mountPoint] = e.fsType
	}
	for mp, fs := range map[string]string{
		rootfs + "/proc":             "proc",
		rootfs + "/scratch":          "xfs",
		rootfs + "/mnt/with space":   "xfs",
		rootfs + "/host/env/dirbind": "xfs",
	} {
		if got := byPoint[mp]; got != fs {
			t.Errorf("%s: fstype %q, want %q", mp, got, fs)
		}
	}
}

func TestParseMountinfoRejectsMalformedLine(t *testing.T) {
	if _, err := parseMountinfo(strings.NewReader("1 2 3\n")); err == nil {
		t.Error("expected error for a line without a separator, got nil")
	}
}

func TestSubmountsToDetach(t *testing.T) {
	entries, err := parseMountinfo(strings.NewReader(sampleMountinfo))
	if err != nil {
		t.Fatal(err)
	}
	regular := map[string]bool{
		rootfs + "/host/env/libfabric.so.1": true,
		rootfs + "/host/env/libcxi.so.1":    true,
	}
	isRegular := func(p string) bool { return regular[p] }

	got := submountsToDetach(entries, rootfs, []string{"/host/env"}, isRegular)
	want := []string{
		// deepest first, then lexical
		rootfs + "/host/env/dirbind",
		rootfs + "/host/env/sneaky-proc",
		rootfs + "/dev/pts",
		rootfs + "/mnt/with space",
		rootfs + "/dev",
		rootfs + "/proc",
		rootfs + "/scratch",
		rootfs + "/sys",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("submountsToDetach =\n  %v\nwant\n  %v", got, want)
	}
}

func TestSubmountsToDetachIgnoresRootfsItselfAndSiblings(t *testing.T) {
	entries, err := parseMountinfo(strings.NewReader(sampleMountinfo))
	if err != nil {
		t.Fatal(err)
	}
	for _, mp := range submountsToDetach(entries, rootfs+"/", []string{"/host/env"}, func(string) bool { return true }) {
		switch {
		case mp == rootfs:
			t.Errorf("rootfs itself must not be detached")
		case strings.HasPrefix(mp, rootfs+"-other/"):
			t.Errorf("sibling path %s must not be detached", mp)
		case !strings.HasPrefix(mp, rootfs+"/"):
			t.Errorf("mount outside rootfs selected: %s", mp)
		}
	}
}

func TestSubmountsToDetachProcUnderFolderIsNeverKept(t *testing.T) {
	entries := []mountEntry{{mountPoint: rootfs + "/host/env/p", fsType: "proc"}}
	got := submountsToDetach(entries, rootfs, []string{"/host/env"}, func(string) bool { return true })
	if len(got) != 1 {
		t.Errorf("procfs under a kept folder must be detached, got %v", got)
	}
}
