package ctl

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/TTstack/tt/internal/api"
	"github.com/TTstack/tt/internal/command"
	"github.com/TTstack/tt/internal/model"
)

func managedHost() model.Host {
	host := hostRecord("host")
	host.Images = model.List[string]{"ubuntu"}
	host.ImageSizes = model.Map[string, uint32]{"ubuntu": 16}
	host.StorageFeatures = &model.StorageFeatures{ProtocolVersion: 1, Volumes: true, Snapshots: true, DataDisks: true}
	return host
}
func TestArchiveStagingRemainsPendingUntilPublication(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	volume := model.Volume{ID: "disk-g1", HostID: "host", Generation: 1, SizeMiB: 10, Format: "raw", State: "creating", Phase: "archive", StagingMiB: 40, CreatedAt: 1}
	if err := db.PutVolume(ctx, &volume); err != nil {
		t.Fatal(err)
	}
	got, err := db.pendingDiskReservation(ctx, "host")
	if err != nil || got != volume.ReservedMiB()+40 {
		t.Fatal(got, volume.ReservedMiB(), err)
	}
}

func TestManagedEnvironmentPlanIsAtomicAndReplayUsesOriginalIdentity(t *testing.T) {
	ctx := command.WithContext(context.Background(), command.Envelope{Subject: "workspace-g1", Generation: 1, Token: 1, Key: "create", Fingerprint: strings.Repeat("a", 64)})
	server := newServer(testDB(t), nil)
	host := managedHost()
	if err := server.db.PutHost(ctx, &host); err != nil {
		t.Fatal(err)
	}
	size := uint32(128)
	request := api.CreateEnvReq{ID: "workspace-g1", Owner: "owner", VMs: model.List[api.VmSpec]{{Image: "ubuntu", Engine: model.Qemu, Disk: &size, DurableRoot: true}}}
	first, failure := server.planEnvironment(ctx, request, 100, 0)
	if failure != nil {
		t.Fatal(failure)
	}
	if len(first) != 1 || first[0].request.RootVolumeID == "" || first[0].request.VolumeOwner != "owner" {
		t.Fatal(first)
	}
	root, err := server.db.GetVolume(ctx, first[0].request.RootVolumeID)
	if err != nil || root == nil || root.State != "creating" {
		t.Fatal(root, err)
	}
	before, err := server.db.GetHost(ctx, "host")
	if err != nil {
		t.Fatal(err)
	}
	if before.Resource.DiskUsed != root.ReservedMiB() {
		t.Fatal("managed root was not charged exactly once", before.Resource.DiskUsed, root.ReservedMiB())
	}
	replay, failure := server.planEnvironment(ctx, request, 200, 0)
	if failure != nil {
		t.Fatal(failure)
	}
	after, err := server.db.GetHost(ctx, "host")
	if err != nil {
		t.Fatal(err)
	}
	if len(replay) != 1 || replay[0].request.VmID != first[0].request.VmID || replay[0].request.RootVolumeID != root.ID || after.Resource.DiskUsed != before.Resource.DiskUsed {
		t.Fatal("replay changed placement or reservation", first, replay, before, after)
	}
}
func TestLegacyHostCannotReceiveManagedDiskOptions(t *testing.T) {
	host := managedHost()
	host.StorageFeatures = nil
	size := uint32(128)
	if _, err := PlaceVM([]model.Host{host}, api.VmSpec{Image: "ubuntu", Engine: model.Qemu, Disk: &size, DurableRoot: true}, HostImages{"host": {"ubuntu": true}}); err == nil {
		t.Fatal("unknown storage protocol accepted")
	}
	host.StorageFeatures = &model.StorageFeatures{ProtocolVersion: 99, Volumes: true}
	if _, err := PlaceVM([]model.Host{host}, api.VmSpec{Image: "ubuntu", Engine: model.Qemu, Disk: &size, DurableRoot: true}, nil); err == nil {
		t.Fatal("newer storage protocol accepted")
	}
}
func TestDiskObservationCannotEraseUnsettledGrowthReservation(t *testing.T) {
	known := model.Volume{ID: "disk-g1", HostID: "host", Owner: "owner", Generation: 1, Revision: 1, SizeMiB: 3, PendingSizeMiB: 3, Format: "raw", State: "growing", Phase: "growing"}
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actual := known
		actual.SizeMiB = 1
		actual.PendingSizeMiB = 0
		actual.State = "ready"
		actual.Phase = "ready"
		api.WriteJSON(w, 200, api.Success(actual))
	}))
	defer agent.Close()
	server := newServer(testDB(t), nil)
	host := managedHost()
	host.Addr = strings.TrimPrefix(agent.URL, "http://")
	ctx := context.Background()
	if err := server.db.PutHost(ctx, &host); err != nil {
		t.Fatal(err)
	}
	if err := server.db.PutVolume(ctx, &known); err != nil {
		t.Fatal(err)
	}
	observed, failure := server.getVolume(ctx, known.ID)
	if failure != nil {
		t.Fatal(failure)
	}
	if observed.SizeMiB != 3 || observed.PendingSizeMiB != 3 || observed.State != "growing" {
		t.Fatal("old observation released pending growth", observed)
	}
}
func TestDelayedCheckpointReadCannotReviveDeletionTombstone(t *testing.T) {
	known := model.VolumeSnapshot{ID: "point-g1", VolumeID: "disk-g1", HostID: "host", Generation: 1, Revision: 1, State: "ready", Phase: "ready", Source: model.Volume{ID: "disk-g1", Generation: 1, SizeMiB: 1}}
	entered := make(chan struct{})
	release := make(chan struct{})
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		api.WriteJSON(w, 200, api.Success(known))
	}))
	defer agent.Close()
	server := newServer(testDB(t), nil)
	host := managedHost()
	host.Addr = strings.TrimPrefix(agent.URL, "http://")
	ctx := context.Background()
	if err := server.db.PutHost(ctx, &host); err != nil {
		t.Fatal(err)
	}
	if err := server.db.PutVolumeSnapshot(ctx, &known); err != nil {
		t.Fatal(err)
	}
	done := make(chan model.VolumeSnapshot, 1)
	failures := make(chan *APIError, 1)
	go func() { point, failure := server.getVolumeSnapshot(ctx, known.ID); done <- point; failures <- failure }()
	<-entered
	deleted := known
	deleted.State = "deleted"
	deleted.Phase = "deleted"
	deleted.Revision = 2
	if _, err := withDB(server, func(db *DB) (model.Unit, error) { return model.Unit{}, db.PutVolumeSnapshot(ctx, &deleted) }); err != nil {
		t.Fatal(err)
	}
	close(release)
	if point := <-done; point.State != "deleted" {
		t.Fatal("late read revived checkpoint", point)
	}
	if failure := <-failures; failure != nil {
		t.Fatal(failure)
	}
}

