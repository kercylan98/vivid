package actor

import (
	"reflect"
	"sync/atomic"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/mailbox"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/kercylan98/vivid/pkg/ves"
)

func newKilledHandler(ctx *Context, message *vivid.OnKilled, behavior vivid.Behavior) *killedHandler {
	return &killedHandler{
		ctx:            ctx,
		message:        message,
		behavior:       behavior,
		shouldContinue: false,
	}
}

type killedHandler struct {
	ctx               *Context
	message           *vivid.OnKilled
	behavior          vivid.Behavior
	selfKilledMessage *vivid.OnKilled
	restarting        bool
	shouldContinue    bool
}

// handleChildDeath 处理子 Actor 死亡
func (h *killedHandler) handleChildDeath() {
	if !h.message.Ref.Equals(h.ctx.ref) {
		if h.ctx.parent == nil {
			h.ctx.system.rootChildrenLock.Lock()
			// 旧实例释放系统索引后，同路径可能已创建新实例。
			// 本地子级通知持有原始引用，不能用地址与路径相等代替实例身份。
			if h.ctx.children[h.message.Ref.GetPath()] != h.message.Ref {
				h.ctx.system.rootChildrenLock.Unlock()
				return
			}
			delete(h.ctx.children, h.message.Ref.GetPath())
			h.ctx.system.rootChildrenLock.Unlock()
		} else {
			if child, exists := h.ctx.children[h.message.Ref.GetPath()]; exists && child != h.message.Ref {
				return
			}
			delete(h.ctx.children, h.message.Ref.GetPath())
		}
		h.ctx.executeBehaviorWithRecovery(h.behavior)
		// h.ctx.Logger().Debug("child death", log.Int("children_count", len(h.ctx.children)), log.String("ref", h.ctx.ref.GetPath()), log.String("child", h.message.Ref.GetPath()))
	}
}

// checkAndMarkKilled 检查并标记为 killed
func (h *killedHandler) checkAndMarkKilled() {
	// 多阶段终止尚未完成时，不标记为 killed，等待 phaseKill 消息触发最终死亡流程
	if h.ctx.phaseKill != nil && !h.ctx.phaseKill.completed {
		h.shouldContinue = false
		return
	}
	// 如果还有子 Actor，则不处理自身死亡
	if h.ctx.hasChildren() || !atomic.CompareAndSwapInt32(&h.ctx.state, killing, killed) {
		h.shouldContinue = false
		return
	}
	h.shouldContinue = true
}

// prepareSelfKilledMessage 准备自身死亡消息
func (h *killedHandler) prepareSelfKilledMessage() {
	if !h.shouldContinue {
		return
	}
	h.selfKilledMessage = &vivid.OnKilled{Ref: h.ctx.ref}
	h.ctx.envelop = mailbox.NewEnvelop(true, h.ctx.Sender(), h.ctx.ref, h.selfKilledMessage)
	h.restarting = h.ctx.restarting != nil
}

// executeBehavior 执行 behavior
func (h *killedHandler) executeBehavior() {
	if !h.shouldContinue {
		return
	}

	if h.restarting {
		// 失败意味着资源可能无法正确释放，但不应阻止新实例的创建。
		// 可能存在资源泄漏，应当记录警告
		logger := h.ctx.Logger()
		if !h.ctx.restarting.recoverExec(logger, "on killed", false, func() error {
			h.behavior(h.ctx)
			return nil
		}) {
			logger.Warn("restart killed failed; resources may not have been properly released",
				log.String("path", h.ctx.ref.GetPath()),
				log.String("reason", h.ctx.restarting.Reason),
				log.Any("fault", h.ctx.restarting.Fault),
				log.String("stack", string(h.ctx.restarting.Stack)))
		}
	} else {
		h.ctx.executeBehaviorWithRecovery(h.behavior)
	}
}

// cleanupRequests 在自身收尾结束后关闭请求登记，重启时同样清理旧实例的请求。
func (h *killedHandler) cleanupRequests() {
	if h.shouldContinue {
		h.ctx.system.closeContextRequests(h.ctx)
	}
}

