package actor

import (
	"context"
	"errors"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/pkg/log"
)

type virtualOwnershipBackend interface {
	claim(context.Context, virtualKey) (clusterstore.VirtualOwnership, error)
	validate(context.Context, clusterstore.VirtualOwnership) error
	release(context.Context, clusterstore.VirtualOwnership) error
}

// 仅本地已完成实例清理或尚未创建实例的登记可以重新核对并取得新代次。
type virtualOwnershipReclaimer interface {
	reclaim(context.Context, clusterstore.VirtualOwnership) (clusterstore.VirtualOwnership, error)
}

// virtualOwnershipClient 通过已登记成员联络共识入口，不将 Leader 线索当作归属授权。
type virtualOwnershipClient struct {
	coordinator  *virtualCoordinator // 会话封禁与轮换只影响所属分片。
	control      *raftControlClient
	session      *virtualSessionKeeper
	observations virtualSessionObservations
}

func newVirtualOwnershipClient(system *System, config clusterstore.RaftConfig, routes map[uint64]vivid.ActorRef, owner clusterstore.VirtualOwner) (*virtualOwnershipClient, error) {
	if _, err := clusterstore.ClaimVirtualOwnership("validate", "owner", owner, 0); err != nil {
		return nil, err
	}
	control, err := newRaftControlClient(system, config, routes)
	if err != nil {
		return nil, err
	}
	client := &virtualOwnershipClient{control: control}
	client.session = newVirtualSessionKeeper(client, owner)
	client.observations.limit = 4096
	return client, nil
}

func ownershipTimeout(ctx context.Context) time.Duration {
	deadline, ok := ctx.Deadline()
	if !ok {
		return 5 * time.Second
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return time.Nanosecond
	}
	return remaining
}

func (c *virtualOwnershipClient) claim(ctx context.Context, key virtualKey) (clusterstore.VirtualOwnership, error) {
	if err := c.session.ensure(ctx); err != nil {
		return clusterstore.VirtualOwnership{}, err
	}
	owner := c.currentOwner()
	witness := clusterstore.VirtualOwnership{Kind: key.kind, Name: key.name, Owner: owner}
	change, err := clusterstore.ClaimVirtualOwnership(key.kind, key.name, owner, 0)
	if err != nil {
		return clusterstore.VirtualOwnership{}, err
	}
	result, err := c.control.call(ctx, clusterstore.RaftControlExecute, change.Request(0).Command, "")
	if err != nil {
		if errors.Is(err, clusterstore.ErrRaftOutcomeUnknown) {
			return witness, err
		}
		return clusterstore.VirtualOwnership{}, err
	}
	ownership, err := change.Result(result.Execution())
	if errors.Is(err, clusterstore.ErrRaftOutcomeUnknown) {
		return witness, err
	}
	return ownership, err
}

func (c *virtualOwnershipClient) reclaim(ctx context.Context, witness clusterstore.VirtualOwnership) (clusterstore.VirtualOwnership, error) {
	key := virtualKey{witness.Kind, witness.Name}
	current, exists, err := c.lookup(ctx, key)
	if err != nil {
		return witness, err
	}
	if exists {
		if current.Owner != witness.Owner || witness.Generation != 0 && current != witness {
			return clusterstore.VirtualOwnership{}, clusterstore.ErrVirtualOwnershipConflict
		}
		// 旧实例已在本地完成清理；只释放本次读到的旧代次，不能沿用它创建新实例。
		if err := c.release(ctx, current); err != nil {
			return witness, err
		}
	}
	ownership, err := c.claim(ctx, key)
	if err != nil && ownership.Owner.InstanceID == [16]byte{} {
		// 不存在的读取与新领取之间，上一条未知领取仍可能提交；保留清理证据继续核对。
		return witness, err
	}
	return ownership, err
}

func (c *virtualOwnershipClient) validate(ctx context.Context, ownership clusterstore.VirtualOwnership) error {
	guard, err := clusterstore.VirtualOwnershipValidation(ownership)
	if err != nil {
		return err
	}
	return c.validateCommand(ctx, ownership, guard)
}