func TestBatchPlacementReservesComposedRootFootprint(t *testing.T) {
	host := managedHost()
	host.Resource.DiskTotal = 375
	size := uint32(128)
	spec := api.VmSpec{Image: "ubuntu", Engine: model.Qemu, Disk: &size, DurableRoot: true}
	if _, err := ScheduleEnv([]model.Host{host}, []api.VmSpec{spec, spec}, nil); err == nil {
		t.Fatal("batch ignored root metadata and kernel envelope")
	}
	host.Resource.CPUUsed = host.Resource.CPUTotal
	host.Resource.MemUsed = host.Resource.MemTotal
	host.Resource.DiskTotal = 500
	spec.InitialStopped = true
	if _, err := ScheduleEnv([]model.Host{host}, []api.VmSpec{spec, spec}, nil); err != nil {
		t.Fatal("stopped provisioning spent running seats", err)
	}
}

func TestRootDiskHostQualificationRequiresEngineImageAndCapacity(t *testing.T) {
	host := managedHost()
	spec := model.VolumeSpec{Engine: model.Qemu, Image: "ubuntu", SizeMiB: 128}
	if !volumeEngineHost(host, spec, true) {
		t.Fatal("qualified root host refused")
	}
	if volumeEngineHost(host, model.VolumeSpec{Engine: model.Qemu, Image: "missing", SizeMiB: 128}, true) {
		t.Fatal("root disk placed on a host without its image")
	}
	if volumeEngineHost(host, model.VolumeSpec{Engine: model.Qemu, Image: "ubuntu", SizeMiB: 1}, true) {
		t.Fatal("undersized root admitted")
	}
	if !volumeEngineHost(host, model.VolumeSpec{Engine: model.Qemu, Image: "portable-source", SizeMiB: 128}, false) {
		t.Fatal("portable import incorrectly required an existing source image")
	}
	host.Engines = nil
	if volumeEngineHost(host, spec, false) {
		t.Fatal("unbootable archive placement admitted")
	}
}

