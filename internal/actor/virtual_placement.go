package actor

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/utils"
)

type virtualPlacementBackend interface {
	selectOwner(context.Context, virtualKey) (clusterstore.VirtualOwner, error)
}

// selectOwner 只在一致性查询确认无归属后使用；成员视图只提供联系地址，不授权接管。
// 不发布托管状态缓存，排空、重启与不支持 kind 都由每次只读发现确认。
func (c *virtualOwnershipClient) selectOwner(ctx context.Context, key virtualKey) (clusterstore.VirtualOwner, error) {
	if err := ctx.Err(); err != nil {
		return clusterstore.VirtualOwner{}, err
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	snapshot, err := c.control.system.routingSnapshot(ctx)
	if err != nil {
		return clusterstore.VirtualOwner{}, err
	}
	if err := ctx.Err(); err != nil {
		return clusterstore.VirtualOwner{}, err
	}
	preferred, err := c.preferredDataCenter(key)
	if err != nil {
		return clusterstore.VirtualOwner{}, err
	}
	return selectVirtualOwner(ctx, key, snapshot.Members(), preferred, c.discover)
}

func (c *virtualOwnershipClient) preferredDataCenter(key virtualKey) (preferred string, err error) {
	defer func() {
		if fault := recover(); fault != nil {
			err = vivid.ErrorIllegalArgument.With(fmt.Errorf("virtual placement callback panic: %v", fault))
		}
	}()
	if o := c.control.system.options.ClusterOptions; o != nil {
		if o.VirtualActors != nil {
			preferred = o.VirtualActors.PreferredDataCenters[key.kind]
			if choose := o.VirtualActors.PreferredDataCenter; choose != nil {
				if dc := choose(key.kind, key.name); dc != "" {
					if !utils.IsValidClusterLabel(dc) {
						return "", vivid.ErrorIllegalArgument.WithMessage("virtual placement requires a valid data center")
					}
					preferred = dc
				}
			}
		}
		// 显式业务策略优先，未指定时与所属分片的主地域保持一致。
		if preferred == "" && o.Sharding != nil && len(o.Sharding.Shards) != 0 {
			preferred = o.Sharding.Shards[logicalShard(len(o.Sharding.Shards), "actor", key.kind, key.name)].PrimaryDataCenter
		}
	}
	return preferred, nil
}

// selectVirtualOwner 串行发现，复用本次路由名额；不会按成员数创建并行任务。
// 只读探测失败可继续，选中后的激活由调用方单独执行，不能据未知激活换节点。
func selectVirtualOwner(ctx context.Context, key virtualKey, members []vivid.ClusterMember, preferred string, discover func(context.Context, string, string) (clusterstore.VirtualOwner, error)) (clusterstore.VirtualOwner, error) {
	candidates := virtualCandidates(key, members, preferred)
	if err := ctx.Err(); err != nil {
		return clusterstore.VirtualOwner{}, err
	}
	budget := 5 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		budget = time.Until(deadline)
	}
	var last error
	for i, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return clusterstore.VirtualOwner{}, err
		}
		// 单个无响应地址不能耗尽整个路由预算，所有探测仍受原总期限约束。
		remaining := budget
		if deadline, ok := ctx.Deadline(); ok {
			remaining = time.Until(deadline)
		}
		probe, cancel := context.WithTimeout(ctx, remaining/time.Duration(min(len(candidates)-i+1, 4)))
		owner, err := discover(probe, candidate.address, key.kind)
		if err == nil {
			err = probe.Err()
		}
		cancel()
		if err == nil {
			_, invalid := clusterstore.ClaimVirtualOwnership(key.kind, key.name, owner, 0)
			if owner.Address == candidate.address && invalid == nil {
				return owner, nil
			}
			err = clusterstore.ErrInvalidVirtualOwnership
		}
		last = err
	}
	if err := ctx.Err(); err != nil {
		return clusterstore.VirtualOwner{}, err
	}
	return clusterstore.VirtualOwner{}, errors.Join(errVirtualRouteNotFound, last)
}

type virtualCandidate struct {
	address string
	weight  uint64
}

// virtualCandidates 按逻辑身份和地址的固定散列降序排列；同一视图不依赖成员遍历顺序。
// 散列仅分散首次联系顺序，不作为身份编码、实时负载或归属资格。
func virtualCandidates(key virtualKey, members []vivid.ClusterMember, preferred string) []virtualCandidate {
	seen := make(map[string]bool, len(members))
	result := make([]virtualCandidate, 0, len(members))
	for _, member := range members {
		if member.Status != vivid.ClusterMemberStatusUp {
			continue
		}
		address, ok := utils.NormalizeRemoteAddress(member.Address)
		if !ok {
			continue
		}
		match := preferred != "" && preferred == member.DataCenter
		if old, exists := seen[address]; exists {
			// 同址旧实例可能仍在视图内，机房声明冲突时不提升该地址的优先级。
			seen[address] = old && match
			continue
		}
		seen[address] = match
		hash := fnv.New64a()
		_, _ = hash.Write([]byte(key.kind))
		_, _ = hash.Write([]byte{0})
		_, _ = hash.Write([]byte(key.name))
		_, _ = hash.Write([]byte{0})
		_, _ = hash.Write([]byte(address))
		result = append(result, virtualCandidate{address: address, weight: hash.Sum64()})
	}
	// 先按机房分区，避免排序时反复按地址查询成员表。
	split := 0
	if preferred != "" {
		for i := range result {
			if seen[result[i].address] {
				result[i], result[split] = result[split], result[i]
				split++
			}
		}
	}
	compare := func(a, b virtualCandidate) int {
		if a.weight > b.weight {
			return -1
		}
		if a.weight < b.weight {
			return 1
		}
		return strings.Compare(a.address, b.address)
	}
	slices.SortFunc(result[:split], compare)
	slices.SortFunc(result[split:], compare)
	return result
}
