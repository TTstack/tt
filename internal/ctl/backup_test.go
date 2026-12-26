package ctl

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/TTstack/tt/internal/api"
	"github.com/TTstack/tt/internal/backup"
	"github.com/TTstack/tt/internal/capability"
	"github.com/TTstack/tt/internal/model"
	"github.com/google/uuid"
)

type backupPeer struct {
	mu                      sync.Mutex
	view                    api.BackupView
	writes                  int
	reject, wrongSettlement bool
}

func (p *backupPeer) get(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	api.WriteJSON(w, 200, api.Success(p.view))
}
func (p *backupPeer) restore(w http.ResponseWriter, r *http.Request) {
	body, ok := api.ReadJSON[api.RestoreBody](w, r)
	if !ok {
		return
	}
	request, err := backup.FromHeaders(api.HeaderText(r.Header, "Idempotency-Key"), api.HeaderText(r.Header, "If-Match"), model.BackupRestore, &body.Generation)
	if err != nil {
		api.WriteJSON(w, 400, api.Failure[model.Unit](err.Error()))
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.reject {
		operation := request.OperationID
		if p.wrongSettlement {
			operation = uuid.NewString()
		}
		w.Header().Set("x-tt-backup-settled", operation)
		w.Header().Set("x-tt-backup-settled-sequence", "0")
		api.WriteJSON(w, 409, api.Failure[model.Unit]("conflict: injected admission rejection"))
		return
	}
	completed, err := backup.Check(p.view.Vm.Backup, request)
	if err != nil || completed {
		api.WriteJSON(w, 409, api.Failure[model.Unit]("unexpected repeated writer"))
		return
	}
	p.writes++
	p.view.Vm.Backup.Sequence++
	p.view.Vm.Backup.Revision = uuid.NewString()
	p.view.Vm.Backup.LastResult = &model.BackupReceipt{Request: request, CompletedAt: 1}
	api.WriteJSON(w, 502, api.Failure[model.Unit]("injected response loss after disk write"))
}
func backupFixture(t *testing.T) (*Server, *backupPeer, model.BackupRequest) {
	t.Helper()
	db := testDB(t)
	s := newServer(db, nil)
	vm := vmRecord("vm", "env", "host")
	vm.CPU = 1
	vm.Mem = 128
	vm.Disk = 16
	vm.State = model.VmStopped
	vm.Backup.Current = &model.BackupGeneration{ID: uuid.NewString(), Backend: model.BackupReflink, RootBytes: 16 * 1024 * 1024, Identity: "file", Dependencies: "boot"}
	peer := &backupPeer{view: api.BackupView{Vm: vm, Enabled: true, Supported: true}}
	httpPeer := httptest.NewServer(api.Router([]api.Route{{Pattern: "/api/vms/{id}/backup", Methods: []string{"GET"}, Handler: peer.get}, {Pattern: "/api/vms/{id}/backup/restore", Methods: []string{"POST"}, Handler: peer.restore}}))
	t.Cleanup(httpPeer.Close)
	host := hostRecord("host")
	host.Addr = strings.TrimPrefix(httpPeer.URL, "http://")
	host.Capabilities = append(model.List[string]{}, capability.LegacyAll...)
	host.Resource.DiskUsed = vm.ReservedDisk()
	env := envRecord("env")
	env.VmIds = model.List[string]{vm.ID}
	env.State = model.EnvStopped
	if err := db.PutHost(context.Background(), &host); err != nil {
		t.Fatal(err)
	}
	if err := db.PutEnvironment(context.Background(), &env, []model.Vm{vm}, nil); err != nil {
		t.Fatal(err)
	}
	request := model.BackupRequest{OperationID: uuid.NewString(), ExpectedRevision: vm.Backup.Revision, Action: model.BackupRestore, Generation: &vm.Backup.Current.ID}
	return s, peer, request
}
func backupHeaders(request model.BackupRequest) http.Header {
	headers := http.Header{}
	headers.Set("Idempotency-Key", request.OperationID)
	headers.Set("If-Match", "\""+request.ExpectedRevision+"\"")
	return headers
}
func TestForwardedRestoreLostReplyReplayAndHeadersAreSafe(t *testing.T) {
	s, peer, request := backupFixture(t)
	ctx := context.Background()
	if _, err := s.backupMutation(ctx, "vm", backupHeaders(request), model.BackupRestore, request.Generation); err == nil || err.Status != 502 {
		t.Fatal(err)
	}
	peer.mu.Lock()
	writes := peer.writes
	peer.mu.Unlock()
	if writes != 1 {
		t.Fatal(writes)
	}
	stored, err := s.db.GetVM(ctx, "vm")
	if err != nil || stored.Backup.Forwarding != nil || stored.Backup.LastResult == nil || !backup.Equal(stored.Backup.LastResult.Request, request) {
		t.Fatal(stored, err)
	}
	replay, apiErr := s.backupMutation(ctx, "vm", backupHeaders(request), model.BackupRestore, request.Generation)
	if apiErr != nil || replay.Vm.Backup.LastResult == nil {
		t.Fatal(replay, apiErr)
	}
	peer.mu.Lock()
	writes = peer.writes
	peer.mu.Unlock()
	if writes != 1 {
		t.Fatal("replayed disk write", writes)
	}
	different := uuid.NewString()
	if _, err := s.backupMutation(ctx, "vm", backupHeaders(request), model.BackupRestore, &different); err == nil || err.Status != 409 {
		t.Fatal(err)
	}
}
func TestForwardedRejectionReleasesOnlyWithMatchingSettledHeader(t *testing.T) {
	for _, wrong := range []bool{false, true} {
		s, peer, request := backupFixture(t)
		peer.mu.Lock()
		peer.reject = true
		peer.wrongSettlement = wrong
		peer.mu.Unlock()
		ctx := context.Background()
		if _, err := s.backupMutation(ctx, "vm", backupHeaders(request), model.BackupRestore, request.Generation); err == nil || err.Status != 409 {
			t.Fatal(err)
		}
		vm, err := s.db.GetVM(ctx, "vm")
		if err != nil {
			t.Fatal(err)
		}
		host, err := s.db.GetHost(ctx, "host")
		if err != nil {
			t.Fatal(err)
		}
		if wrong {
			if vm.Backup.Forwarding == nil || vm.Backup.ForwardingReservedMiB != 16 || host.Resource.DiskUsed != 48 {
				t.Fatal(vm, host)
			}
		} else {
			if vm.Backup.Forwarding != nil || vm.Backup.ForwardingReservedMiB != 0 || host.Resource.DiskUsed != 32 {
				t.Fatal(vm, host)
			}
		}
	}
}
func TestOldObservationsCannotEraseIntentOrRestoreCompletion(t *testing.T) {
	original := vmRecord("vm", "env", "host")
	original.State = model.VmStopped
	original.Disk = 16
	original.CPU = 1
	original.Mem = 128
	request := model.BackupRequest{OperationID: uuid.NewString(), ExpectedRevision: original.Backup.Revision, Action: model.BackupCreate}
	known := original
	known.Backup.Forwarding = &request
	known.Backup.ForwardingReservedMiB = 16
	merged := mergeVMSnapshot(known, original)
	if merged.Backup.Forwarding == nil || merged.ReservedDisk() != 32 {
		t.Fatal(merged)
	}
	settled := uint64(1)
	known.Backup.ForwardingSettledSequence = &settled
	merged = mergeVMSnapshot(known, original)
	if merged.Backup.Forwarding == nil {
		t.Fatal("stale snapshot released reservation")
	}
	actual := original
	actual.Backup.Sequence = 1
	merged = mergeVMSnapshot(known, actual)
	if merged.Backup.Forwarding != nil || merged.Backup.ForwardingReservedMiB != 0 {
		t.Fatal(merged)
	}
	known = original
	known.Backup.Sequence = 2
	known.Backup.LastResult = &model.BackupReceipt{Request: request, CompletedAt: 10}
	known.SSH = &model.SshInfo{Ready: true, Initialized: true, CheckedAt: 20}
	actual = original
	actual.Backup.Sequence = 2
	actual.Backup.Pending = &model.BackupPending{Request: request}
	actual.SSH = &model.SshInfo{Ready: false, Initialized: false}
	merged = mergeVMSnapshot(known, actual)
	if merged.Backup.Pending != nil || merged.Backup.LastResult == nil || merged.SSH == nil || !merged.SSH.Ready || merged.SSH.CheckedAt != 20 {
		t.Fatal(merged)
	}
	target := model.VmResources{CPU: 2, Mem: 256, Disk: 32}
	known = original
	known.PendingResources = &target
	merged = mergeVMSnapshot(known, original)
	if merged.PendingResources == nil || *merged.PendingResources != target || merged.Error == nil {
		t.Fatal(merged)
	}
	actual = original
	actual.CPU = 2
	actual.Mem = 256
	actual.Disk = 32
	actual.Options.RequestedDisk = 32
	merged = mergeVMSnapshot(known, actual)
	if merged.PendingResources != nil {
		t.Fatal("confirmed target retained as pending", merged)
	}
}

func TestBackupHTTPForwardsCommandEnvelopeAndPreservesClassifiedFailure(t *testing.T) {
	ctx := context.Background()
	var forwarded string
	returnFailure := false
	vm := vmRecord("vm", "env-g1", "host")
	vm.State = model.VmStopped
	vm.Options.RequestedDisk = 16
	vm.Disk = 16
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "GET":
			api.WriteJSON(w, 200, api.Success(api.BackupView{Vm: vm, Enabled: true, Supported: true}))
		case "PUT":
			forwarded = r.Header.Get("X-Compute-Command")
			if returnFailure {
				api.WriteJSON(w, 409, api.Resp[api.BackupView]{Failure: &api.BoundaryError{Class: "state", Code: "stale_fence", Message: "stale fence"}})
				return
			}
			vm.Backup.Sequence++
			vm.Backup.LastResult = &model.BackupReceipt{Request: model.BackupRequest{OperationID: r.Header.Get("Idempotency-Key"), ExpectedRevision: strings.Trim(r.Header.Get("If-Match"), `"`), Action: model.BackupCreate}, CompletedAt: 1}
			api.WriteJSON(w, 200, api.Success(api.BackupView{Vm: vm, Enabled: true, Supported: true}))
		default:
			w.WriteHeader(405)
		}
	}))
	defer agent.Close()
	s := newServer(testDB(t), nil)
	host := managedHost()
	host.Addr = strings.TrimPrefix(agent.URL, "http://")
	host.Capabilities = model.List[string]{capability.LegacyBackup, capability.LegacyBackupReflink}
	env := envRecord("env-g1")
	env.State = model.EnvStopped
	env.VmIds = model.List[string]{vm.ID}
	if err := s.db.PutHost(ctx, &host); err != nil {
		t.Fatal(err)
	}
	if err := s.db.PutEnvironment(ctx, &env, []model.Vm{vm}, nil); err != nil {
		t.Fatal(err)
	}
	handler := s.Handler()
	req := httptest.NewRequest("PUT", "/api/vms/vm/backup", nil)
	req.Header.Set("Idempotency-Key", uuid.NewString())
	req.Header.Set("If-Match", `"`+vm.Backup.Revision+`"`)
	req.Header.Set("X-Compute-Command", `{"subject":"env-g1","generation":1,"token":1,"key":"bk1","fingerprint":"`+strings.Repeat("a", 64)+`"}`)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(forwarded, `"key":"bk1/vm"`) {
		t.Fatalf("expected forwarded command envelope: code=%d forwarded=%q body=%s", w.Code, forwarded, w.Body.String())
	}
	returnFailure = true
	req2 := httptest.NewRequest("PUT", "/api/vms/vm/backup", nil)
	req2.Header.Set("Idempotency-Key", uuid.NewString())
	req2.Header.Set("If-Match", `"`+vm.Backup.Revision+`"`)
	req2.Header.Set("X-Compute-Command", `{"subject":"env-g1","generation":1,"token":2,"key":"bk2","fingerprint":"`+strings.Repeat("b", 64)+`"}`)
	w2 := httptest.NewRecorder()
	handler.ServeHTTP(w2, req2)
	if w2.Code != 409 || !strings.Contains(w2.Body.String(), `"stale_fence"`) {
		t.Fatalf("expected classified stale_fence preserved: code=%d body=%s", w2.Code, w2.Body.String())
	}
}