func TestDeletePlanWithoutExecutorRowSettlesOnlyAfterSuccessfulDeleteACK(t *testing.T) {
	ctx := command.WithContext(context.Background(), command.Envelope{Subject: "planned-g1", Generation: 1, Token: 2, Key: "cleanup", Fingerprint: strings.Repeat("d", 64)})
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "DELETE" {
			if r.Header.Get("X-Compute-Command") == "" {
				t.Error("cleanup was not fenced")
			}
			api.WriteJSON(w, 200, api.Empty())
			return
		}
		api.WriteJSON(w, 404, api.Resp[model.Volume]{Failure: &api.BoundaryError{Class: "terminal", Code: "not_found", Message: "disk absent"}})
	}))
	defer agent.Close()
	server := newServer(testDB(t), nil)
	host := managedHost()
	host.Addr = strings.TrimPrefix(agent.URL, "http://")
	if err := server.db.PutHost(ctx, &host); err != nil {
		t.Fatal(err)
	}
	volume := model.Volume{ID: "planned-g1", HostID: host.ID, Owner: "owner", Generation: 1, SizeMiB: 16, Format: "raw", State: "creating", Phase: "reserved"}
	if err := server.db.PutVolume(ctx, &volume); err != nil {
		t.Fatal(err)
	}
	observed, failure := server.mutateVolume(ctx, volume.ID, "DELETE", "", nil)
	if failure != nil || observed.State != "deleted" {
		t.Fatal(observed, failure)
	}
}

func TestManagedRootResizeUsesVolumeDeltaAndPreservesClassifiedFailure(t *testing.T) {
	ctx := context.Background()
	reject := false
	agentVM := vmRecord("vm", "env", "host")
	agentVM.State = model.VmStopped
	agentVM.Disk = 200
	agentVM.Options.RootManaged = true
	agentVM.Options.RootVolumeID = "root-g1"
	agentVM.Options.RequestedDisk = 200
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/info":
			host := managedHost()
			host.Capabilities = model.List[string]{"qemu_resources"}
			host.Resource.DiskTotal = 350
			host.Resource.DiskUsed = (model.Volume{Image: "ubuntu", SizeMiB: 200, State: "attached"}).ReservedMiB()
			api.WriteJSON(w, 200, api.Success(api.AgentInfo{HostID: "host", Resource: host.Resource, Storage: model.File, Engines: host.Engines, Images: host.Images, ImageSizes: host.ImageSizes, Capabilities: host.Capabilities, CapabilityReport: host.CapabilityReport, StorageFeatures: host.StorageFeatures}))
		case r.Method == "GET" && r.URL.Path == "/api/vms":
			api.WriteJSON(w, 200, api.Success(model.List[model.Vm]{agentVM}))
		case r.Method == "POST" && r.URL.Path == "/api/vms/vm/resources":
			if reject {
				api.WriteJSON(w, 409, api.Resp[model.Vm]{Failure: &api.BoundaryError{Class: "state", Code: "checkpoint_busy", Message: "checkpoint busy"}})
				return
			}
			agentVM.CPU = 1
			agentVM.Mem = 128
			agentVM.Disk = 250
			agentVM.Options.RequestedDisk = 250
			api.WriteJSON(w, 200, api.Success(agentVM))
		default:
			w.WriteHeader(404)
		}
	}))
	defer agent.Close()
	s := newServer(testDB(t), nil)
	host := managedHost()
	host.Capabilities = model.List[string]{"qemu_resources"}
	host.Addr = strings.TrimPrefix(agent.URL, "http://")
	host.Resource.DiskTotal = 350
	root := model.Volume{ID: "root-g1", HostID: "host", Owner: "owner", Generation: 1, SizeMiB: 200, Engine: model.Qemu, Image: "ubuntu", Format: "qcow2", State: "attached", Phase: "ready", AttachedTo: "vm", AttachedEnv: "env"}
	host.Resource.DiskUsed = root.ReservedMiB()
	env := envRecord("env")
	env.State = model.EnvStopped
	env.VmIds = model.List[string]{"vm"}
	vm := agentVM
	if err := s.db.PutHost(ctx, &host); err != nil {
		t.Fatal(err)
	}
	if err := s.db.PutVolume(ctx, &root); err != nil {
		t.Fatal(err)
	}
	if err := s.db.PutEnvironment(ctx, &env, []model.Vm{vm}, nil); err != nil {
		t.Fatal(err)
	}
	reject = true
	_, apiErr := s.resizeVM(ctx, "vm", model.VmResources{CPU: 1, Mem: 128, Disk: 250})
	if apiErr == nil || apiErr.Status != 409 || apiErr.Failure == nil || apiErr.Failure.Code != "checkpoint_busy" {
		t.Fatalf("expected classified checkpoint_busy, got %+v", apiErr)
	}
	storedVM, err := s.db.GetVM(ctx, "vm")
	storedRoot, rootErr := s.db.GetVolume(ctx, root.ID)
	if err != nil || rootErr != nil || storedVM.PendingResources != nil || storedRoot.PendingSizeMiB != 0 || storedRoot.SizeMiB != 200 {
		t.Fatalf("state not rolled back cleanly: %+v %+v %v %v", storedVM, storedRoot, err, rootErr)
	}
	reject = false
	confirmed, apiErr := s.resizeVM(ctx, "vm", model.VmResources{CPU: 1, Mem: 128, Disk: 250})
	if apiErr != nil || confirmed.Disk != 250 {
		t.Fatalf("expected managed resize success on tight budget: %+v %+v", confirmed, apiErr)
	}
	storedRoot, err = s.db.GetVolume(ctx, root.ID)
	if err != nil || storedRoot.SizeMiB != 250 || storedRoot.PendingSizeMiB != 0 || storedRoot.State != "attached" {
		t.Fatalf("root volume not updated after resize: %+v %v", storedRoot, err)
	}
}

