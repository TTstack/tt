package ctl

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/TTstack/tt/internal/capability"
	"github.com/TTstack/tt/internal/model"
)

func (s *Server) resizeVM(ctx context.Context, id string, target model.VmResources) (*model.Vm, *APIError) {
	if target.CPU == 0 || target.Mem == 0 || target.Disk == 0 {
		return nil, apiError(400, "cpu, memory and root disk must be > 0")
	}
	original, err := withDB(s, func(db *DB) (*model.Vm, error) { return db.GetVM(ctx, id) })
	if err != nil {
		return nil, internal(err)
	}
	if original == nil {
		return nil, apiError(404, "VM not found")
	}
	operation, apiErr := s.beginOperation(original.EnvID)
	if apiErr != nil {
		return nil, apiErr
	}
	defer operation.Close()
	detail, apiErr := s.environmentDetail(ctx, original.EnvID)
	if apiErr != nil {
		return nil, apiErr
	}
	if detail.Env.State == model.EnvCreating || detail.Env.State == model.EnvDeleting {
		return nil, apiError(409, "environment has an operation in progress")
	}
	client, err := s.clientFactory(360 * time.Second)
	if err != nil {
		return nil, internal(err)
	}
	reader, err := s.clientFactory(5 * time.Second)
	if err != nil {
		return nil, internal(err)
	}
	s.refreshHosts(ctx, reader, &original.EnvID)
	vm, err := withDB(s, func(db *DB) (*model.Vm, error) { return db.GetVM(ctx, id) })
	if err != nil {
		return nil, internal(err)
	}
	if vm == nil {
		return nil, internal(fmt.Errorf("VM disappeared"))
	}
	host, err := withDB(s, func(db *DB) (*model.Host, error) { return db.GetHost(ctx, vm.HostID) })
	if err != nil {
		return nil, internal(err)
	}
	if host == nil {
		return nil, internal(fmt.Errorf("VM host missing"))
	}
	if host.State != model.HostOnline {
		return nil, apiError(503, "VM host is offline")
	}
	if err := capability.Resources.RequireDesign(vm.Engine, host.Storage); err != nil {
		return nil, apiError(400, err.Error())
	}
	if vm.PendingResources == nil {
		if err := capability.RequireHost(*host, vm.Engine, []capability.Feature{capability.Resources}); err != nil {
			return nil, apiError(400, err.Error())
		}
	}
	if vm.Backup.Busy() || (vm.Backup.HasArtifacts() && target.Disk != model.SatSub(vm.Disk, vm.Options.ConfigDiskMiB(vm.Engine))) {
		return nil, apiError(409, "backup operation or artifacts prevent this resource update; inspect/remove backups first")
	}
	if vm.State != model.VmStopped || (vm.PendingResources != nil && *vm.PendingResources != target) {
		return nil, apiError(409, "stop the VM first; an unfinished update must use its recorded target")
	}
	overhead := vm.Options.ConfigDiskMiB(vm.Engine)
	if target.Disk > math.MaxUint32-overhead {
		return nil, apiError(400, "disk overflow")
	}
	disk := target.Disk + overhead
	if target.Disk < vm.Options.RequestedDisk || disk < vm.Disk {
		return nil, apiError(400, "disk shrinking is not supported")
	}
	var root *model.Volume
	if vm.Options.RootManaged {
		if vm.Options.RootVolumeID == "" {
			return nil, diskAPIError("state", "root_detached", "attach a root volume before resizing")
		}
		root, err = withDB(s, func(db *DB) (*model.Volume, error) { return db.GetVolume(ctx, vm.Options.RootVolumeID) })
		if err != nil {
			return nil, internal(err)
		}
		if root == nil || root.HostID != vm.HostID {
			return nil, diskAPIError("terminal", "not_found", "root volume does not exist")
		}
		if target.Disk < root.SizeMiB {
			return nil, apiError(400, "disk shrinking is not supported")
		}
	}
	previous := *vm
	previousDisk := vm.ReservedDisk()
	vm.PendingResources = &target
	message := "resource update pending; retry the recorded target if interrupted"
	vm.Error = &message
	var charged *model.Volume
	var chargedDelta uint32
	reservedGrowth := false
	if _, err := withDB(s, func(db *DB) (model.Unit, error) {
		// Re-check capacity under the database lock so a concurrently planned
		// environment cannot slip through between the check and the intent.
		fresh, err := db.GetHost(ctx, host.ID)
		if err != nil {
			return model.Unit{}, err
		}
		if fresh == nil {
			return model.Unit{}, apiError(409, "the workspace host was removed")
		}
		diskCharge := model.SatSub(disk, previousDisk)
		if root != nil {
			current, err := db.GetVolume(ctx, root.ID)
			if err != nil {
				return model.Unit{}, err
			}
			if current == nil || current.HostID != vm.HostID || target.Disk < current.SizeMiB {
				return model.Unit{}, apiError(409, "root volume changed; inspect it before retrying")
			}
			root = current
			next := *current
			next.SizeMiB = target.Disk
			diskCharge = model.SatSub(next.ReservedMiB(), current.ReservedMiB())
			if diskCharge > 0 || current.State == "growing" || current.PendingSizeMiB != 0 {
				prior := *current
				next.PendingSizeMiB = target.Disk
				next.State = "growing"
				next.Phase = "growing"
				next.Revision++
				if err := db.transaction(ctx, "managed root resize", func(tx *DB) error {
					if !fresh.Resource.CanFit(target.CPU, vm.Engine.MemoryReservation(target.Mem), diskCharge) {
						return apiError(409, "insufficient resources on the workspace host")
					}
					fresh.Resource.DiskUsed = model.SatAdd(fresh.Resource.DiskUsed, diskCharge)
					if err := tx.PutVolume(ctx, &next); err != nil {
						return err
					}
					if err := tx.PutVM(ctx, vm); err != nil {
						return err
					}
					fresh.Resource.DiskUsed = model.SatAdd(model.SatSub(fresh.Resource.DiskUsed, previousDisk), vm.ReservedDisk())
					return tx.PutHost(ctx, fresh)
				}); err != nil {
					return model.Unit{}, err
				}
				reservedGrowth = true
				if diskCharge > 0 {
					charged = &prior
					chargedDelta = diskCharge
				}
				s.revision.Add(1)
				return model.Unit{}, nil
			}
		}
		if !fresh.Resource.CanFit(target.CPU, vm.Engine.MemoryReservation(target.Mem), diskCharge) {
			return model.Unit{}, apiError(409, "insufficient resources on the workspace host")
		}
		if err := db.PutVMObservation(ctx, vm, previousDisk); err != nil {
			return model.Unit{}, err
		}
		s.revision.Add(1)
		return model.Unit{}, nil
	}); err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			return nil, apiErr
		}
		return nil, internal(err)
	}
	result, apiErr := s.sendResize(ctx, client, *host, *vm, previous, target, disk)
	if reservedGrowth {
		if apiErr == nil {
			if err := s.publishManagedRoot(ctx, root, target.Disk); err != nil {
				return nil, internal(err)
			}
		} else if charged != nil && previous.PendingResources == nil && definitiveResizeRefusal(apiErr) {
			if err := s.restoreManagedRoot(ctx, charged, chargedDelta); err != nil {
				return nil, internal(err)
			}
		}
	}
	reader, err = s.clientFactory(5 * time.Second)
	if err != nil {
		return nil, internal(err)
	}
	s.refreshHosts(ctx, reader, &original.EnvID)
	return result, apiErr
}
func (s *Server) sendResize(ctx context.Context, client *agentClient, host model.Host, vm, previous model.Vm, target model.VmResources, disk uint32) (*model.Vm, *APIError) {
	response, err := client.request(ctx, "POST", host.Addr, "/api/vms/"+vm.ID+"/resources", target, nil)
	if err != nil {
		return nil, apiError(502, "resource update outcome unknown; inspect VM before retrying: "+err.Error())
	}
	status := response.StatusCode
	reply, err := decodeResponse[model.Vm](response)
	if err != nil {
		return nil, apiError(502, "invalid agent response: "+err.Error())
	}
	if !successful(status) || !reply.OK {
		refusal := apiError(502, "resource update failed")
		if reply.Failure != nil {
			refusal = internal(reply.Failure)
		} else {
			if status >= 400 && status < 500 {
				refusal.Status = status
			}
			if reply.Error != nil {
				refusal.Message = *reply.Error
			}
		}
		if previous.PendingResources == nil && definitiveResizeRefusal(refusal) {
			if _, err := withDB(s, func(db *DB) (model.Unit, error) {
				return model.Unit{}, db.PutVMObservation(ctx, &previous, vm.ReservedDisk())
			}); err != nil {
				return nil, internal(err)
			}
		}
		return nil, refusal
	}
	confirmed := reply.Data
	if confirmed == nil {
		return nil, internal(fmt.Errorf("agent returned no VM"))
	}
	if confirmed.ID != vm.ID || confirmed.EnvID != vm.EnvID || confirmed.HostID != vm.HostID || confirmed.State != model.VmStopped || confirmed.PendingResources != nil || confirmed.CPU != target.CPU || confirmed.Mem != target.Mem || confirmed.Options.RequestedDisk != target.Disk || confirmed.Disk != disk {
		return nil, apiError(502, "agent returned inconsistent resource update")
	}
	if _, err := withDB(s, func(db *DB) (model.Unit, error) { return model.Unit{}, db.PutVM(ctx, confirmed) }); err != nil {
		return nil, internal(err)
	}
	return confirmed, nil
}

