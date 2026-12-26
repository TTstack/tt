package ctl

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/TTstack/tt/internal/api"
	"github.com/TTstack/tt/internal/command"
	"github.com/TTstack/tt/internal/model"
)

func TestImageAcceptancePublishesObservedCatalogBeforeScheduling(t *testing.T) {
	ctx := context.Background()
	s := newServer(testDB(t), nil)
	id := "sha256-" + strings.Repeat("d", 64) + "-g1"
	info := api.AgentInfo{Storage: model.File, Engines: model.List[model.Engine]{model.Qemu}, HostID: "host", Images: model.List[string]{id}, ImageSizes: model.Map[string, uint32]{id: 16}, Resource: model.Resource{DiskUsed: 96}}
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { api.WriteJSON(w, 200, api.Success(info)) }))
	defer peer.Close()
	host := managedHost()
	host.Addr = strings.TrimPrefix(peer.URL, "http://")
	host.Resource.DiskUsed = 128
	if err := s.db.PutHost(ctx, &host); err != nil {
		t.Fatal(err)
	}
	client, err := newAgentClient(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.confirmImageCatalog(ctx, client, imageTarget{host.ID, host.Addr}, id, 16); err != nil {
		t.Fatal(err)
	}
	saved, err := s.db.GetHost(ctx, host.ID)
	if err != nil || len(saved.Images) != 1 || saved.Images[0] != id || saved.ImageSizes[id] != 16 || saved.Resource.DiskUsed != 128 {
		t.Fatal(saved, err)
	}
	info.HostID = "replacement"
	if err = s.confirmImageCatalog(ctx, client, imageTarget{host.ID, host.Addr}, id, 16); err == nil {
		t.Fatal("replacement observation changed known host catalog")
	}
}

func TestImagePlanPinsCompleteReceiverSetAndImmutableProfile(t *testing.T) {
	ctx := context.Background()
	s := newServer(testDB(t), nil)
	h := managedHost()
	h.StorageFeatures.ImagePull = true
	h.StorageFeatures.ImageCatalog = true
	if err := s.db.PutHost(ctx, &h); err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("b", 64)
	id := "sha256-" + digest + "-g1"
	request := api.ArchiveImportRequest{Pull: model.ArchivePull{ID: id, SHA256: digest, Bytes: 100, ExpandedMiB: 96}, Spec: model.VolumeSpec{Engine: model.Qemu, SizeMiB: 16}}
	plan, err := s.planImage(ctx, id, request, false)
	if err != nil || len(plan.Targets) != 1 || plan.Targets[0].ID != h.ID {
		t.Fatal(plan, err)
	}
	// Host catalog changes cannot redirect a replay or shrink retirement's set.
	h.State = model.HostOffline
	if err = s.db.PutHost(ctx, &h); err != nil {
		t.Fatal(err)
	}
	extra := managedHost()
	extra.ID = "new-host"
	extra.StorageFeatures.ImagePull = true
	extra.StorageFeatures.ImageCatalog = true
	if err = s.db.PutHost(ctx, &extra); err != nil {
		t.Fatal(err)
	}
	again, err := s.planImage(ctx, id, request, false)
	if err != nil || len(again.Targets) != 1 || again.Targets[0] != plan.Targets[0] {
		t.Fatal(again, err)
	}
	// A fresh authorized distribution expands the set without forgetting the
	// offline predecessor. Its replay freezes that expanded set.
	nextCtx := command.WithContext(ctx, command.Envelope{Subject: id, Key: "explicit-redistribution", Token: 2, Generation: 1, Fingerprint: strings.Repeat("e", 64)})
	expanded, err := s.planImage(nextCtx, id, request, false)
	if err != nil || len(expanded.Targets) != 2 || expanded.Targets[0] != plan.Targets[0] {
		t.Fatal(expanded, err)
	}
	changed := request
	changed.Spec.Engine = model.Firecracker
	if _, err = s.planImage(ctx, id, changed, false); err == nil {
		t.Fatal("changed image profile accepted")
	}
	retired, err := s.planImage(ctx, id, api.ArchiveImportRequest{}, true)
	if err != nil || !retired.Deleting || len(retired.Targets) != 2 || retired.Targets[0] != plan.Targets[0] {
		t.Fatal(retired, err)
	}
	if _, err = s.planImage(ctx, id, request, false); err == nil {
		t.Fatal("retired catalog dispatched another pull")
	}
}
func TestImageProfileRequiresNegotiatedCatalog(t *testing.T) {
	ctx := context.Background()
	s := newServer(testDB(t), nil)
	h := managedHost()
	h.StorageFeatures.ImagePull = true
	if err := s.db.PutHost(ctx, &h); err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("c", 64)
	id := "sha256-" + digest + "-g1"
	request := api.ArchiveImportRequest{Pull: model.ArchivePull{ID: id, SHA256: digest, Bytes: 100, ExpandedMiB: 96}, Spec: model.VolumeSpec{Engine: model.Qemu, SizeMiB: 16}}
	if _, err := s.planImage(ctx, id, request, false); err == nil {
		t.Fatal("unknown image profile feature accepted")
	}
}

func TestEnsureAndImportRejectInvalidInputsBeforePersistingPlans(t *testing.T) {
	ctx := context.Background()
	s := newServer(testDB(t), nil)
	h := managedHost()
	h.StorageFeatures.Archives = true
	h.StorageFeatures.ImagePull = true
	h.StorageFeatures.ImageCatalog = true
	if err := s.db.PutHost(ctx, &h); err != nil {
		t.Fatal(err)
	}
	handler := s.Handler()
	digest := strings.Repeat("a", 64)
	imgID := "sha256-" + digest + "-g1"
	for _, body := range []string{
		`{"pull":{"id":"` + imgID + `","sha256":"` + digest + `","bytes":0,"expanded_mib":96},"spec":{"id":"","generation":0,"size_mib":0,"retain":false}}`,
		`{"pull":{"id":"` + imgID + `","sha256":"` + digest + `","bytes":100,"expanded_mib":96},"spec":{"id":"","generation":0,"size_mib":16,"retain":false}}`,
	} {
		req := httptest.NewRequest("POST", "/api/images/"+imgID+"/ensure", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Compute-Command", `{"subject":"`+imgID+`","generation":1,"token":1,"key":"k","fingerprint":"`+strings.Repeat("b", 64)+`"}`)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != 400 {
			t.Fatalf("expected 400 for invalid ensure body %s, got %d %s", body, w.Code, w.Body.String())
		}
		plan, err := queryOne[imagePlan](ctx, s.db.q, "SELECT data FROM image_catalog WHERE id=?1", imgID)
		if err != nil || plan != nil {
			t.Fatalf("invalid ensure persisted image plan: %+v %v", plan, err)
		}
	}
	volID := "imp-g1"
	upper := strings.Repeat("A", 64)
	req := httptest.NewRequest("POST", "/api/volumes/"+volID+"/import", strings.NewReader(`{"pull":{"id":"`+volID+`","sha256":"`+upper+`","bytes":100,"expanded_mib":16},"spec":{"id":"`+volID+`","generation":1,"size_mib":16,"retain":false}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Compute-Command", `{"subject":"`+volID+`","generation":1,"token":1,"key":"k","fingerprint":"`+strings.Repeat("c", 64)+`"}`)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != 400 {
		t.Fatalf("expected 400 for uppercase archive digest, got %d %s", w.Code, w.Body.String())
	}
	if vol, err := s.db.GetVolume(ctx, volID); err != nil || vol != nil {
		t.Fatalf("invalid import persisted volume: %+v %v", vol, err)
	}
}