func TestApplySnapshotDoesNotDoubleChargeCatalogVolumeAndRefreshesOnDelete(t *testing.T) {
	ctx := context.Background()
	vol := model.Volume{ID: "root-g1", HostID: "host", Owner: "owner", Generation: 1, SizeMiB: 400, Engine: model.Qemu, Image: "ubuntu", Format: "qcow2", State: "creating", Phase: "reserved"}
	used := vol.ReservedMiB()
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/info":
			host := managedHost()
			host.Resource.DiskTotal = 1000
			host.Resource.DiskUsed = used
			api.WriteJSON(w, 200, api.Success(api.AgentInfo{HostID: "host", Resource: host.Resource, Storage: model.File, Engines: host.Engines, Images: host.Images, ImageSizes: host.ImageSizes, Capabilities: host.Capabilities, CapabilityReport: host.CapabilityReport, StorageFeatures: host.StorageFeatures}))
		case r.Method == "GET" && r.URL.Path == "/api/vms":
			api.WriteJSON(w, 200, api.Success(model.List[model.Vm]{}))
		case r.Method == "DELETE" && r.URL.Path == "/api/volumes/root-g1":
			vol.State = "deleted"
			vol.Phase = "deleted"
			vol.Revision++
			used = 0
			api.WriteJSON(w, 200, api.Empty())
		case r.Method == "GET" && r.URL.Path == "/api/volumes/root-g1":
			api.WriteJSON(w, 200, api.Success(vol))
		default:
			w.WriteHeader(404)
		}
	}))
	defer agent.Close()
	s := newServer(testDB(t), nil)
	host := managedHost()
	host.Addr = strings.TrimPrefix(agent.URL, "http://")
	host.Resource.DiskTotal = 1000
	if err := s.db.PutHost(ctx, &host); err != nil {
		t.Fatal(err)
	}
	if err := s.db.PutVolume(ctx, &vol); err != nil {
		t.Fatal(err)
	}
	reader, err := s.clientFactory(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	s.RefreshAllHosts(ctx, reader)
	got, err := s.db.GetHost(ctx, "host")
	if err != nil || got.Resource.DiskUsed != vol.ReservedMiB() {
		t.Fatalf("catalog volume double-charged: got %d want %d err %v", got.Resource.DiskUsed, vol.ReservedMiB(), err)
	}
	cmdCtx := command.WithContext(ctx, command.Envelope{Subject: vol.ID, Generation: 1, Token: 2, Key: "del", Fingerprint: strings.Repeat("e", 64)})
	if _, apiErr := s.mutateVolume(cmdCtx, vol.ID, "DELETE", "", nil); apiErr != nil {
		t.Fatal(apiErr)
	}
	got, err = s.db.GetHost(ctx, "host")
	if err != nil || got.Resource.DiskUsed != 0 {
		t.Fatalf("host disk not refreshed after delete: got %d err %v", got.Resource.DiskUsed, err)
	}
}