// cleanupIfNotRestarting 如果不是重启状态，进行清理
func (h *killedHandler) cleanupIfNotRestarting() {
	if !h.shouldContinue || h.restarting {
		return
	}

	h.ctx.closeEventStream()
	if receiving, ok := h.ctx.mailbox.(interface{ CloseReceive() }); ok {
		receiving.CloseReceive()
	}
	h.ctx.system.removeActorContext(h.ctx)

	// 通知所有监听者
	for _, watcher := range h.ctx.watchers {
		h.ctx.tell(true, watcher, h.selfKilledMessage)
	}

	virtual, virtualActor := h.ctx.mailbox.(*virtualMailbox)
	// 虚拟实例先完成激活登记释放，再允许父级把该子级视为收尾完成。
	if h.ctx.parent != nil && !virtualActor {
		h.ctx.tell(true, h.ctx.parent, h.selfKilledMessage)
	}

	// 通知事件流
	h.ctx.EventStream().Publish(h.ctx, ves.ActorKilledEvent{
		ActorRef: h.ctx.ref,
		Type:     reflect.TypeOf(h.ctx.actor),
		Duration: time.Since(h.ctx.launchTime),
	})
	if virtualActor {
		system, parent, ref, message := h.ctx.system, h.ctx.parent, h.ctx.ref, h.selfKilledMessage
		virtual.releaseThen(func() {
			if parent != nil {
				system.ResolveMailbox(parent).Enqueue(mailbox.NewEnvelop(true, ref, parent, message))
			}
		})
	}
	if h.ctx.parent == nil {
		// 根行为结束不等于框架清理完成，系统须等待登记释放及事件发布返回。
		// 根邮箱串行执行，完成信号只通知一次。
		select {
		case <-h.ctx.system.rootCleanupCompleted:
		default:
			close(h.ctx.system.rootCleanupCompleted)
		}
	}
}

// cleanupScheduler 清理调度器
func (h *killedHandler) cleanupScheduler() {
	if !h.shouldContinue {
		return
	}
	// 旧句柄永久关闭，重启初始化使用新的调度器。
	h.ctx.scheduler.Load().close()
	h.ctx.Logger().Debug("actor killed",
		log.String("path", h.ctx.ref.GetPath()),
		log.Bool("restarting", h.restarting))
}

