package actor

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/mailbox"
)

type virtualMove struct {
	ctx  context.Context
	done chan bool
}

func (v *virtualCoordinator) startRebalanceLocked(entry *virtualActivation) {
	c := v.cluster
	if c == nil || c.balancing || v.closed || v.drain != nil || c.router.placements[entry.key.kind] != "" {
		return
	}
	interval := v.system.options.ClusterOptions.VirtualActorRouting.RebalanceInterval
	if interval <= 0 {
		return
	}
	c.balancing = true
	c.workers.Add(1)
	go v.rebalance(interval)
}

// 每个托管节点只启动一个巡检任务。连续两轮确认同一实例才迁出，单轮最多迁出一个。
func (v *virtualCoordinator) rebalance(interval time.Duration) {
	c := v.cluster
	defer c.workers.Done()
	timer := time.NewTimer(interval)
	defer timer.Stop()
	var previous map[*virtualMailbox]clusterstore.VirtualOwner
	var pending *virtualKey // 每节点至多一个未完成交接，不随 Actor 数量增长
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-timer.C:
		}
		v.mu.Lock()
		if v.closed || v.drain != nil || len(v.entries) == 0 && pending == nil {
			c.balancing = false
			v.mu.Unlock()
			return
		}
		if pending != nil {
			v.mu.Unlock()
			ctx, cancel := context.WithTimeout(c.ctx, v.gate.timeout)
			_, _, err := c.router.resolveFresh(ctx, *pending)
			cancel()
			if err == nil {
				pending = nil
			}
			timer.Reset(interval)
			continue
		}
		// 先复查上一轮的候选，再从本地登记中随机抽取有限数量，避免扫描阻塞准入。
		var batch []*virtualMailbox
		for m := range previous {
			if !m.closing && m.entry.mailbox == m {
				batch = append(batch, m)
			}
		}
		inspected := 0
		for _, e := range v.entries {
			if len(batch) >= 16 || inspected >= 64 {
				break
			}
			inspected++
			m := e.mailbox
			if m != nil && !e.creating && !m.closing && c.router.placements[e.key.kind] == "" {
				if _, seen := previous[m]; !seen {
					batch = append(batch, m)
				}
			}
		}
		v.mu.Unlock()
		ctx, cancel := context.WithTimeout(c.ctx, v.gate.timeout)
		current := make(map[*virtualMailbox]clusterstore.VirtualOwner)
		for _, m := range batch {
			if ctx.Err() != nil {
				break
			}
			target, err := c.client.selectOwner(ctx, m.entry.key)
			if err != nil || target.Address == c.client.currentOwner().Address {
				continue
			}
			if previous[m] != target {
				current[m] = target
				continue
			}
			if v.move(ctx, m, target) {
				key := m.entry.key
				pending = &key
				break
			}
		}
		cancel()
		previous = current
		timer.Reset(interval)
	}
}

func (v *virtualCoordinator) move(ctx context.Context, m *virtualMailbox, target clusterstore.VirtualOwner) bool {
	v.mu.Lock()
	state := m.entry.ownership
	eligible := !v.closed && v.drain == nil && !m.closing && m.executionAvailableLocked(state)
	v.mu.Unlock()
	if !eligible || v.gate.backend.validate(ctx, state.value) != nil {
		return false
	}
	check := &virtualMove{ctx: ctx, done: make(chan bool, 1)}
	v.mu.Lock()
	if m.closing || !m.executionAvailableLocked(state) || m.pending > 0 || state.checking {
		v.mu.Unlock()
		return false
	}
	m.Mailbox.Enqueue(mailbox.NewEnvelop(true, m.ctx.ref, m.ctx.ref, check))
	v.mu.Unlock()
	select {
	case <-ctx.Done():
		return true
	case released := <-check.done:
		if released {
			// 仅在旧实例完成收尾、释放已确认后尝试唤醒一次。并发新请求仍通过归属 CAS 竞争。
			_, _ = v.cluster.client.activate(ctx, m.entry.key, target, 0)
		}
		return released
	}
}

// 暂存区只允许邮箱消费者访问。已准入业务、复核中请求或暂存消息尚未清空时推迟迁移。
func (m *virtualMailbox) prepareMove(check *virtualMove) {
	v := m.coordinator
	v.mu.Lock()
	defer v.mu.Unlock()
	state := m.entry.ownership
	if check.ctx.Err() != nil || v.closed || v.drain != nil || m.closing || !m.executionAvailableLocked(state) || state.checking || m.pending != 0 || m.ctx.StashCount() != 0 || atomic.LoadInt32(&m.ctx.state) != running {
		check.done <- false
		return
	}
	state.move = check
	m.drainLocked()
}
