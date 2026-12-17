package actor

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
)

type virtualSessionResult struct {
	err     error
	changed chan struct{}
}

func (v *virtualCoordinator) ownerSessionFenced() bool {
	client, ok := v.gate.backend.(*virtualOwnershipClient)
	return ok && client.session.fenced.Load()
}

// virtualSessionKeeper 每个托管系统只启动一个续约任务，不随 Actor 数量增加。
// 续约未知后先一致性读取；封禁是持久状态，原启动身份不能重新创建会话。
type virtualSessionKeeper struct {
	client                            *virtualOwnershipClient
	interval, failureTimeout, timeout time.Duration
	once                              sync.Once
	ready                             chan struct{}
	done                              chan struct{}
	wake                              chan struct{}
	result                            atomic.Pointer[virtualSessionResult]
	fenced                            atomic.Bool
	started                           atomic.Bool
	owner                             atomic.Pointer[clusterstore.VirtualOwner]
}

func newVirtualSessionKeeper(client *virtualOwnershipClient, owner clusterstore.VirtualOwner) *virtualSessionKeeper {
	keeper := &virtualSessionKeeper{client: client, interval: time.Second, failureTimeout: 10 * time.Second, timeout: 5 * time.Second,
		ready: make(chan struct{}), done: make(chan struct{}), wake: make(chan struct{}, 1)}
	keeper.owner.Store(&owner)
	return keeper
}

func (c *virtualOwnershipClient) currentOwner() clusterstore.VirtualOwner {
	return *c.session.owner.Load()
}

func (s *virtualSessionKeeper) ensure(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.client.control.system.options.Context.Err() != nil {
		return vivid.ErrorActorSystemStopped
	}
	s.once.Do(func() { s.started.Store(true); go s.run() })
	select {
	case <-s.ready:
		previous := s.result.Load()
		if previous.err == nil || s.fenced.Load() {
			return previous.err
		}
		// 新调用可唤醒一次恢复检查，不必等待周期；未知写入仍先重读会话。
		select {
		case s.wake <- struct{}{}:
		default:
		}
		select {
		case <-previous.changed:
			return s.result.Load().err
		case <-ctx.Done():
			return errors.Join(clusterstore.ErrRaftOutcomeUnknown, ctx.Err())
		case <-s.done:
			return vivid.ErrorActorSystemStopped
		}
	case <-ctx.Done():
		// 会话可能已经写入，但当前调用尚未开始业务归属认领。
		return errors.Join(clusterstore.ErrRaftOutcomeUnknown, ctx.Err())
	case <-s.done:
		return vivid.ErrorActorSystemStopped
	}
}

func (s *virtualSessionKeeper) run() {
	defer close(s.done)
	ctx := s.client.control.system.options.Context
	var current clusterstore.VirtualSession
	var openedAt uint64
	first := true
	rotating := false
	for ctx.Err() == nil {
		if rotating {
			if !s.rotateOwner() {
				if !s.wait(ctx) {
					return
				}
				continue
			}
			rotating = false
			openedAt = 0
			current = clusterstore.VirtualSession{}
		}
		attempt, cancel := context.WithTimeout(ctx, s.timeout)
		var err error
		if current.Revision == 0 {
			var exists bool
			current, exists, err = s.client.readSession(attempt, s.client.currentOwner())
			if err == nil && !exists {
				// 首次写入丢失回执后仍沿用原读取位置，不能绕过已经推进的封禁边界。
				if openedAt == 0 {
					openedAt = current.OpenedAt
				}
				current.OpenedAt, current.FailureTimeout = openedAt, s.failureTimeout
			} else if err == nil {
				openedAt = current.OpenedAt
			}
		}
		if err == nil && current.Fenced {
			err = clusterstore.ErrVirtualOwnershipConflict
		}
		if err == nil {
			current, err = s.client.writeSession(attempt, current)
		}
		cancel()
		if err == nil {
			s.fenced.Store(false)
		}
		previous := s.result.Swap(&virtualSessionResult{err: err, changed: make(chan struct{})})
		if previous != nil {
			close(previous.changed)
		}
		if first {
			close(s.ready)
			first = false
		}
		if errors.Is(err, clusterstore.ErrVirtualOwnershipConflict) {
			// CAS 竞争也可能只是回执未知后的新版本，读取后才判定永久封禁。
			probe, cancel := context.WithTimeout(ctx, s.timeout)
			actual, exists, readErr := s.client.readSession(probe, s.client.currentOwner())
			cancel()
			if readErr == nil && (!exists || actual.Fenced) {
				s.fenced.Store(true)
				s.client.fenceLocalSession()
				rotating = true
			}
		}
		if err != nil {
			current = clusterstore.VirtualSession{}
		}
		if !s.wait(ctx) {
			return
		}
	}
}