// handleRestart 如果是重启状态，处理重启逻辑
func (h *killedHandler) handleRestart() {
	if !h.shouldContinue || !h.restarting {
		return
	}

	// 多阶段终止属于旧实例，新实例需在预启动中重新注册。
	h.ctx.phaseKill = nil

	// 如果提供了提供者，则使用提供者提供新的 Actor 实例
	var success = true
	virtual, _ := h.ctx.mailbox.(*virtualMailbox)
	if virtual != nil && virtual.entry.ownership != nil {
		virtual.state.setActive(false)
		success = h.ctx.restarting.recoverExec(h.ctx.Logger(), "validate virtual ownership", true, func() error {
			if virtual.state != nil && virtual.state.invalid.Load() {
				return vivid.ErrorVirtualStateConflict
			}
			return virtual.coordinator.validateOwnership(virtual.entry)
		})
	}
	if (virtual != nil || h.ctx.options.Provider != nil) && success {
		success = h.ctx.restarting.recoverExec(h.ctx.Logger(), "provide actor", true, func() error {
			var actor vivid.Actor
			if virtual != nil {
				var err error
				actor, err = virtual.entry.provide()
				if err != nil {
					return vivid.ErrorActorSpawnFailed.With(err)
				}
			} else {
				actor = h.ctx.options.Provider.Provide()
			}
			if actor == nil {
				return vivid.ErrorIllegalArgument.WithMessage("actor provider returned nil")
			}
			// 接口中的 nil 指针、函数等也不是有效实例，不能依赖其方法是否会 panic。
			value := reflect.ValueOf(actor)
			switch value.Kind() {
			case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
				if value.IsNil() {
					return vivid.ErrorIllegalArgument.WithMessage("actor provider returned nil")
				}
			}
			if virtual != nil {
				state, err := virtual.coordinator.restoreVirtualState(virtual.entry, actor)
				if err != nil {
					return err
				}
				virtual.state = state
			}
			h.ctx.actor = actor
			return nil
		})
	}
	if success {
		h.ctx.scheduler.Store(newScheduler(h.ctx))
		// 新实例的初始化可以发起请求，旧生命周期中尚未登记的请求仍会被拒绝。
		h.ctx.system.reopenContextRequests(h.ctx)
		h.ctx.behaviorStack.Clear().Push(h.ctx.actor.OnReceive)
		h.ctx.Logger().Debug("actor restarted", log.String("path", h.ctx.ref.GetPath()))
	}

	// 触发重启后的回调
	if restartedActor, ok := h.ctx.actor.(vivid.RestartedActor); ok && success {
		success = h.ctx.restarting.recoverExec(h.ctx.Logger(), "on restarted", true, func() error {
			return restartedActor.OnRestarted(h.ctx)
		})
	}

	// 触发生命周期
	if preLaunchActor, ok := h.ctx.actor.(vivid.PrelaunchActor); ok && success {
		success = h.ctx.restarting.recoverExec(h.ctx.Logger(), "on pre launch", true, func() error {
			return preLaunchActor.OnPrelaunch(h.ctx)
		})
	}
	if virtual != nil && virtual.entry.ownership != nil && success {
		success = h.ctx.restarting.recoverExec(h.ctx.Logger(), "validate restarted virtual ownership", true, func() error {
			return virtual.coordinator.validateOwnership(virtual.entry)
		})
	}

	// 当子 Actor 重启失败时，不再通知父 Actor 其死亡，而是让其进入"僵尸状态"，避免异常状态扩散。
	if !success {
		h.ctx.system.closeContextRequests(h.ctx)
		h.ctx.scheduler.Load().close()
		// 释放不可用实例的事件订阅，包含失败钩子中新建的登记。
		h.ctx.closeEventStream()
		// 虚拟实例不能以僵尸状态占据逻辑身份；清理后由后续请求重新激活并取得所需归属。
		if virtual != nil {
			h.ctx.restarting = nil
			h.restarting = false
			h.cleanupIfNotRestarting()
			h.ctx.mailbox.Resume()
			return
		}
		// 记录错误并释放资源
		h.ctx.Logger().Error("restart failed; actor is now in zombie state", log.String("path", h.ctx.ref.GetPath()))
		h.ctx.zombie = true

		// 不再移除 ActorContext，避免后续释放的消息无法被处理
		// 僵尸 Actor 无法处理任何用户消息，但是会占用 Ref 标识
		// h.ctx.system.removeActorContext(h.ctx)

		// 现有的 ActorRef 缓存中可能持有该邮箱，应当快速排空且进入死信息，避免内存长时间驻留
		h.ctx.mailbox.Resume()
	} else {
		h.ctx.restarting = nil
		h.ctx.system.unmarkActorAsClosing(h.ctx.ref)
		atomic.StoreInt32(&h.ctx.state, running)
		h.ctx.tell(true, h.ctx.ref, new(vivid.OnLaunch))
		h.ctx.system.deliveries.resumeOwner(h.ctx.ref.(*Ref).events)
		h.ctx.mailbox.Resume()

		// 通知事件流
		eventStream := h.ctx.EventStream()
		eventStream.Publish(h.ctx, ves.ActorRestartedEvent{
			ActorRef: h.ctx.ref,
			Type:     reflect.TypeOf(h.ctx.actor),
		})
		eventStream.Publish(h.ctx, ves.ActorMailboxResumedEvent{
			ActorRef: h.ctx.ref,
			Type:     reflect.TypeOf(h.ctx.actor),
		})
	}
}
