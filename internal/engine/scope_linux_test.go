//go:build linux

package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestKernelPayloadDomainSurvivesNamespaceRelativeProcessRoot(t *testing.T) {
	proc := t.TempDir()
	root := t.TempDir()
	for index, domain := range []string{"ttscope-owned", "ttscope-foreign"} {
		pid := 100 + index
		directory := filepath.Join(proc, strconv.Itoa(pid))
		if err := os.Mkdir(directory, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "cmdline"), []byte("/firecracker\x00--api-sock\x00/fc-guest.sock\x00"), 0600); err != nil {
			t.Fatal(err)
		}
		fields := make([]string, 20)
		for i := range fields {
			fields[i] = "0"
		}
		fields[0] = "S"
		fields[19] = "1000"
		if err := os.WriteFile(filepath.Join(directory, "stat"), []byte(strconv.Itoa(pid)+" (firecracker) "+strings.Join(fields, " ")), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "cgroup"), []byte("0::/"+domain+"/guest\n"), 0600); err != nil {
			t.Fatal(err)
		}
		// pivot_root exposes '/' rather than a host jail path. Path-based
		// guesses cannot establish which receiver owns this process.
		if err := os.Symlink("/", filepath.Join(directory, "root")); err != nil {
			t.Fatal(err)
		}
	}
	found, err := scopedProcesses(context.Background(), proc, ProcessScope{Roots: []string{root}, Cgroup: "ttscope-owned"})
	if err != nil || len(found) != 1 || found[0].PID != 100 {
		t.Fatal("kernel domain lost ownership or included another receiver", found, err)
	}
}
func TestUnknownKernelDomainReadIsNotAnEmptyInventory(t *testing.T) {
	proc := t.TempDir()
	directory := filepath.Join(proc, "100")
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "cmdline"), []byte("/firecracker\x00"), 0600); err != nil {
		t.Fatal(err)
	}
	fields := make([]string, 20)
	for i := range fields {
		fields[i] = "0"
	}
	fields[0] = "S"
	fields[19] = "1000"
	if err := os.WriteFile(filepath.Join(directory, "stat"), []byte("100 (firecracker) "+strings.Join(fields, " ")), 0600); err != nil {
		t.Fatal(err)
	}
	// A directory is an unreadable identity value, rather than an absent PID.
	if err := os.Mkdir(filepath.Join(directory, "cgroup"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := scopedProcesses(context.Background(), proc, ProcessScope{Roots: []string{t.TempDir()}, Cgroup: "ttscope-owned"}); err == nil {
		t.Fatal("failed kernel identity read became absence")
	}
}

func writeFakeProc(t *testing.T, proc string, pid int, cmdline, cgroup string) {
	t.Helper()
	directory := filepath.Join(proc, strconv.Itoa(pid))
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "cmdline"), []byte(cmdline), 0600); err != nil {
		t.Fatal(err)
	}
	fields := make([]string, 20)
	for i := range fields {
		fields[i] = "0"
	}
	fields[0] = "S"
	fields[19] = "1000"
	if err := os.WriteFile(filepath.Join(directory, "stat"), []byte(strconv.Itoa(pid)+" (proc) "+strings.Join(fields, " ")), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "cgroup"), []byte(cgroup), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestScopedProcessesSkipsOversizedUnownedCmdlineAndFailsClosedOnOwned(t *testing.T) {
	root := t.TempDir()
	proc := t.TempDir()
	writeFakeProc(t, proc, 200, "/usr/bin/python3\x00"+strings.Repeat("a", 70000), "0::/other/service\n")
	scope := ProcessScope{Roots: []string{root}, Cgroup: "ttscope-owned", ProcRoot: proc}
	found, err := ScopedProcesses(context.Background(), scope)
	if err != nil || len(found) != 0 {
		t.Fatalf("unrelated oversized cmdline failed scan: %+v %v", found, err)
	}
	base := scope
	base.ProcRoot = ""
	withProc, err := json.Marshal(scope)
	if err != nil {
		t.Fatal(err)
	}
	withoutProc, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	if string(withProc) != string(withoutProc) {
		t.Fatalf("ProcRoot leaked into ScopeDigest JSON: %s vs %s", withProc, withoutProc)
	}

	procQemu := t.TempDir()
	writeFakeProc(t, procQemu, 201, "/usr/bin/qemu-system-x86_64\x00"+strings.Repeat("a", 70000), "0::/other/service\n")
	if _, err := scopedProcesses(context.Background(), procQemu, ProcessScope{Roots: []string{root}, Cgroup: "ttscope-owned"}); err == nil {
		t.Fatal("oversized qemu cmdline was silently skipped")
	}

	procCgroup := t.TempDir()
	writeFakeProc(t, procCgroup, 202, "/usr/bin/python3\x00"+strings.Repeat("a", 70000), "0::/ttscope-owned/task\n")
	if _, err := scopedProcesses(context.Background(), procCgroup, ProcessScope{Roots: []string{root}, Cgroup: "ttscope-owned"}); err == nil {
		t.Fatal("oversized cmdline inside owned cgroup was silently skipped")
	}
}

func TestOwnedProcessDetectsResizeDDZvolAndImageDatasetWriters(t *testing.T) {
	root := t.TempDir()
	proc := t.TempDir()
	pidDir := filepath.Join(proc, "300")
	if err := os.Mkdir(pidDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/", filepath.Join(pidDir, "root")); err != nil {
		t.Fatal(err)
	}
	scope := ProcessScope{Roots: []string{root}, Dataset: "tank/runtime", ImageDataset: "tank/images"}
	cases := []struct {
		name string
		args []string
		want bool
	}{
		{"qemu-img-resize", []string{"qemu-img", "resize", "-f", "qcow2", filepath.Join(root, "disk.qcow2"), "268435456"}, true},
		{"qemu-img-info", []string{"qemu-img", "info", "--output=json", filepath.Join(root, "disk.qcow2")}, false},
		{"qemu-img-check", []string{"qemu-img", "check", "-f", "qcow2", filepath.Join(root, "disk.qcow2")}, false},
		{"dd-of-owned", []string{"dd", "if=/tmp/foreign", "of=" + filepath.Join(root, "disk.raw"), "bs=1M"}, true},
		{"dd-if-owned", []string{"dd", "if=" + filepath.Join(root, "disk.raw"), "of=/tmp/foreign", "bs=1M"}, false},
		{"resize2fs-zvol", []string{"resize2fs", "/dev/zvol/tank/runtime/vol-g1/rootfs"}, true},
		{"qemu-zvol-drive", []string{"qemu-system-x86_64", "-drive", "file=/dev/zvol/tank/runtime/vm1,format=raw"}, true},
		{"zfs-receive-image", []string{"zfs", "receive", "tank/images/sha256-abc-g1"}, true},
		{"zfs-list-image", []string{"zfs", "list", "tank/images"}, false},
		{"zvol-prefix-mismatch", []string{"resize2fs", "/dev/zvol/tank/runtime2/vol-g1"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ownedProcess(proc, 300, tc.args, scope)
			if err != nil || got != tc.want {
				t.Fatalf("%v: got (%v, %v), want (%v, nil)", tc.args, got, err, tc.want)
			}
		})
	}
}