// validateCommand 的条件可复用，但每次调用仍独立经过多数派读取及会话复核。
func (c *virtualOwnershipClient) validateCommand(ctx context.Context, ownership clusterstore.VirtualOwnership, guard clusterstore.Command) error {
	result, err := c.control.call(ctx, clusterstore.RaftControlValidate, guard, "")
	if err != nil {
		return err
	}
	record := result.Record()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := record.Err; err != nil {
		return err
	}
	if record.Term == 0 || record.Index == 0 || len(record.Value) != 0 || record.Revision > record.Index ||
		record.Exists && record.Revision != ownership.Generation || !record.Exists && record.Revision != 0 {
		return clusterstore.ErrInvalidRaftControl
	}
	if !record.Exists {
		return clusterstore.ErrVirtualOwnershipConflict
	}
	return nil
}

func (c *virtualOwnershipClient) release(ctx context.Context, ownership clusterstore.VirtualOwnership) error {
	change, err := ownership.Release()
	if err != nil {
		return err
	}
	result, err := c.control.call(ctx, clusterstore.RaftControlExecute, change.Request(0).Command, "")
	if err != nil {
		return err
	}
	_, err = change.Result(result.Execution())
	return err
}

type virtualOwnershipGate struct {
	backend   virtualOwnershipBackend
	timeout   time.Duration
	ctx       context.Context
	cancel    context.CancelFunc
	deadline  time.Time // 停止时所有释放任务共用此预算，不逐任务延长
	done      chan struct{}
	finished  bool
	group     [32]byte
	owner     clusterstore.VirtualOwner
	executing chan struct{} // 执行前复核单独限流，不占用激活与最终归属释放的名额
}

type virtualOwnershipState struct {
	move       *virtualMove
	value      clusterstore.VirtualOwnership
	deadline   time.Time
	retiring   bool
	recovering bool // 仅保留清理证据，不能用 value 授权业务；后续新请求先读后重新取得代次
	after      func()
	deliveries []virtualRouteDelivery
	checking   bool
}