func TestManagedEnvironmentRejectsUnsupportedEngineAndManagedRootSSHBeforePlan(t *testing.T) {
	ctx := command.WithContext(context.Background(), command.Envelope{Subject: "env-g1", Generation: 1, Token: 1, Key: "k", Fingerprint: strings.Repeat("a", 64)})
	s := newServer(testDB(t), nil)
	host := managedHost()
	if err := s.db.PutHost(ctx, &host); err != nil {
		t.Fatal(err)
	}
	size := uint32(128)
	for _, tc := range []struct {
		name string
		spec api.VmSpec
		code string
	}{
		{"docker-initial-stopped", api.VmSpec{Image: "alpine", Engine: model.Docker, InitialStopped: true}, "unsupported_engine"},
		{"managed-root-ssh", api.VmSpec{Image: "ubuntu", Engine: model.Qemu, Disk: &size, DurableRoot: true, SSHKeys: model.List[string]{"ssh-ed25519 AAAA user@host"}}, "unimplemented"},
	} {
		_, apiErr := s.createEnvironment(ctx, api.CreateEnvReq{ID: "env-g1", Owner: "o", VMs: model.List[api.VmSpec]{tc.spec}})
		if apiErr == nil || apiErr.Failure == nil || apiErr.Failure.Code != tc.code {
			t.Fatalf("%s: expected %s, got %+v", tc.name, tc.code, apiErr)
		}
		if env, err := s.db.GetEnv(ctx, "env-g1"); err != nil || env != nil {
			t.Fatalf("%s: plan persisted despite rejection: %+v %v", tc.name, env, err)
		}
	}
}

func TestSnapshotAndRecoveryPointRequireGenerationSuffix(t *testing.T) {
	ctx := command.WithContext(context.Background(), command.Envelope{Subject: "vol-g1", Generation: 1, Token: 1, Key: "k", Fingerprint: strings.Repeat("a", 64)})
	vol := model.Volume{ID: "vol-g1", HostID: "host", Owner: "o", Generation: 1, SizeMiB: 16, Format: "raw", State: "ready", Phase: "ready"}
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.WriteJSON(w, 200, api.Success(vol))
	}))
	defer agent.Close()
	s := newServer(testDB(t), nil)
	host := managedHost()
	host.Addr = strings.TrimPrefix(agent.URL, "http://")
	if err := s.db.PutHost(ctx, &host); err != nil {
		t.Fatal(err)
	}
	if err := s.db.PutVolume(ctx, &vol); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"snap1", "snap-g0", "snap-g01"} {
		if _, apiErr := s.snapshotVolume(ctx, vol.ID, bad); apiErr == nil || apiErr.Failure == nil || apiErr.Failure.Code != "invalid_snapshot" {
			t.Fatalf("snapshotVolume accepted %q: %+v", bad, apiErr)
		}
	}
	rpCtx := command.WithContext(context.Background(), command.Envelope{Subject: "env-g1", Generation: 1, Token: 1, Key: "k", Fingerprint: strings.Repeat("b", 64)})
	if _, apiErr := s.createRecoveryPoint(rpCtx, "env-g1", "rp1"); apiErr == nil || apiErr.Failure == nil || apiErr.Failure.Code != "invalid_snapshot" {
		t.Fatalf("createRecoveryPoint accepted suffix-less ID: %+v", apiErr)
	}
	if _, apiErr := s.createRecoveryPoint(rpCtx, "env-g1", "rp-g2"); apiErr == nil || apiErr.Failure == nil || apiErr.Failure.Code != "invalid_snapshot" {
		t.Fatalf("createRecoveryPoint accepted mismatched generation: %+v", apiErr)
	}
}

