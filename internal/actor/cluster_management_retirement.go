package actor

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/kercylan98/vivid"
)

// RetirementReport 只描述本次本地退出检查，不停止进程，也不授权后续副本变更。
type RetirementReport struct {
	ObservedAt    time.Time
	ReadyToStop   bool
	Blockers      []string
	Groups        []RetirementGroup
	VirtualActors VirtualRetirement
}

type RetirementGroup struct {
	Scope                string
	Shard                *uint32
	Group                string
	NodeID               uint64
	Known, Removed       bool
	ConfigurationVersion uint64
	Blockers             []string
	Error                string
}

// VirtualRetirement 在各协调器准入锁内采样，未开始排空时即使实例数为零也不算完成。
type VirtualRetirement struct {
	Draining, Finished        bool
	Running, Entries, Pending int
	Error                     string
}

// Retirement 检查全部本地副本和虚拟托管，沿用同一调用预算，不隐式开始排空。
func (c *ClusterManagement) Retirement(ctx context.Context) (RetirementReport, error) {
	report := RetirementReport{ObservedAt: time.Now()}
	if ctx == nil {
		return report, vivid.ErrorIllegalArgument
	}
	if c.shard != nil {
		return report, vivid.ErrorIllegalArgument.WithMessage("retirement requires the whole local system")
	}
	if err := ctx.Err(); err != nil {
		return report, err
	}
	s := c.system
	s.statusLock.Lock()
	state := s.status
	s.statusLock.Unlock()
	if state == ready || state == starting {
		return report, vivid.ErrorActorSystemNotStarted
	}
	if state == stopping || state == stop {
		return report, vivid.ErrorActorSystemStopped
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	var result error
	inspect := func(selected *ClusterManagement, scope string, id *uint32) {
		group := RetirementGroup{Scope: scope, Shard: id}
		var observationError error
		if err := ctx.Err(); err != nil {
			observationError = err
		} else {
			end, _ := ctx.Deadline()
			budget := time.Until(end)
			request := selected.Observe(max(time.Nanosecond, budget))
			cancel := context.AfterFunc(ctx, func() { request.Close(ctx.Err()) })
			observation, err := request.Result()
			cancel()
			if err == nil && observation.Error != "" {
				err = errors.New(observation.Error)
			}
			observationError = err
			if err == nil {
				group.Known, group.Group, group.NodeID = true, observation.Group, observation.Status.NodeID
				group.Removed, group.ConfigurationVersion = observation.Status.Removed, observation.Status.ConfigurationVersion
				configuration := observation.Configuration
				if slices.Contains(configuration.Stable.Voters, group.NodeID) || slices.Contains(configuration.Stable.Learners, group.NodeID) {
					group.Blockers = append(group.Blockers, "local_replica_is_member")
				}
				if configuration.Pending != nil || observation.Status.Joint {
					group.Blockers = append(group.Blockers, "configuration_change_in_progress")
				}
				if observation.Status.Bootstrapping {
					group.Blockers = append(group.Blockers, "local_replica_is_bootstrapping")
				}
				if !group.Removed && len(group.Blockers) == 0 {
					group.Blockers = append(group.Blockers, "local_replica_retirement_unconfirmed")
				}
			}
		}
		if observationError != nil {
			group.Error = observationError.Error()
			group.Blockers = append(group.Blockers, "local_replica_observation_unknown")
			result = errors.Join(result, observationError)
		}
		for _, blocker := range group.Blockers {
			label := scope
			if id != nil {
				label = fmt.Sprintf("shard/%d", *id)
			}
			report.Blockers = append(report.Blockers, label+":"+blocker)
		}
		report.Groups = append(report.Groups, group)
	}
	options := s.options.ClusterOptions
	if options != nil && options.Coordination != nil {
		inspect(c, "control", nil)
	}
	directory, err := c.Shards()
	if err != nil {
		result = errors.Join(result, err)
		report.Blockers = append(report.Blockers, "shard_directory_unknown")
	}
	for _, descriptor := range directory {
		if descriptor.Local {
			selected, _ := c.Shard(descriptor.ID)
			id := descriptor.ID
			inspect(selected, "shard", &id)
		}
	}
	virtual := VirtualRetirement{Draining: true, Finished: true}
	for _, coordinator := range s.virtualCoordinators() {
		coordinator.mu.Lock()
		virtual.Running += coordinator.running
		virtual.Entries += len(coordinator.entries)
		virtual.Pending += coordinator.pending
		if coordinator.drain == nil {
			virtual.Draining, virtual.Finished = false, false
		} else {
			virtual.Finished = virtual.Finished && coordinator.drain.finished
			if coordinator.drain.err != nil && virtual.Error == "" {
				virtual.Error = coordinator.drain.err.Error()
			}
		}
		coordinator.mu.Unlock()
	}
	report.VirtualActors = virtual
	if !virtual.Draining {
		report.Blockers = append(report.Blockers, "virtual_hosting_not_drained")
	} else if !virtual.Finished || virtual.Running != 0 || virtual.Entries != 0 || virtual.Pending != 0 {
		report.Blockers = append(report.Blockers, "virtual_hosting_drain_incomplete")
	}
	if virtual.Error != "" {
		report.Blockers = append(report.Blockers, "virtual_hosting_drain_error")
	}
	if err := ctx.Err(); err != nil {
		result = errors.Join(result, err)
		report.Blockers = append(report.Blockers, "retirement_check_canceled")
	}
	report.ObservedAt = time.Now()
	report.ReadyToStop = result == nil && len(report.Blockers) == 0
	return report, result
}
