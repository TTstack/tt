package agent

import (
	"context"
	"errors"
	"fmt"
	"github.com/TTstack/tt/internal/command"
	"os"
	"strings"
	"testing"

	"github.com/TTstack/tt/internal/api"
	"github.com/TTstack/tt/internal/model"
	"github.com/TTstack/tt/internal/storage"
)

func diskFixture(t *testing.T) *Runtime {
	t.Helper()
	r, _, _ := runtimeFixture(t)
	r.store = storage.FileStore{}
	if err := os.MkdirAll(r.runtimeDir, 0700); err != nil {
		t.Fatal(err)
	}
	return r
}
func TestIndependentRawVolumeRetainsDataAndCapacity(t *testing.T) {
	r := diskFixture(t)
	ctx := context.Background()
	spec := model.VolumeSpec{ID: "data-g1", Generation: 1, SizeMiB: 1, Retain: true}
	v, err := r.CreateVolume(ctx, spec)
	if err != nil || v.State != "ready" {
		t.Fatal(v, err)
	}
	if r.resource.DiskUsed != 1 {
		t.Fatal("unattached disk was not charged", r.resource)
	}
	file, err := os.OpenFile(r.volumePath(v.ID), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.WriteAt([]byte("retained-data"), 100); err != nil {
		t.Fatal(err)
	}
	file.Close()
	if _, err = r.CreateVolume(ctx, spec); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(r.volumePath(v.ID))
	if err != nil || string(raw[100:113]) != "retained-data" {
		t.Fatal("replay overwrote disk", err)
	}
	var typed *api.BoundaryError
	if err = r.DeleteVolume(ctx, v.ID); !errors.As(err, &typed) || typed.Code != "volume_retained" {
		t.Fatal("retention ignored", err)
	}
	keep := false
	if _, err = r.UpdateVolume(ctx, v.ID, model.VolumeUpdate{Retain: &keep}); err != nil {
		t.Fatal(err)
	}
	if err = r.DeleteVolume(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(r.volumePath(v.ID)); !os.IsNotExist(err) {
		t.Fatal("disk survived confirmed deletion", err)
	}
	if r.resource.DiskUsed != 0 {
		t.Fatal("disk reservation leaked", r.resource)
	}
}
func TestVolumeGrowthIsDurableAndCannotShrink(t *testing.T) {
	r := diskFixture(t)
	ctx := context.Background()
	v, err := r.CreateVolume(ctx, model.VolumeSpec{ID: "grow-g1", Generation: 1, SizeMiB: 1})
	if err != nil {
		t.Fatal(err)
	}
	target := uint32(3)
	v.SizeMiB = target
	v.State = "growing"
	v.Phase = "growing"
	if err = r.saveVolume(ctx, v); err != nil {
		t.Fatal(err)
	}
	if err = r.recount(ctx); err != nil || r.resource.DiskUsed != 3 {
		t.Fatal("unknown grow lost capacity", r.resource, err)
	}
	if _, err = r.UpdateVolume(ctx, v.ID, model.VolumeUpdate{SizeMiB: &target}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(r.volumePath(v.ID))
	if err != nil || info.Size() != 3<<20 {
		t.Fatal(info, err)
	}
	smaller := uint32(2)
	if _, err = r.UpdateVolume(ctx, v.ID, model.VolumeUpdate{SizeMiB: &smaller}); err == nil {
		t.Fatal("volume shrank")
	}
}
func TestUnpublishedVolumeRetryUsesJournalAndNeverAdoptsReadyBytes(t *testing.T) {
	r := diskFixture(t)
	ctx := context.Background()
	v := model.Volume{ID: "stage-g1", HostID: r.hostID, Generation: 1, SizeMiB: 1, Format: "raw", State: "creating", Phase: "copying"}
	if err := r.saveVolume(ctx, &v); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.volumePath(v.ID), []byte("partial unpublished stage"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateVolume(ctx, model.VolumeSpec{ID: v.ID, Generation: 1, SizeMiB: 1}); err != nil {
		t.Fatal(err)
	}
	// Missing data after availability is a fault, never a fresh clone opportunity.
	if err := os.Remove(r.volumePath(v.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateVolume(ctx, model.VolumeSpec{ID: v.ID, Generation: 1, SizeMiB: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(r.volumePath(v.ID)); !os.IsNotExist(err) {
		t.Fatal("ready disk silently recreated", err)
	}
}
func TestUnattachedVolumeAdmissionAndMalformedCatalogFailClosed(t *testing.T) {
	r := diskFixture(t)
	ctx := context.Background()
	r.resource.DiskTotal = 2
	if _, err := r.CreateVolume(ctx, model.VolumeSpec{ID: "one-g1", Generation: 1, SizeMiB: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateVolume(ctx, model.VolumeSpec{ID: "two-g1", Generation: 1, SizeMiB: 1}); err == nil {
		t.Fatal("unattached disk capacity overspent")
	}
	if _, err := r.db.conn.ExecContext(ctx, "UPDATE volumes SET data='{}'"); err != nil {
		t.Fatal(err)
	}
	if err := r.recount(ctx); err == nil {
		t.Fatal("malformed catalog treated as empty")
	}
}

func managedFixture(t *testing.T) (*Runtime, *fakeEngine, *fakeStore) {
	t.Helper()
	r, e, s := runtimeFixture(t)
	s.ImageStore = storage.FileStore{}
	if err := os.MkdirAll(r.runtimeDir, 0700); err != nil {
		t.Fatal(err)
	}
	s.beforeClone = func() {
		if err := os.WriteFile(s.lastClone, []byte("original root bytes"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return r, e, s
}
func managedContext(subject string, token uint64) context.Context {
	return command.WithContext(context.Background(), command.Envelope{Subject: subject, Generation: 1, Token: token, Key: fmt.Sprint(token), Fingerprint: strings.Repeat("a", 64)})
}
func TestManagedRootSurvivesVMDeletionAndOfflineRebinding(t *testing.T) {
	r, e, store := managedFixture(t)
	request := requestFixture()
	request.EnvID = "workspace-g1"
	request.DurableRoot = true
	request.RootVolumeID = "root-g1"
	ctx := managedContext(request.EnvID, 1)
	vm, err := r.CreateVM(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	if store.clones != 1 || !vm.Options.RootManaged || vm.Options.RootDiskCharge != 0 {
		t.Fatal(vm, store.clones)
	}
	expected := (model.Volume{Image: request.Image, SizeMiB: request.Disk, State: "ready"}).ReservedMiB()
	if r.resource.DiskUsed != expected {
		t.Fatal("root was double charged", r.resource.DiskUsed, expected)
	}
	if err = r.DestroyVM(managedContext(request.EnvID, 2), vm.ID); err != nil {
		t.Fatal(err)
	}
	root, err := r.volume(ctx, request.RootVolumeID)
	if err != nil || root.State != "ready" || root.AttachedTo != "" {
		t.Fatal(root, err)
	}
	if _, err = os.Stat(r.volumePath(root.ID)); err != nil {
		t.Fatal("VM deletion removed retained root", err)
	}
	request.VmID = "replacement"
	request.EnvID = "replacement-g1"
	request.DurableRoot = false
	request.InitialStopped = true
	vm, err = r.CreateVM(managedContext(request.EnvID, 3), request)
	if err != nil {
		t.Fatal(err)
	}
	if vm.State != model.VmStopped || store.clones != 1 || e.creates != 1 {
		t.Fatal("rebind recreated or started disk", vm, store.clones, e.creates)
	}
	if err = r.StartVM(context.Background(), vm.ID); err != nil {
		t.Fatal(err)
	}
	if e.lastPath != r.volumePath(root.ID)+"/disk" {
		t.Fatal("start lost disk locality", e.lastPath)
	}
}
func TestFailedManagedCreateResumesWithoutRecloningReadyRoot(t *testing.T) {
	r, e, store := managedFixture(t)
	request := requestFixture()
	request.EnvID = "workspace-g1"
	request.RootVolumeID = "root-g1"
	request.DurableRoot = true
	e.createErr = errors.New("interrupted launch")
	ctx := managedContext(request.EnvID, 1)
	if _, err := r.CreateVM(ctx, request); err == nil {
		t.Fatal("injected launch succeeded")
	}
	if err := os.WriteFile(r.volumePath(request.RootVolumeID), []byte("user data after uncertain launch"), 0600); err != nil {
		t.Fatal(err)
	}
	e.createErr = nil
	e.state = model.VmStopped
	vm, err := r.CreateVM(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(r.volumePath(request.RootVolumeID))
	if err != nil || string(raw) != "user data after uncertain launch" || store.clones != 1 || !vm.Options.CreationComplete {
		t.Fatal("recovery replaced ready data", string(raw), store.clones, vm, err)
	}
}

func TestCheckpointFreezeFencesStartsGrowthAndIndependentSnapshots(t *testing.T) {
	r, _, _ := managedFixture(t)
	request := requestFixture()
	request.EnvID = "workspace-g1"
	request.DurableRoot = true
	request.RootVolumeID = "root-g1"
	request.InitialStopped = true
	ctx := managedContext(request.EnvID, 1)
	vm, err := r.CreateVM(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	frozen, err := r.freeze(ctx, vm.ID, "recovery-g1")
	if err != nil || len(frozen.Volumes) != 1 {
		t.Fatal(frozen, err)
	}
	if err = r.StartVM(context.Background(), vm.ID); err == nil {
		t.Fatal("start bypassed checkpoint fence")
	}
	target := uint32(256)
	if _, err = r.UpdateVolume(ctx, request.RootVolumeID, model.VolumeUpdate{SizeMiB: &target}); err == nil {
		t.Fatal("growth bypassed checkpoint fence")
	}
	if err = r.DestroyVM(ctx, vm.ID); err == nil {
		t.Fatal("deletion bypassed checkpoint fence")
	}
	if _, err = r.SnapshotVolume(ctx, request.RootVolumeID, "independent-g1"); err == nil {
		t.Fatal("independent snapshot bypassed checkpoint fence")
	}
	group, _ := command.FromContext(ctx)
	group.Group = "recovery-g1"
	if _, err = r.SnapshotVolume(command.WithContext(ctx, group), request.RootVolumeID, "child-g1"); err != nil {
		t.Fatal(err)
	}
	replay, err := r.freeze(ctx, vm.ID, "recovery-g1")
	if err != nil || replay.VM.ID != frozen.VM.ID || len(replay.Volumes) != 1 {
		t.Fatal("freeze did not resume immutable disk set", replay, err)
	}
	if err = r.thaw(ctx, vm.ID, "another-g1"); err == nil {
		t.Fatal("unrelated checkpoint thawed an owner")
	}
	if err = r.thaw(ctx, vm.ID, "recovery-g1"); err != nil {
		t.Fatal(err)
	}
	if err = r.StartVM(context.Background(), vm.ID); err != nil {
		t.Fatal("completed checkpoint retained writer fence", err)
	}
}

func TestManagedRootResizeChargesTheVolume(t *testing.T) {
	r, _, store := managedFixture(t)
	request := requestFixture()
	request.EnvID = "workspace-g1"
	request.DurableRoot = true
	request.RootVolumeID = "root-g1"
	request.InitialStopped = true
	request.Disk = 128
	ctx := managedContext(request.EnvID, 1)
	vm, err := r.CreateVM(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	before := r.resource.DiskUsed
	resized := store.resizes
	updated, err := r.ResizeVM(ctx, vm.ID, model.VmResources{CPU: 1, Mem: 128, Disk: 256})
	if err != nil {
		t.Fatal(err)
	}
	root, err := r.volume(ctx, request.RootVolumeID)
	want := (model.Volume{Image: request.Image, SizeMiB: 256, State: "ready"}).ReservedMiB()
	if err != nil || root.SizeMiB != 256 || root.State != "attached" || updated.Disk != 256 || updated.PendingResources != nil || store.resizes != resized+1 || r.resource.DiskUsed != want || r.resource.DiskUsed <= before {
		t.Fatal(root, updated, store.resizes, before, r.resource.DiskUsed, want, err)
	}
}

func TestManagedRootResizeChecksBoundsAndVolumeStateWithoutBricking(t *testing.T) {
	r, _, _ := managedFixture(t)
	r.resource.DiskTotal = 2 << 20
	request := requestFixture()
	request.EnvID = "workspace-g1"
	request.DurableRoot = true
	request.RootVolumeID = "root-g1"
	request.InitialStopped = true
	request.Disk = 200
	ctx := managedContext(request.EnvID, 1)
	vm, err := r.CreateVM(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	// Tight budget fitting +50 MiB delta (not full 250 MiB double-charge).
	r.resource.DiskTotal = 400
	if _, err := r.ResizeVM(ctx, vm.ID, model.VmResources{CPU: 1, Mem: 128, Disk: 250}); err != nil {
		t.Fatalf("tight-budget managed root resize failed: %v", err)
	}
	r.resource.DiskTotal = 2 << 20
	if _, err := r.ResizeVM(ctx, vm.ID, model.VmResources{CPU: 1, Mem: 128, Disk: (1 << 20) + 1}); err == nil {
		t.Fatal("oversized managed root resize succeeded")
	}
	stored, err := loadVM(ctx, r.db.conn, vm.ID)
	if err != nil || stored.PendingResources != nil {
		t.Fatalf("rejected resize bricked VM with PendingResources: %+v %v", stored, err)
	}
	// Busy checkpoint guard prevents persisting PendingResources.
	root, err := r.volume(ctx, request.RootVolumeID)
	if err != nil {
		t.Fatal(err)
	}
	root.PendingGroup = "cp-g1"
	if err := r.saveVolume(ctx, root); err != nil {
		t.Fatal(err)
	}
	var typed *api.BoundaryError
	if _, err := r.ResizeVM(ctx, vm.ID, model.VmResources{CPU: 1, Mem: 128, Disk: 300}); !errors.As(err, &typed) || typed.Code != "checkpoint_busy" {
		t.Fatalf("expected checkpoint_busy, got %v", err)
	}
	stored, err = loadVM(ctx, r.db.conn, vm.ID)
	if err != nil || stored.PendingResources != nil {
		t.Fatalf("checkpoint-busy resize left PendingResources: %+v %v", stored, err)
	}
}

func TestCheckpointIdentityDoesNotReleaseAnotherDisk(t *testing.T) {
	r, _, _ := managedFixture(t)
	create := func(id, env, root string) {
		t.Helper()
		request := requestFixture()
		request.VmID = id
		request.EnvID = env
		request.DurableRoot = true
		request.RootVolumeID = root
		request.InitialStopped = true
		if _, err := r.CreateVM(managedContext(env, 1), request); err != nil {
			t.Fatal(err)
		}
	}
	create("vm-a", "a-g1", "root-a-g1")
	create("vm-b", "b-g1", "root-b-g1")
	if _, err := r.freeze(managedContext("a-g1", 2), "vm-a", "recovery-g1"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.freeze(managedContext("b-g1", 2), "vm-b", "recovery-g1"); err == nil {
		t.Fatal("duplicate checkpoint identity accepted")
	}
	other, err := r.volume(managedContext("b-g1", 2), "root-b-g1")
	if err != nil {
		t.Fatal(err)
	}
	other.PendingGroup = "recovery-g1"
	if err = r.saveVolume(managedContext("b-g1", 2), other); err != nil {
		t.Fatal(err)
	}
	if err = r.thaw(managedContext("a-g1", 3), "vm-a", "recovery-g1"); err != nil {
		t.Fatal(err)
	}
	other, err = r.volume(managedContext("b-g1", 2), "root-b-g1")
	if err != nil || other.PendingGroup != "recovery-g1" {
		t.Fatal("thaw released another VM disk", other, err)
	}
}

func TestManagedOptionsRejectUnsupportedEnginesAndDockerDeleteDetaches(t *testing.T) {
	r := diskFixture(t)
	ctx := managedContext("env-g1", 1)
	data, err := r.CreateVolume(ctx, model.VolumeSpec{ID: "data-g1", Generation: 1, SizeMiB: 1, Retain: true})
	if err != nil {
		t.Fatal(err)
	}
	var typed *api.BoundaryError
	for _, tc := range []api.CreateVmReq{
		{VmID: "d1", EnvID: "env-g1", Image: "alpine", Engine: model.Docker, CPU: 1, Mem: 128, DataVolumeIDs: model.List[string]{data.ID}},
		{VmID: "d2", EnvID: "env-g1", Image: "alpine", Engine: model.Docker, CPU: 1, Mem: 128, InitialStopped: true},
	} {
		if _, err := r.CreateVM(ctx, tc); !errors.As(err, &typed) || typed.Code != "unsupported_engine" {
			t.Fatalf("expected unsupported_engine for %+v, got %v", tc, err)
		}
	}
	// Legacy docker VM with a manually attached disk must still detach on DestroyVM.
	dockerVM := &model.Vm{Backup: model.NewBackupState(), ID: "docker-legacy", EnvID: "env-g1", HostID: r.hostID, Image: "alpine", Engine: model.Docker, CPU: 1, Mem: 128, State: model.VmStopped}
	if err := saveVM(ctx, r.db.conn, dockerVM); err != nil {
		t.Fatal(err)
	}
	data.AttachedTo = dockerVM.ID
	data.AttachedEnv = dockerVM.EnvID
	data.Role = "data"
	data.State = "attached"
	if err := r.saveVolume(ctx, data); err != nil {
		t.Fatal(err)
	}
	if err := r.DestroyVM(ctx, dockerVM.ID); err != nil {
		t.Fatal(err)
	}
	after, err := r.volume(ctx, data.ID)
	if err != nil || after.State != "ready" || after.AttachedTo != "" {
		t.Fatalf("docker delete orphaned attached disk: %+v %v", after, err)
	}
	if _, err := r.CreateVM(context.Background(), api.CreateVmReq{VmID: "q-stop", EnvID: "env-g1", Image: "alpine", Engine: model.Qemu, CPU: 1, Mem: 128, Disk: 128, InitialStopped: true}); !errors.As(err, &typed) || typed.Code != "missing_identity" {
		t.Fatalf("expected missing_identity for unfenced InitialStopped, got %v", err)
	}
}

func TestSnapshotAndFreezeRequireGenerationSuffix(t *testing.T) {
	r, _, _ := managedFixture(t)
	ctx := managedContext("ws-g1", 1)
	req := requestFixture()
	req.EnvID = "ws-g1"
	req.DurableRoot = true
	req.RootVolumeID = "root-g1"
	req.InitialStopped = true
	vm, err := r.CreateVM(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	var typed *api.BoundaryError
	for _, bad := range []string{"snap1", "snap-g0", "snap-g01"} {
		if _, err := r.SnapshotVolume(ctx, req.RootVolumeID, bad); !errors.As(err, &typed) || typed.Code != "invalid_snapshot" {
			t.Fatalf("SnapshotVolume accepted %q: %v", bad, err)
		}
		if _, err := r.freeze(ctx, vm.ID, bad); !errors.As(err, &typed) || typed.Code != "invalid_snapshot" {
			t.Fatalf("freeze accepted %q: %v", bad, err)
		}
	}
	if _, err := r.freeze(ctx, vm.ID, "recovery-g2"); !errors.As(err, &typed) || typed.Code != "invalid_snapshot" {
		t.Fatalf("freeze accepted mismatched generation: %v", err)
	}
}

func TestDetachVolumeValidatesRole(t *testing.T) {
	r, _, _ := managedFixture(t)
	ctx := managedContext("ws-g1", 1)
	req := requestFixture()
	req.EnvID = "ws-g1"
	req.DurableRoot = true
	req.RootVolumeID = "root-g1"
	req.InitialStopped = true
	vm, err := r.CreateVM(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	var typed *api.BoundaryError
	for _, bad := range []string{"", "bogus", "data"} {
		if err := r.DetachVolume(ctx, req.RootVolumeID, model.VolumeBinding{VMID: vm.ID, Role: bad}); !errors.As(err, &typed) || typed.Code != "invalid_volume_role" {
			t.Fatalf("detach accepted role %q: %v", bad, err)
		}
	}
	if err := r.DetachVolume(ctx, req.RootVolumeID, model.VolumeBinding{VMID: vm.ID, Role: "root"}); err != nil {
		t.Fatalf("detach with matching role failed: %v", err)
	}
}

func TestCreateVolumeChecksRetainAndArchivePhaseOnCollision(t *testing.T) {
	r := diskFixture(t)
	ctx := context.Background()
	spec := model.VolumeSpec{ID: "data-g1", Generation: 1, SizeMiB: 1, Retain: false}
	if _, err := r.CreateVolume(ctx, spec); err != nil {
		t.Fatal(err)
	}
	changed := spec
	changed.Retain = true
	var typed *api.BoundaryError
	if _, err := r.CreateVolume(ctx, changed); !errors.As(err, &typed) || typed.Code != "fingerprint_conflict" {
		t.Fatalf("expected fingerprint_conflict for changed retain, got %v", err)
	}
	arch := model.Volume{ID: "arch-g1", HostID: r.hostID, Generation: 1, SizeMiB: 1, Format: "raw", State: "creating", Phase: "archive", CreatedAt: 1}
	if err := saveDisk(ctx, r.db.conn, "volumes", arch.ID, arch); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateVolume(ctx, model.VolumeSpec{ID: arch.ID, Generation: 1, SizeMiB: 1, Retain: true}); !errors.As(err, &typed) || typed.Code != "volume_busy" {
		t.Fatalf("expected volume_busy for archive collision, got %v", err)
	}
}
