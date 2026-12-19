package actor

import (
	"context"
	"fmt"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/future"
	"github.com/kercylan98/vivid/internal/utils"
)

func (s *System) lookupVirtualActorOwnership(kind, name string, timeout ...time.Duration) vivid.Future[vivid.VirtualActorOwnership] {
	return virtualOwnershipOperationFor(s, s.virtualCoordinatorFor(kind, name), timeout, func(ctx context.Context, c *virtualOwnershipClient) (vivid.VirtualActorOwnership, error) {
		value, exists, err := c.lookup(ctx, virtualKey{kind, name})
		if err != nil {
			return vivid.VirtualActorOwnership{}, err
		}
		result := vivid.VirtualActorOwnership{VirtualActorActivation: vivid.VirtualActorActivation{
			Kind: kind, Name: name, ClusterName: s.options.ClusterOptions.Name, Group: c.control.group}, Exists: exists}
		if exists {
			result.Generation, result.OwnerAddress, result.OwnerInstanceID = value.Generation, value.Owner.Address, value.Owner.InstanceID
		}
		return result, nil
	}, func() error {
		_, err := clusterstore.VirtualOwnershipKey(kind, name)
		return err
	})
}

func (s *System) revokeVirtualActorOwnership(expected vivid.VirtualActorOwnership, timeout ...time.Duration) vivid.Future[bool] {
	value := clusterstore.VirtualOwnership{Kind: expected.Kind, Name: expected.Name, Generation: expected.Generation,
		Owner: clusterstore.VirtualOwner{Address: expected.OwnerAddress, InstanceID: expected.OwnerInstanceID}}
	return virtualOwnershipOperationFor(s, s.virtualCoordinatorFor(expected.Kind, expected.Name), timeout, func(ctx context.Context, c *virtualOwnershipClient) (bool, error) {
		if expected.Group != c.control.group {
			return false, vivid.ErrorIllegalArgument
		}
		// 先复核完整快照，CAS 再保护读取与撤销之间的归属变更；不追随新代次删除。
		current, exists, err := c.lookup(ctx, virtualKey{value.Kind, value.Name})
		if err != nil {
			return false, err
		}
		if !exists || current != value {
			return false, clusterstore.ErrVirtualOwnershipConflict
		}
		if err := c.release(ctx, value); err != nil {
			return false, err
		}
		return true, nil
	}, func() error {
		address, ok := utils.NormalizeRemoteAddress(expected.OwnerAddress)
		if !expected.Exists || expected.ClusterName != s.options.ClusterOptions.Name || !ok || address != expected.OwnerAddress {
			return vivid.ErrorIllegalArgument
		}
		_, err := value.Release()
		return err
	})
}

// virtualOwnershipOperation 与逻辑投递共用执行名额和停止登记，不增加管理操作等待队列。
// Future 的 Close、单次总预算与系统取消都结束在途等待；写入发出后仍可能提交。
func virtualOwnershipOperation[T any](s *System, timeout []time.Duration, run func(context.Context, *virtualOwnershipClient) (T, error), validate func() error) vivid.Future[T] {
	return virtualOwnershipOperationFor(s, s.virtualCoordinator, timeout, run, validate)
}

func virtualOwnershipOperationFor[T any](s *System, v *virtualCoordinator, timeout []time.Duration, run func(context.Context, *virtualOwnershipClient) (T, error), validate func() error) vivid.Future[T] {
	began := time.Now()
	v.mu.Lock()
	s.statusLock.Lock()
	state := s.status
	s.statusLock.Unlock()
	var err error
	switch {
	case state == ready || state == starting:
		err = vivid.ErrorActorSystemNotStarted
	case state != start || v.closed:
		err = vivid.ErrorActorSystemStopped
	case v.cluster == nil:
		err = vivid.ErrorVirtualRouteUnavailable.WithMessage("cluster virtual routing is not enabled")
	}
	if err != nil {
		v.mu.Unlock()
		return future.NewFutureFail[T](err)
	}
	if err = validate(); err != nil {
		v.mu.Unlock()
		return future.NewFutureFail[T](vivid.ErrorIllegalArgument.With(err))
	}
	c := v.cluster
	budget := s.options.ClusterOptions.VirtualActorRouting.Timeout
	if len(timeout) > 0 && timeout[0] > 0 {
		budget = timeout[0]
	}
	deadline := began.Add(budget)
	select {
	case c.router.slots <- struct{}{}:
		c.workers.Add(1)
	default:
		v.mu.Unlock()
		return future.NewFutureFail[T](vivid.ErrorVirtualRouteOverloaded)
	}
	v.mu.Unlock()
	result := future.NewFuture[T](s, 0, nil)
	go func() {
		defer c.workers.Done()
		defer func() { <-c.router.slots }()
		defer func() {
			if fault := recover(); fault != nil {
				result.Close(vivid.ErrorVirtualOutcomeUnknown.With(fmt.Errorf("virtual ownership operation panic: %v", fault)))
			}
		}()
		ctx, cancel := context.WithDeadline(c.ctx, deadline)
		defer cancel()
		stop := context.AfterFunc(virtualRequestContext{Context: context.Background(), done: result.Done()}, cancel)
		defer stop()
		var value T
		operationErr := ctx.Err()
		if operationErr == nil {
			value, operationErr = run(ctx, c.client)
		}
		if operationErr != nil {
			operationErr = publicVirtualRouteError(0, operationErr)
			if c.ctx.Err() != nil {
				operationErr = vivid.ErrorActorSystemStopped.With(operationErr)
			}
			result.Close(operationErr)
			return
		}
		result.EnqueueMessage(value)
	}()
	return result
}
