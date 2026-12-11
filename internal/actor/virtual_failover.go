package actor

import (
	"container/list"
	"context"
	"sync"
	"time"

	"github.com/kercylan98/vivid/internal/clusterstore"
)

// virtualSessionObservations 只保存有界联系观察，淘汰会重新开始等待，不能提前封禁。
type virtualSessionObservations struct {
	mu      sync.Mutex
	limit   int
	entries map[[16]byte]*list.Element
	recent  list.List
}

type virtualSessionObservation struct {
	owner    clusterstore.VirtualOwner
	revision uint64
	since    time.Time
}

func (o *virtualSessionObservations) expired(session clusterstore.VirtualSession, now time.Time) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.entries == nil {
		o.entries = make(map[[16]byte]*list.Element)
	}
	if element := o.entries[session.Owner.InstanceID]; element != nil {
		previous := element.Value.(virtualSessionObservation)
		o.recent.MoveToFront(element)
		if previous.owner == session.Owner && previous.revision == session.Revision {
			return now.Sub(previous.since) >= session.FailureTimeout
		}
		element.Value = virtualSessionObservation{owner: session.Owner, revision: session.Revision, since: now}
		return false
	}
	o.entries[session.Owner.InstanceID] = o.recent.PushFront(virtualSessionObservation{owner: session.Owner, revision: session.Revision, since: now})
	if len(o.entries) > o.limit {
		last := o.recent.Back()
		delete(o.entries, last.Value.(virtualSessionObservation).owner.InstanceID)
		o.recent.Remove(last)
	}
	return false
}

type virtualRecoveryBackend interface {
	recoverOwnership(context.Context, clusterstore.VirtualOwnership) (bool, error)
}

// recoverOwnership 只在冷解析时观察会话；至少两次一致性读取跨过完整窗口后才提出封禁。
// 封禁比较续约版本，释放比较原归属代次，二者都成功后才按普通首次规则重新激活。
func (c *virtualOwnershipClient) recoverOwnership(ctx context.Context, ownership clusterstore.VirtualOwnership) (bool, error) {
	session, exists, err := c.readSession(ctx, ownership.Owner)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, clusterstore.ErrInvalidVirtualSession
	}
	if !session.Fenced {
		if !c.observations.expired(session, time.Now()) {
			return false, nil
		}
		session.Fenced = true
		if _, err = c.writeSession(ctx, session); err != nil {
			return false, err
		}
	}
	// 会话墓碑不可删除或恢复，旧所有者的迟到续约不能再次获得业务准入。
	if err := c.release(ctx, ownership); err != nil {
		return false, err
	}
	return true, nil
}