func definitiveResizeRefusal(err *APIError) bool {
	if err == nil {
		return false
	}
	if err.Failure != nil {
		return err.Failure.Class == "terminal" || err.Failure.Class == "state"
	}
	return err.Status == 400 || err.Status == 409
}

func (s *Server) publishManagedRoot(ctx context.Context, current *model.Volume, size uint32) error {
	published := *current
	published.SizeMiB = size
	published.PendingSizeMiB = 0
	published.Phase = "ready"
	published.State = "ready"
	published.Error = nil
	if published.AttachedTo != "" {
		published.State = "attached"
	}
	published.Revision++
	_, err := withDB(s, func(db *DB) (model.Unit, error) { return model.Unit{}, db.PutVolume(ctx, &published) })
	return err
}

func (s *Server) restoreManagedRoot(ctx context.Context, previous *model.Volume, delta uint32) error {
	_, err := withDB(s, func(db *DB) (model.Unit, error) {
		return model.Unit{}, db.transaction(ctx, "managed root resize release", func(tx *DB) error {
			if err := tx.PutVolume(ctx, previous); err != nil {
				return err
			}
			host, err := tx.GetHost(ctx, previous.HostID)
			if err != nil || host == nil {
				return err
			}
			host.Resource.DiskUsed = model.SatSub(host.Resource.DiskUsed, delta)
			return tx.PutHost(ctx, host)
		})
	})
	return err
}