// configureOwnership 只在系统启动前安装准入策略，启动后不替换后端或共识组。
func (v *virtualCoordinator) configureOwnership(backend virtualOwnershipBackend, timeout time.Duration) error {
	var group [32]byte
	var owner clusterstore.VirtualOwner
	if routing, ok := backend.(virtualRoutingIdentity); ok {
		group, owner = routing.routingIdentity()
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.system.statusLock.Lock()
	defer v.system.statusLock.Unlock()
	if backend == nil || timeout < 0 || v.options.ActivationConcurrency <= 0 || v.system.status != ready || v.gate != nil {
		return vivid.ErrorIllegalArgument
	}
	if timeout == 0 {
		timeout = 5 * time.Second
	}
	if client, ok := backend.(*virtualOwnershipClient); ok {
		client.coordinator = v
		client.session.timeout = timeout
	}
	ctx, cancel := context.WithCancel(context.Background())
	v.gate = &virtualOwnershipGate{backend: backend, timeout: timeout, ctx: ctx, cancel: cancel, done: make(chan struct{}), group: group, owner: owner,
		executing: make(chan struct{}, v.options.ActivationConcurrency)}
	return nil
}

func (v *virtualCoordinator) claimOwnership(entry *virtualActivation) error {
	ctx, cancel := context.WithTimeout(v.gate.ctx, v.gate.timeout)
	defer cancel()
	v.mu.Lock()
	previous := entry.ownership
	v.mu.Unlock()
	var ownership clusterstore.VirtualOwnership
	var err error
	if previous != nil && previous.recovering {
		ownership, err = v.gate.backend.(virtualOwnershipReclaimer).reclaim(ctx, previous.value)
	} else {
		ownership, err = v.gate.backend.claim(ctx, entry.key)
	}
	if err != nil {
		v.mu.Lock()
		if errors.Is(err, clusterstore.ErrVirtualOwnershipConflict) && ownership.Owner.InstanceID == [16]byte{} {
			entry.ownership = nil
		} else if _, ok := v.gate.backend.(virtualOwnershipReclaimer); ok && (errors.Is(err, clusterstore.ErrRaftOutcomeUnknown) || previous != nil && previous.recovering) && ownership.Owner.InstanceID != [16]byte{} {
			entry.ownership = &virtualOwnershipState{value: ownership, recovering: true}
		}
		v.mu.Unlock()
		return err
	}
	v.mu.Lock()
	entry.ownership = &virtualOwnershipState{value: ownership}
	closed := v.closed
	v.mu.Unlock()
	if closed {
		return vivid.ErrorActorSystemStopped
	}
	return v.gate.backend.validate(ctx, ownership)
}

// 恢复和普通创建共用并发名额；retiring 同时阻止后续请求重复登记恢复任务。
func (v *virtualCoordinator) retryOwnershipLocked(entry *virtualActivation) {
	state := entry.ownership
	if state != nil && state.recovering && !state.retiring && !entry.creating {
		state.retiring = true
		v.waiting = append(v.waiting, entry)
	}
}

func (v *virtualCoordinator) validateOwnership(entry *virtualActivation) error {
	ctx, cancel := context.WithTimeout(v.gate.ctx, v.gate.timeout)
	defer cancel()
	return v.gate.backend.validate(ctx, entry.ownership.value)
}

// retireLocked 仅登记；释放与激活共用有界并发，绝不在协调器锁内等待 Raft。
func (v *virtualCoordinator) retireLocked(entry *virtualActivation) {
	state := entry.ownership
	if state.retiring {
		return
	}
	state.retiring = true
	state.deadline = time.Now().Add(v.gate.timeout)
	if v.closed && v.gate.deadline.Before(state.deadline) {
		state.deadline = v.gate.deadline
	}
	entry.mailbox = nil
	v.retiring = append(v.retiring, entry)
}

func (v *virtualCoordinator) releaseOwnership(entry *virtualActivation) {
	state := entry.ownership
	ctx, cancel := context.WithDeadline(context.Background(), state.deadline)
	err := v.gate.backend.release(ctx, state.value)
	cancel()
	v.mu.Lock()
	v.failDrainLocked(err)
	if state.move != nil {
		state.move.done <- err == nil && !v.closed && v.drain == nil
	}
	entry.ownership = nil
	after := state.after
	state.after = nil
	var queued []virtualDelivery
	if err == nil && len(entry.queue) > 0 && !v.closed {
		v.waiting = append(v.waiting, entry)
	} else {
		_, recoverable := v.gate.backend.(virtualOwnershipReclaimer)
		if err != nil && !errors.Is(err, clusterstore.ErrVirtualOwnershipConflict) && recoverable && !v.closed && v.drain == nil {
			state.recovering, state.retiring = true, false
			state.move = nil
			entry.ownership = state
		} else if v.entries[entry.key] == entry {
			delete(v.entries, entry.key)
		}
		queued, entry.queue = entry.queue, nil
		v.pending -= len(queued)
	}
	v.mu.Unlock()
	if after != nil {
		after()
	}
	if err != nil {
		v.system.Logger().Error("virtual actor ownership release failed", log.String("kind", entry.key.kind), log.String("name", entry.key.name), log.Any("error", err))
	}
	for _, delivery := range queued {
		v.fail(delivery, err)
	}
	v.mu.Lock()
	v.running--
	v.startLocked()
	v.finishOwnershipLocked()
	v.finishDrainLocked()
	v.mu.Unlock()
}

func (v *virtualCoordinator) finishOwnershipLocked() {
	if v.gate != nil && v.closed && !v.gate.finished && v.running == 0 && len(v.entries) == 0 {
		v.gate.finished = true
		close(v.gate.done)
	}
}
