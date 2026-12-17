package clusteradmin

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/actor"
)

// MigrationPlan 查询已有替换协议的下一步，不提交请求或替代多数派授权。
// Observation 与 Target 来自同一本地安全完成点；已知 Leader 不表示当前多数派可用。
type MigrationPlan struct {
	Group                                                   string
	ObservedAt                                              time.Time
	OldID, TargetID, ConfigurationVersion, ExpectedRevision uint64
	NextAction                                              string
	Blockers                                                []string
	Observation                                             ShardObservation
	Target                                                  *NodePreparation
}

// PlanMigration 只读取本地副本，复用持久化替换意图显示准备、接纳、追平及退出进度。
// 超时默认五秒并覆盖全部查询；进程启动、PrepareNode、ReplaceMember 和 AddNode 仍由运维显式执行。
func (c *Client) PlanMigration(oldID, targetID uint64, timeout ...time.Duration) (MigrationPlan, error) {
	plan := MigrationPlan{OldID: oldID, TargetID: targetID, ObservedAt: time.Now(), NextAction: "unknown"}
	if oldID == 0 || targetID == 0 || oldID == targetID {
		return plan, vivid.ErrorIllegalArgument
	}
	budget := 5 * time.Second
	if len(timeout) > 0 {
		if timeout[0] <= 0 {
			return plan, vivid.ErrorIllegalArgument
		}
		budget = timeout[0]
	}
	observation, err := c.management.ObserveNode(targetID, budget).Result()
	if err != nil {
		plan.Blockers = []string{"local_replica_observation_unknown"}
		return plan, err
	}
	plan.Observation, plan.Group, plan.ObservedAt = observation, observation.Group, observation.ObservedAt
	plan.ConfigurationVersion = observation.Configuration.Stable.Version
	if observation.Error != "" {
		plan.Blockers = []string{"local_replica_unavailable"}
		return plan, errors.New(observation.Error)
	}
	configuration := observation.Configuration
	replacement := configuration.Replacement
	matching := replacement != nil && replacement.OldID == oldID && replacement.LearnerID == targetID
	if replacement != nil {
		plan.ExpectedRevision = replacement.Revision
		if !matching && replacement.Phase <= vivid.CoordinationReplacementChanging {
			plan.NextAction, plan.Blockers = "blocked", []string{"another_replacement_is_active"}
			return plan, nil
		}
	}
	if configuration.Pending != nil || observation.Status.Joint {
		plan.NextAction = "blocked"
		if matching && replacement.Phase == vivid.CoordinationReplacementChanging {
			plan.NextAction = "wait_joint"
		}
		plan.Blockers = []string{"configuration_change_in_progress"}
		return plan, nil
	}
	oldMember := slices.Contains(configuration.Stable.Voters, oldID) || slices.Contains(configuration.Stable.Learners, oldID)
	targetMember := slices.Contains(configuration.Stable.Voters, targetID) || slices.Contains(configuration.Stable.Learners, targetID)
	if matching && replacement.Phase == vivid.CoordinationReplacementCompleted && !oldMember && targetMember {
		plan.NextAction = "completed"
		return plan, nil
	}
	if !oldMember {
		plan.NextAction, plan.Blockers = "blocked", []string{"source_is_not_current_member"}
		return plan, nil
	}
	if slices.Contains(configuration.Stable.Voters, targetID) {
		plan.NextAction, plan.Blockers = "blocked", []string{"target_is_already_voter"}
		return plan, nil
	}
	if matching && (replacement.Phase == vivid.CoordinationReplacementStale || replacement.Phase == vivid.CoordinationReplacementCancelled) {
		plan.NextAction, plan.Blockers = "blocked", []string{"replacement_is_stale_or_cancelled"}
		return plan, nil
	}
	if observation.Preparation == nil {
		plan.Blockers = []string{"target_preparation_unknown"}
		if observation.PreparationError != "" {
			return plan, errors.New(observation.PreparationError)
		}
		return plan, nil
	}
	target := observation.Preparation
	plan.Target = target
	if target.Phase == NodeRemoved {
		plan.NextAction, plan.Blockers = "blocked", []string{"retired_target_identity_cannot_be_reused"}
	} else if target.Phase < NodeReserved {
		plan.NextAction = "prepare_target"
	} else if !matching {
		plan.NextAction = "declare_replacement"
	} else if !targetMember {
		plan.NextAction, plan.Blockers = "start_and_admit_target", []string{"target_not_admitted"}
	} else {
		plan.NextAction, plan.Blockers = "wait_catchup", []string{"replacement_waiting_for_replication"}
	}
	return plan, nil
}

type RetirementReport = actor.RetirementReport
type RetirementGroup = actor.RetirementGroup
type VirtualRetirement = actor.VirtualRetirement

// Retirement 检查整个本地系统的副本移除和虚拟托管排空情况，不开始排空或停止进程。
// ReadyToStop 仅指本次观察未见阻塞，不是后续配置不变或外部任务已结束的保证。
func (c *Client) Retirement(ctx context.Context) (RetirementReport, error) {
	return c.management.Retirement(ctx)
}