func (s *virtualSessionKeeper) wait(ctx context.Context) bool {
	timer := time.NewTimer(s.interval)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-s.wake:
		return true
	case <-ctx.Done():
		return false
	}
}

// rotateOwner 先等待旧实例完整收尾和释放，才以新会话重新开放托管；原会话永不恢复。
func (s *virtualSessionKeeper) rotateOwner() bool {
	v := s.client.coordinator
	if v == nil {
		return false
	}
	v.mu.Lock()
	eligible := v.gate != nil && v.gate.backend == s.client && !v.closed && v.drain == nil && s.fenced.Load() && v.running == 0
	if eligible {
		for key, entry := range v.entries {
			state := entry.ownership
			// 永久封禁后旧会话不能再取得归属；已无实例或在途工作的恢复证据不应阻止轮换。
			if state != nil && state.recovering && !state.retiring && !state.checking && state.after == nil && len(state.deliveries) == 0 &&
				!entry.creating && entry.mailbox == nil && len(entry.queue) == 0 && len(entry.activating) == 0 {
				delete(v.entries, key)
			}
		}
		eligible = len(v.entries) == 0
	}
	v.mu.Unlock()
	if !eligible {
		return false
	}
	owner, err := clusterstore.NewVirtualOwner(s.client.currentOwner().Address)
	if err != nil {
		return false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed || v.drain != nil || !s.fenced.Load() || v.running != 0 || len(v.entries) != 0 {
		return false
	}
	s.owner.Store(&owner)
	v.gate.owner = owner
	return true
}

func (c *virtualOwnershipClient) readSession(ctx context.Context, owner clusterstore.VirtualOwner) (clusterstore.VirtualSession, bool, error) {
	r, err := c.control.call(ctx, clusterstore.RaftControlGet, clusterstore.Command{}, clusterstore.VirtualSessionKey(owner.InstanceID))
	if err != nil {
		return clusterstore.VirtualSession{}, false, err
	}
	return clusterstore.ReadVirtualSession(owner, r.Record())
}

func (c *virtualOwnershipClient) writeSession(ctx context.Context, session clusterstore.VirtualSession) (clusterstore.VirtualSession, error) {
	command, err := session.Command()
	if err != nil {
		return clusterstore.VirtualSession{}, err
	}
	r, err := c.control.call(ctx, clusterstore.RaftControlExecute, command, "")
	if err != nil {
		return clusterstore.VirtualSession{}, err
	}
	result := r.Execution()
	if result.Err != nil {
		return clusterstore.VirtualSession{}, result.Err
	}
	if result.Result.Err != nil {
		return clusterstore.VirtualSession{}, result.Result.Err
	}
	if !result.Result.Applied {
		return clusterstore.VirtualSession{}, clusterstore.ErrVirtualOwnershipConflict
	}
	if result.Index == 0 || result.Term == 0 || result.Result.Revision != result.Index || result.Index <= session.Revision {
		return clusterstore.VirtualSession{}, clusterstore.ErrInvalidVirtualSession
	}
	session.Revision = result.Index
	return session, nil
}

func (c *virtualOwnershipClient) fenceLocalSession() {
	v := c.coordinator
	if v == nil {
		return
	}
	var refs []vivid.ActorRef
	v.mu.Lock()
	if v.gate == nil || v.gate.backend != c {
		v.mu.Unlock()
		return
	}
	for _, entry := range v.entries {
		if m := entry.mailbox; m != nil && !m.released && !m.fenced {
			m.fenced, m.closing = true, true
			refs = append(refs, m.ctx.ref)
		}
	}
	v.mu.Unlock()
	for _, ref := range refs {
		v.system.Kill(ref, false, "virtual owner session fenced")
	}
}
