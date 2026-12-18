package actor

import (
	"context"
	"errors"
	"path"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/mailbox"
	"github.com/kercylan98/vivid/internal/messages"
	"github.com/kercylan98/vivid/pkg/observability"
	"github.com/kercylan98/vivid/pkg/ves"
)

type virtualExecutionValidation struct {
	ownership clusterstore.VirtualOwnership
	command   clusterstore.Command
}

// validateExecution 只在邮箱消费者中更新不可变条件，归属或会话结论绝不跨消息复用。
func (m *virtualMailbox) validateExecution(ctx context.Context, state *virtualOwnershipState) error {
	backend := m.coordinator.gate.backend
	client, ok := backend.(*virtualOwnershipClient)
	if !ok {
		return backend.validate(ctx, state.value)
	}
	if m.validation == nil || m.validation.ownership != state.value {
		command, err := clusterstore.VirtualOwnershipValidation(state.value)
		if err != nil {
			return err
		}
		m.validation = &virtualExecutionValidation{ownership: state.value, command: command}
	}
	return client.validateCommand(ctx, state.value, m.validation.command)
}

// allowExecution 在邮箱消费时复核固定代次，物理引用、自投递和旧队列不能复用入队授权。
// 查询与业务回调并非原子操作；收尾和已运行回调的外部写入仍须由业务存储校验代次。
func (m *virtualMailbox) allowExecution(envelope vivid.Envelop) (allowed bool) {
	switch envelope.Message().(type) {
	case *vivid.OnKill, *vivid.OnKilled, *phaseKill, *supervisionContext,
		*messages.NoneArgsCommandMessage, *messages.PingMessage, *messages.WatchMessage, *messages.UnwatchMessage:
		// 保留框架控制和终止链，失去多数派时也必须能够收尾。
		return true
	}
	if m.ctx.observation != nil {
		started := time.Now()
		m.ctx.observationStage("ownership")
		defer func() {
			outcome, reason := observability.OutcomeOK, observability.ReasonNone
			if !allowed {
				outcome, reason = observability.OutcomeRejected, observability.ReasonOwnership
				m.ctx.MarkObservation(outcome, reason)
			}
			m.ctx.observeStage(observability.KindVirtual, observability.PhaseOwnership, outcome, reason, time.Since(started))
			m.ctx.observationStage("handling")
		}()
	}
	_, launch := envelope.Message().(*vivid.OnLaunch)
	_, restart := envelope.Message().(*RestartMessage)
	if !launch && !restart && atomic.LoadInt32(&m.ctx.state) != running {
		// 普通消息交给 Context 丢弃，多阶段等待中的用户回调仍属于收尾。
		// 系统标记的任意业务消息不能借 killing 状态绕过复核。
		if !envelope.System() || atomic.LoadInt32(&m.ctx.state) == killed || (m.ctx.phaseKill != nil && !m.ctx.phaseKill.completed) {
			return true
		}
	}
	v := m.coordinator
	v.mu.Lock()
	state := m.entry.ownership
	valid := m.executionAvailableLocked(state)
	v.mu.Unlock()
	err := error(clusterstore.ErrVirtualOwnershipConflict)
	if valid {
		gate := v.gate
		ctx, cancel := context.WithTimeout(gate.ctx, gate.timeout)
		// 沿用邮箱消费者等待，不为每条消息创建后台任务；等待名额计入同一预算。
		select {
		case gate.executing <- struct{}{}:
			if err = ctx.Err(); err == nil {
				err = m.validateExecution(ctx, state)
				if err == nil {
					err = ctx.Err()
				}
			}
			<-gate.executing
		case <-ctx.Done():
			err = ctx.Err()
		}
		cancel()
	}
	v.mu.Lock()
	if !m.executionAvailableLocked(state) {
		err = clusterstore.ErrVirtualOwnershipConflict
	}
	stop := false
	if errors.Is(err, clusterstore.ErrVirtualOwnershipConflict) || (launch && err != nil) {
		// 启动未获确认时不能跳过 OnLaunch 后继续业务；普通临时查询失败不撤销归属。
		stop = !m.fenced && !m.released
		m.fenced, m.closing = true, true
	}
	v.mu.Unlock()
	if err == nil {
		return true
	}
	if stop {
		v.system.Kill(m.ctx.ref, false, "virtual actor execution ownership unavailable")
	}
	// 发送方沿用原信封；Ask 得到公共错误，Tell 的失败同时保留原始死信。
	failure := publicVirtualRouteError(0, err)
	if envelope.Sender() != nil && strings.HasPrefix(path.Base(envelope.Sender().GetPath()), agentFutureMarker) {
		v.system.ResolveMailbox(envelope.Sender()).Enqueue(mailbox.NewEnvelop(false, m.ctx.ref, envelope.Sender(), failure))
	}
	v.system.TellSelf(ves.DeathLetterEvent{Envelope: envelope, Time: time.Now()})
	return false
}

func (m *virtualMailbox) executionAvailableLocked(state *virtualOwnershipState) bool {
	v := m.coordinator
	return !m.fenced && !m.released && state != nil && !state.retiring &&
		v.entries[m.entry.key] == m.entry && m.entry.mailbox == m && m.entry.ownership == state && state.value.Generation == m.generation
}
