package remoting

import (
	"crypto/tls"
	"sync"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/serialization"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/kercylan98/vivid/pkg/ves"
)

var (
	_ vivid.Actor          = (*Remoting)(nil)
	_ vivid.PrelaunchActor = (*Remoting)(nil)
)

func New(availableSignal <-chan struct{}, bindAddr, advertiseAddr string, codec *serialization.VividCodec, envelopHandler NetworkEnvelopHandler, options vivid.ActorSystemRemotingOptions, admission *OutboundAdmission) *Remoting {
	retryPolicy := newEndpointRetryPolicy(&options)
	bufferPolicy := newEndpointBufferPolicy(&options)
	associationPolicy := newEndpointAssociationPolicy(&options)
	stopTimeout := options.StopTimeout
	if stopTimeout <= 0 {
		stopTimeout = time.Minute
	}
	return &Remoting{
		availableSignal:    availableSignal,
		bindAddr:           bindAddr,
		tlsConfig:          associationPolicy.tlsConfig,
		codec:              codec,
		envelopHandler:     envelopHandler,
		advertiseAddr:      advertiseAddr,
		bufferPolicy:       bufferPolicy,
		retryPolicy:        retryPolicy,
		associationPolicy:  associationPolicy,
		stopTimeout:        stopTimeout,
		phaseKillCompleted: make(chan struct{}),
		endpointManager:    newEndpointManager(options),
		admission:          admission,
	}
}

type Remoting struct {
	availableSignal    <-chan struct{}
	bindAddr           string
	tlsConfig          *tls.Config
	codec              *serialization.VividCodec
	envelopHandler     NetworkEnvelopHandler
	advertiseAddr      string
	bufferPolicy       endpointBufferPolicy
	retryPolicy        endpointRetryPolicy
	associationPolicy  endpointAssociationPolicy
	stopTimeout        time.Duration
	listener           *listener
	stopping           bool
	phaseKillCompleted chan struct{}
	phaseKillOnce      sync.Once
	endpointManager    *EndpointManager
	admission          *OutboundAdmission
}

// OnPrelaunch 在注册前创建监听，使监听失败同步返回启动调用方。
func (r *Remoting) OnPrelaunch(ctx vivid.PrelaunchContext) error {
	// 注册多阶段终止以支持优雅退出
	if err := ctx.WithPhaseKill(r.phaseKillCompleted, r.stopTimeout, r.OnReceive); err != nil {
		return err
	}
	listener, err := newListener(r.bindAddr, r.tlsConfig)
	if err != nil {
		return vivid.ErrorRemotingListen.With(err)
	}
	r.listener = listener
	return nil
}

func (r *Remoting) OnReceive(ctx vivid.ActorContext) {
	switch message := ctx.Message().(type) {
	case *vivid.OnLaunch:
		r.onLaunch(ctx)
	case vivid.Envelop:
		r.onEnvelop(ctx, message)
	case *vivid.OnKill:
		r.onKill(ctx)
	case *vivid.OnKilled:
		r.onKilled(ctx, message)
	}
}

func (r *Remoting) onLaunch(ctx vivid.ActorContext) {
	control, err := ctx.ActorOf(&endpointRouter{remoting: r}, vivid.WithActorName("control"))
	if err != nil {
		ctx.Failed(vivid.ParseError(err))
		return
	}
	r.admission.setControlRef(control)
	if _, err := ctx.ActorOf(newAcceptor(r.availableSignal, r.listener, r.endpointManager, r.advertiseAddr, r.codec, r.envelopHandler, r.bufferPolicy, r.retryPolicy, r.associationPolicy), vivid.WithActorName("acceptor")); err != nil {
		ctx.Failed(vivid.ParseError(err))
		return
	}
}

func (r *Remoting) onEnvelop(ctx vivid.ActorContext, envelop vivid.Envelop) {
	if !outboundEnvelopActive(envelop) {
		return
	}
	if r.stopping {
		ctx.EventStream().Publish(ctx, ves.RemotingEnvelopSendFailedEvent{
			TargetAddress: ensureEnvelopReceiverAddress(envelop),
			Error:         vivid.ErrorRemotingStopped,
		})
		failOutboundEnvelop(r.envelopHandler, envelop)
		return
	}
	r.routeEnvelop(ctx, envelop)
}

// endpointRouter 为控制信封提供独立入口邮箱，端点、写入和 TCP 也独立于业务通道。
// 共享字段只读，关闭由 EndpointManager 与 OutboundAdmission 的锁协调。
type endpointRouter struct{ remoting *Remoting }

func (r *endpointRouter) OnReceive(ctx vivid.ActorContext) {
	if envelop, ok := ctx.Message().(vivid.Envelop); ok && outboundEnvelopActive(envelop) {
		r.remoting.routeEnvelop(ctx, envelop)
	}
}

func (r *Remoting) routeEnvelop(ctx vivid.ActorContext, envelop vivid.Envelop) {
	if err := r.endpointManager.EmitToEndpoint(ctx, envelop, func(address string) (vivid.ActorRef, error) {
		endpointRef, err := ctx.ActorOf(newEndpoint(r.availableSignal, address, r.endpointManager, r.codec, r.envelopHandler, r.advertiseAddr, r.bufferPolicy, r.retryPolicy, r.associationPolicy))
		if err != nil {
			return nil, err
		}
		return endpointRef, nil
	}); err != nil {
		ctx.EventStream().Publish(ctx, ves.RemotingEnvelopSendFailedEvent{
			TargetAddress: ensureEnvelopReceiverAddress(envelop),
			Error:         err,
		})
		failOutboundEnvelop(r.envelopHandler, envelop)
	}
}

func (r *Remoting) onKill(ctx vivid.ActorContext) {
	r.stopping = true
	r.endpointManager.Stop()
	r.admission.Stop()

	// 关闭监听器，停止接受新连接。
	if r.listener != nil {
		if err := r.listener.Close(); err != nil {
			ctx.Logger().Warn("listener close failed", log.Any("error", err))
		}
		r.listener = nil
	}

	for _, child := range ctx.Children() {
		ctx.Kill(child, false, "phase kill")
	}

	if ctx.Children().Len() == 0 {
		r.phaseKillOnce.Do(func() { close(r.phaseKillCompleted) })
	}
}

func (r *Remoting) onKilled(ctx vivid.ActorContext, message *vivid.OnKilled) {
	if !ctx.Ref().Equals(message.Ref) && ctx.Children().Len() == 0 {
		r.phaseKillOnce.Do(func() { close(r.phaseKillCompleted) })
	}
}
