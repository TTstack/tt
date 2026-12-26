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
	previous := *vm
	previousDisk := vm.ReservedDisk()
	var previousRoot *model.Volume
	var diskDelta uint32
	vm.PendingResources = &target
	message := "resource update pending; retry the recorded target if interrupted"
	vm.Error = &message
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
		if vm.Options.RootManaged {
			if vm.Options.RootVolumeID == "" {
				return model.Unit{}, diskAPIError("state", "root_detached", "attach a root volume before resizing")
			}
			root, err := db.GetVolume(ctx, vm.Options.RootVolumeID)
			if err != nil {
				return model.Unit{}, err
			}
			if root == nil {
				return model.Unit{}, diskAPIError("terminal", "not_found", "root volume not found")
			}
			if target.Disk < root.SizeMiB || target.Disk > 1<<20 {
				return model.Unit{}, diskAPIError("terminal", "volume_shrink", "volume size must grow within the supported range")
			}
			saved := *root
			previousRoot = &saved
			nextRoot := *root
			nextRoot.SizeMiB = max(root.SizeMiB, target.Disk)
			diskDelta = model.SatSub(nextRoot.ReservedMiB(), root.ReservedMiB())
			if !fresh.Resource.CanFit(target.CPU, vm.Engine.MemoryReservation(target.Mem), diskDelta) {
				return model.Unit{}, apiError(409, "insufficient resources on the workspace host")
			}
			if err := db.transaction(ctx, "managed resize admission", func(tx *DB) error {
				if err := tx.PutVM(ctx, vm); err != nil {
					return err
				}
				if target.Disk > root.SizeMiB {
					nextRoot.PendingSizeMiB = target.Disk
					nextRoot.State = "growing"
					nextRoot.Phase = "growing"
					if err := tx.PutVolume(ctx, &nextRoot); err != nil {
						return err
					}
					fresh.Resource.DiskUsed = model.SatAdd(fresh.Resource.DiskUsed, diskDelta)
					return tx.PutHost(ctx, fresh)
				}
				return nil
			}); err != nil {
				return model.Unit{}, err
			}
			s.revision.Add(1)
			return model.Unit{}, nil
		}
		if !fresh.Resource.CanFit(target.CPU, vm.Engine.MemoryReservation(target.Mem), model.SatSub(disk, previousDisk)) {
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
	result, apiErr := s.sendResize(ctx, client, *host, *vm, previous, previousRoot, diskDelta, target, disk)
	reader, err = s.clientFactory(5 * time.Second)
	if err != nil {
		return nil, internal(err)
	}
	s.refreshHosts(ctx, reader, &original.EnvID)
	return result, apiErr
}
func (s *Server) sendResize(ctx context.Context, client *agentClient, host model.Host, vm, previous model.Vm, previousRoot *model.Volume, diskDelta uint32, target model.VmResources, disk uint32) (*model.Vm, *APIError) {
	rollback := func() error {
		_, err := withDB(s, func(db *DB) (model.Unit, error) {
			if previousRoot != nil {
				return model.Unit{}, db.transaction(ctx, "managed resize rollback", func(tx *DB) error {
					if err := tx.PutVM(ctx, &previous); err != nil {
						return err
					}
					if previousRoot.PendingSizeMiB == 0 && diskDelta > 0 {
						if err := tx.PutVolume(ctx, previousRoot); err != nil {
							return err
						}
						fresh, err := tx.GetHost(ctx, host.ID)
						if err != nil {
							return err
						}
						if fresh != nil {
							fresh.Resource.DiskUsed = model.SatSub(fresh.Resource.DiskUsed, diskDelta)
							return tx.PutHost(ctx, fresh)
						}
					}
					return nil
				})
			}
			return model.Unit{}, db.PutVMObservation(ctx, &previous, vm.ReservedDisk())
		})
		return err
	}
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
		if reply.Failure != nil {
			definitive := previous.PendingResources == nil && (reply.Failure.Class == "state" || reply.Failure.Class == "terminal" || reply.Failure.Class == "denied")
			if definitive {
				if err := rollback(); err != nil {
					return nil, internal(err)
				}
			}
			return nil, internal(reply.Failure)
		}
		if previous.PendingResources == nil && (status == 400 || status == 409) {
			if err := rollback(); err != nil {
				return nil, internal(err)
			}
		}
		resultStatus := 502
		if status >= 400 && status < 500 {
			resultStatus = status
		}
		message := "resource update failed"
		if reply.Error != nil {
			message = *reply.Error
		}
		return nil, apiError(resultStatus, message)
	}
	confirmed := reply.Data
	if confirmed == nil {
		return nil, internal(fmt.Errorf("agent returned no VM"))
	}
	if confirmed.ID != vm.ID || confirmed.EnvID != vm.EnvID || confirmed.HostID != vm.HostID || confirmed.State != model.VmStopped || confirmed.PendingResources != nil || confirmed.CPU != target.CPU || confirmed.Mem != target.Mem || confirmed.Options.RequestedDisk != target.Disk || confirmed.Disk != disk {
		return nil, apiError(502, "agent returned inconsistent resource update")
	}
	if _, err := withDB(s, func(db *DB) (model.Unit, error) {
		if previousRoot != nil {
			updatedRoot := *previousRoot
			updatedRoot.SizeMiB = target.Disk
			updatedRoot.PendingSizeMiB = 0
			updatedRoot.State = "attached"
			updatedRoot.Phase = "ready"
			return model.Unit{}, db.transaction(ctx, "managed resize confirm", func(tx *DB) error {
				if err := tx.PutVM(ctx, confirmed); err != nil {
					return err
				}
				return tx.PutVolume(ctx, &updatedRoot)
			})
		}
		return model.Unit{}, db.PutVM(ctx, confirmed)
	}); err != nil {
		return nil, internal(err)
	}
	return confirmed, nil
}
