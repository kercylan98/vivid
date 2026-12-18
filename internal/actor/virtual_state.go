package actor

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/pkg/observability"
)

// virtualState 绑定单个实例，不能从可能被下一次激活复用的登记中取归属。
type virtualState struct {
	mu        sync.Mutex
	client    *virtualOwnershipClient
	ownership clusterstore.VirtualOwnership
	revision  uint64
	timeout   time.Duration
	ctx       context.Context
	active    bool
	invalid   atomic.Bool
	observer  *observability.Observer
}

func (v *virtualCoordinator) restoreVirtualState(entry *virtualActivation, actor vivid.Actor) (_ *virtualState, resultErr error) {
	target, ok := actor.(vivid.StatefulVirtualActor)
	if !ok {
		return nil, nil
	}
	if v.gate == nil || entry.ownership == nil {
		return nil, vivid.ErrorIllegalArgument.WithMessage("virtual state requires cluster routing")
	}
	client, ok := v.gate.backend.(*virtualOwnershipClient)
	if !ok {
		return nil, vivid.ErrorVirtualRouteUnavailable
	}
	parentCtx := v.gate.ctx
	if v.system.observer.Enabled() {
		parentCtx = virtualObservationContext(parentCtx, entry.observation)
	}
	observationCtx, trace, started := beginStoreObservation(v.system.observer, parentCtx)
	if !started.IsZero() {
		defer func() {
			recordStoreObservation(v.system.observer, trace, started, observability.KindVirtual, observability.PhaseRestore, "virtual.state.restore", resultErr)
		}()
	}
	ownership := entry.ownership.value
	key, err := clusterstore.VirtualStateKey(ownership.Kind, ownership.Name)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(observationCtx, v.gate.timeout)
	defer cancel()
	result, err := client.control.call(ctx, clusterstore.RaftControlGet, clusterstore.Command{}, key)
	if err != nil {
		return nil, err
	}
	data, revision, err := clusterstore.ReadVirtualState(key, result.Record())
	if err != nil {
		return nil, err
	}
	state := &virtualState{client: client, ownership: ownership, revision: revision, ctx: v.gate.ctx, timeout: v.gate.timeout, observer: v.system.observer}
	if err = target.OnRestoreVirtualState(data, state.save); err != nil {
		return nil, err
	}
	return state, nil
}

// setActive 等待在途提交结束后再切换实例。监督重启可能沿用原归属代次。
func (s *virtualState) setActive(active bool) {
	if s != nil {
		s.mu.Lock()
		s.active = active && !s.invalid.Load()
		s.mu.Unlock()
	}
}

func (s *virtualState) save(data []byte) (resultErr error) {
	// Saver 可由异步任务调用且不携带 Context，不能把同时执行的另一条消息误当成父请求。
	// 每次保存创建独立链路；本次控制请求和完成结果仍共享该身份。
	operationCtx, trace, started := beginStoreObservation(s.observer, s.ctx)
	if !started.IsZero() {
		defer func() {
			recordStoreObservation(s.observer, trace, started, observability.KindVirtual, observability.PhaseStateSave, "virtual.state.save", resultErr)
		}()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active {
		return vivid.ErrorVirtualStateConflict
	}
	if len(data) > s.client.control.initial.Storage.Effective().ActorStateBytes {
		return vivid.ErrorVirtualStateCapacity
	}
	command, err := clusterstore.VirtualStateCommand(s.ownership, s.revision, data)
	if err != nil {
		return vivid.ErrorIllegalArgument.With(err)
	}
	ctx, cancel := context.WithTimeout(operationCtx, s.timeout)
	defer cancel()
	result, err := s.client.control.call(ctx, clusterstore.RaftControlExecute, command, "")
	if err != nil {
		return s.failed(err)
	}
	execution := result.Execution()
	if execution.Err != nil {
		return s.failed(execution.Err)
	}
	if execution.Result.Err != nil {
		return s.failed(execution.Result.Err)
	}
	if !execution.Result.Applied {
		s.active = false
		s.invalid.Store(true)
		return vivid.ErrorVirtualStateConflict
	}
	if execution.Term == 0 || execution.Index <= s.revision || execution.Index <= s.ownership.Generation || execution.Result.Revision != execution.Index {
		return s.failed(clusterstore.ErrRaftOutcomeUnknown)
	}
	s.revision = execution.Index
	return nil
}

func (s *virtualState) failed(err error) error {
	switch {
	case errors.Is(err, clusterstore.ErrRaftOutcomeUnknown):
		// 不能用未知的版本继续提交，也不能自动重放业务消息。
		s.active = false
		s.invalid.Store(true)
		return vivid.ErrorVirtualOutcomeUnknown.With(err)
	case errors.Is(err, clusterstore.ErrCapacity):
		return vivid.ErrorVirtualStateCapacity.With(err)
	default:
		return publicVirtualRouteError(0, err)
	}
}
