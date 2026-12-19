package actor

import (
	"fmt"
	"net/url"
	"sync/atomic"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/log"
)

func newContextInitializer(ctx *Context, actor vivid.Actor, options ...vivid.ActorOption) *contextInitializer {
	return &contextInitializer{
		ctx:     ctx,
		options: options,
		actor:   actor,
	}
}

type contextInitializer struct {
	ctx            *Context
	options        []vivid.ActorOption
	actor          vivid.Actor
	mailboxFactory func(*Context) vivid.Mailbox // 仅内部虚拟激活使用，不包装业务 Actor
	beforeMailbox  func() error                 // 虚拟归属在用户预启动返回后、业务消息准入前复核
}

func (i *contextInitializer) applyOptions() error {
	for _, option := range i.options {
		option(i.ctx.options)
	}
	if i.ctx.options.AsyncCapacity < 0 || i.ctx.options.AsyncCapacity > 32768 {
		return vivid.ErrorIllegalArgument
	}
	if i.ctx.options.MailboxCapacity < 0 || i.ctx.options.MailboxCapacity > 32768 || i.ctx.options.MailboxCapacity > 0 && i.ctx.options.Mailbox != nil {
		return vivid.ErrorIllegalArgument
	}
	i.ctx.options.Logger = log.Protect(i.ctx.options.Logger)
	return nil
}

func (i *contextInitializer) initActor() error {
	i.ctx.actor = i.actor
	return nil
}

func (i *contextInitializer) initRef() error {
	var parentAddress = i.ctx.system.options.RemotingAdvertiseAddress
	if parentAddress == "" {
		parentAddress = LocalAddress
	}
	var path = i.ctx.options.Name
	if path == "" && i.ctx.parent != nil {
		path = fmt.Sprintf("%d", actorIncrementId.Add(1))
	}
	var joinPathErr error
	if i.ctx.parent != nil {
		parentAddress = i.ctx.parent.GetAddress()
		path, joinPathErr = url.JoinPath(i.ctx.parent.GetPath(), path)
	} else {
		path = "/"
	}

	ref, newRefErr := NewRef(parentAddress, path)
	if joinPathErr != nil || newRefErr != nil {
		return vivid.ErrorRefInvalidPath.With(joinPathErr).With(newRefErr)
	}
	i.ctx.ref = ref
	i.ctx.initObservation()
	ref.events = &eventStreamLifetime{scope: i.ctx.system.eventStreamScope}
	if i.ctx.parent != nil {
		return i.ctx.system.reserveActorContext(i.ctx)
	}
	return nil
}

// rollbackInitialization 只清理本次创建占有的资源，不触发尚未启动 Actor 的终止行为。
func (c *Context) rollbackInitialization() {
	if c.ref == nil {
		return
	}
	system := c.system
	system.actorInitLock.Lock()
	owned := c.parent == nil || system.initializingActors[c.ref.GetPath()] == c
	system.actorInitLock.Unlock()
	if !owned {
		return
	}
	// 名称保留到清理结束，失败回调持有的上下文也不能再次登记请求。
	atomic.StoreInt32(&c.state, killed)
	if c.observation != nil {
		c.observation.mu.Lock()
		c.observation.snapshot.Lifecycle = "stopped"
		c.observation.snapshot.Stage = "initialization_failed"
		c.observation.publishLocked()
		c.observation.mu.Unlock()
	}
	system.closeContextRequests(c)
	c.closeEventStream()
	c.scheduler.Load().close()
	c.phaseKill = nil
	system.actorInitLock.Lock()
	delete(system.initializingActors, c.ref.GetPath())
	system.actorInitLock.Unlock()
}

func (i *contextInitializer) prelaunch() error {
	if preLaunchActor, ok := i.ctx.actor.(vivid.PrelaunchActor); ok {
		if err := preLaunchActor.OnPrelaunch(i.ctx); err != nil {
			return vivid.ErrorActorPrelaunchFailed.With(err)
		}
	}
	return nil
}

func (i *contextInitializer) initMailbox() error {
	if i.beforeMailbox != nil {
		if err := i.beforeMailbox(); err != nil {
			return err
		}
	}
	for _, service := range i.ctx.options.Services {
		if _, err := i.ctx.system.services.Register(service, i.ctx.ref); err != nil {
			return err
		}
	}
	if i.mailboxFactory != nil {
		i.ctx.mailbox = i.mailboxFactory(i.ctx)
	} else if i.ctx.options.Mailbox != nil {
		i.ctx.mailbox = i.ctx.options.Mailbox
	} else {
		i.ctx.mailbox = i.ctx.defaultMailbox(i.ctx)
	}
	i.ctx.attachObservation()
	return nil
}

func (i *contextInitializer) initBehavior() error {
	i.ctx.behaviorStack.Push(i.ctx.actor.OnReceive)
	return nil
}