func TestRestoreRecoveryPointValidatesTargetAndResourcesBeforePersistingIntent(t *testing.T) {
	ctx := context.Background()
	s := newServer(testDB(t), nil)
	zero := uint32(0)
	rpCtx := command.WithContext(ctx, command.Envelope{Subject: "target-g1", Generation: 1, Token: 1, Key: "k", Fingerprint: strings.Repeat("a", 64)})
	if _, apiErr := s.restoreRecoveryPoint(rpCtx, "target-g1", api.RestorePointRequest{PointID: "rp-g1", Owner: "o", CPU: &zero}); apiErr == nil || apiErr.Status != 400 {
		t.Fatalf("expected 400 for zero cpu restore, got %+v", apiErr)
	}
	var count int
	if err := s.db.q.QueryRowContext(ctx, "SELECT COUNT(*) FROM recovery_restores").Scan(&count); err != nil || count != 0 {
		t.Fatalf("invalid restore persisted intent: count=%d err=%v", count, err)
	}
}

func TestVolumeCreateAndImportCheckFullImmutableParametersOnCollision(t *testing.T) {
	ctx := context.Background()
	s := newServer(testDB(t), nil)
	h := managedHost()
	h.StorageFeatures.Archives = true
	if err := s.db.PutHost(ctx, &h); err != nil {
		t.Fatal(err)
	}
	existing := model.Volume{ID: "data-g1", HostID: h.ID, Owner: "o", Generation: 1, SizeMiB: 16, Format: "raw", Retain: false, State: "ready", Phase: "ready"}
	arch := model.Volume{ID: "arch-g1", HostID: h.ID, Owner: "o", Generation: 1, SizeMiB: 16, Format: "raw", Retain: false, State: "creating", Phase: "archive", StagingMiB: 32}
	for _, v := range []*model.Volume{&existing, &arch} {
		if err := s.db.PutVolume(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	createCtx := command.WithContext(ctx, command.Envelope{Subject: existing.ID, Generation: 1, Token: 2, Key: "k2", Fingerprint: strings.Repeat("a", 64)})
	if _, err := s.createVolume(createCtx, model.VolumeSpec{ID: existing.ID, Owner: "o", Generation: 1, SizeMiB: 16, Retain: true}); err == nil || err.Failure == nil || err.Failure.Code != "fingerprint_conflict" {
		t.Fatalf("expected fingerprint_conflict for changed retain, got %+v", err)
	}
	archCtx := command.WithContext(ctx, command.Envelope{Subject: arch.ID, Generation: 1, Token: 2, Key: "k3", Fingerprint: strings.Repeat("b", 64)})
	if _, err := s.createVolume(archCtx, model.VolumeSpec{ID: arch.ID, Owner: "o", Generation: 1, SizeMiB: 16, Retain: false}); err == nil || err.Failure == nil || err.Failure.Code != "volume_busy" {
		t.Fatalf("expected volume_busy for archive collision, got %+v", err)
	}
	handler := s.Handler()
	digest := strings.Repeat("c", 64)
	req := httptest.NewRequest("POST", "/api/volumes/arch-g1/import", strings.NewReader(`{"pull":{"id":"arch-g1","sha256":"`+digest+`","bytes":100,"expanded_mib":64},"spec":{"id":"arch-g1","owner":"o","generation":1,"size_mib":16,"retain":false}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Compute-Command", `{"subject":"arch-g1","generation":1,"token":3,"key":"k4","fingerprint":"`+strings.Repeat("d", 64)+`"}`)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != 400 || !strings.Contains(w.Body.String(), `"fingerprint_conflict"`) {
		t.Fatalf("expected fingerprint_conflict for changed staging_mib: %d %s", w.Code, w.Body.String())
	}
	req2 := httptest.NewRequest("POST", "/api/volumes/data-g1/import", strings.NewReader(`{"pull":{"id":"data-g1","sha256":"`+digest+`","bytes":100,"expanded_mib":16},"spec":{"id":"data-g1","owner":"o","generation":1,"size_mib":16,"retain":false}}`))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("X-Compute-Command", `{"subject":"data-g1","generation":1,"token":3,"key":"k5","fingerprint":"`+strings.Repeat("e", 64)+`"}`)
	w2 := httptest.NewRecorder()
	handler.ServeHTTP(w2, req2)
	if w2.Code != 409 || !strings.Contains(w2.Body.String(), `"volume_busy"`) {
		t.Fatalf("expected volume_busy for non-archive collision: %d %s", w2.Code, w2.Body.String())
	}
}
