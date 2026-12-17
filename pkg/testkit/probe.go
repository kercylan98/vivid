package testkit

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/mailbox"
)

var ErrProbeOverflow = errors.New("testkit probe capture capacity exceeded")
var ErrProbeClosed = errors.New("testkit probe is closed")

// Received 保留消息与发送者，不保留 ActorContext；消息中的引用仍遵循普通 Tell 所有权约定。
type Received struct {
	Message vivid.Message
	Sender  vivid.ActorRef
}

// Probe 的接收与断言由单个测试 goroutine 执行；Close 可并发调用。
// 控制指令在探针 Actor 内执行，外部测试不借用它的 ActorContext。
type Probe struct {
	kit          *Kit
	ref          vivid.ActorRef
	messages     chan Received
	overflow     chan struct{}
	done         chan struct{}
	closeOnce    sync.Once
	overflowOnce sync.Once
}

type probeCommand struct {
	target  vivid.ActorRef
	message vivid.Message
	watch   bool
}

type probeActor struct {
	probe    *Probe
	capacity int
}

func (a *probeActor) OnReceive(ctx vivid.ActorContext) { a.probe.receive(ctx) }

func (a *probeActor) FixedOptions(ctx vivid.FixedOptionContext) []vivid.ActorOption {
	// 为正在执行的发送指令额外保留一条额度，容量为一时也能接纳其立即回复。
	return []vivid.ActorOption{vivid.WithActorMailbox(mailbox.NewBoundedMailbox(a.capacity+1, ctx.(vivid.EnvelopHandler), func(vivid.Envelop) {
		a.probe.markOverflow()
	}))}
}

func (p *Probe) markOverflow() {
	// 拒绝可由多个发送者并发触发，通道关闭也须幂等。
	p.overflowOnce.Do(func() { close(p.overflow) })
}

func (p *Probe) Ref() vivid.ActorRef   { return p.ref }
func (p *Probe) Done() <-chan struct{} { return p.done }

// Close 请求终止探针；系统 Cleanup 等待最终收尾，不撤销已发送的业务消息。
func (p *Probe) Close() {
	p.closeOnce.Do(func() { p.kit.system.Kill(p.ref, false, "testkit probe closed") })
}

func (p *Probe) receive(ctx vivid.ActorContext) {
	switch message := ctx.Message().(type) {
	case *vivid.OnLaunch, *vivid.OnKill:
		return
	case *vivid.OnKilled:
		if message.Ref.Equals(ctx.Ref()) {
			close(p.done)
			return
		}
	case probeCommand:
		if message.watch {
			ctx.Watch(message.target)
		} else {
			ctx.Tell(message.target, message.message)
		}
		ctx.Reply(true)
		return
	}
	select {
	case p.messages <- Received{Message: ctx.Message(), Sender: ctx.Sender()}:
	default:
		p.markOverflow()
	}
}

// Send 以探针作为 Sender 发送，接收目标的 Reply；返回只表示发送指令已执行。
func (p *Probe) Send(target vivid.ActorRef, message vivid.Message) {
	p.kit.t.Helper()
	p.command(probeCommand{target: target, message: message})
}

// Watch 在探针 Actor 内发起观察；先 Watch 再终止目标，以免错过终止通知。
func (p *Probe) Watch(target vivid.ActorRef) {
	p.kit.t.Helper()
	p.command(probeCommand{target: target, watch: true})
}

func (p *Probe) command(command probeCommand) {
	p.kit.t.Helper()
	select {
	case <-p.overflow:
		p.kit.t.Fatalf("testkit: probe command failed: %v", ErrProbeOverflow)
		return
	case <-p.done:
		p.kit.t.Fatalf("testkit: probe command failed: %v", ErrProbeClosed)
		return
	default:
	}
	if command.target == nil {
		p.kit.t.Fatal("testkit: target is nil")
		return
	}
	if err := p.kit.system.Ask(p.ref, command, defaultTimeout).Wait(); err != nil {
		p.kit.t.Fatalf("testkit: probe command failed: %v", err)
	}
}

// Receive 等待下一条消息；取消不终止探针。已溢出时始终返回错误，不能继续作完整性断言。
func (p *Probe) Receive(ctx context.Context) (Received, error) {
	if ctx == nil {
		return Received{}, vivid.ErrorIllegalArgument
	}
	if err := ctx.Err(); err != nil {
		return p.receiveError(err)
	}
	select {
	case <-p.overflow:
		return Received{}, ErrProbeOverflow
	default:
	}
	select {
	case message := <-p.messages:
		return p.checked(message)
	default:
	}
	select {
	case <-ctx.Done():
		return p.receiveError(ctx.Err())
	case <-p.overflow:
		return Received{}, ErrProbeOverflow
	case <-p.done:
		return p.receiveError(ErrProbeClosed)
	case message := <-p.messages:
		return p.checked(message)
	}
}

func (p *Probe) receiveError(err error) (Received, error) {
	// 超时、关闭与溢出可同时发生，不能让观察窗口结束掩盖已经丢失的消息。
	select {
	case <-p.overflow:
		return Received{}, ErrProbeOverflow
	default:
		return Received{}, err
	}
}

func (p *Probe) checked(message Received) (Received, error) {
	select {
	case <-p.overflow:
		return Received{}, ErrProbeOverflow
	default:
		return message, nil
	}
}

func (p *Probe) expect(within []time.Duration) Received {
	p.kit.t.Helper()
	timeout := defaultTimeout
	if len(within) > 0 {
		timeout = within[0]
	}
	if len(within) > 1 || timeout <= 0 {
		p.kit.t.Fatal("testkit: expectation timeout must be positive")
		return Received{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	message, err := p.Receive(ctx)
	if err != nil {
		p.kit.t.Fatalf("testkit: receive within %s: %v", timeout, err)
	}
	return message
}

// Expect 消费并断言下一条消息的类型；默认最多等待三秒。
func (p *Probe) Expect[T any](within ...time.Duration) T {
	p.kit.t.Helper()
	message := p.expect(within)
	value, ok := message.Message.(T)
	if !ok {
		p.kit.t.Fatalf("testkit: expected %v, received %T", reflect.TypeFor[T](), message.Message)
	}
	return value
}

// ExpectMessage 按 DeepEqual 比较下一条消息，返回发送者等捕获信息。
func (p *Probe) ExpectMessage(expected vivid.Message, within ...time.Duration) Received {
	p.kit.t.Helper()
	message := p.expect(within)
	if !reflect.DeepEqual(expected, message.Message) {
		p.kit.t.Fatalf("testkit: expected %#v, received %#v", expected, message.Message)
	}
	return message
}

// ExpectNoMessage 只证明指定观察窗口内没有捕获消息，不代表系统中没有在途消息。
func (p *Probe) ExpectNoMessage(within time.Duration) {
	p.kit.t.Helper()
	if within <= 0 {
		p.kit.t.Fatal("testkit: observation window must be positive")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	message, err := p.Receive(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		return
	}
	if err != nil {
		p.kit.t.Fatalf("testkit: observe messages: %v", err)
		return
	}
	p.kit.t.Fatalf("testkit: unexpected message %T: %#v", message.Message, message.Message)
}

// ExpectTerminated 消费下一条终止通知；必须预先 Watch，不跳过其他业务消息。
func (p *Probe) ExpectTerminated(target vivid.ActorRef, within ...time.Duration) {
	p.kit.t.Helper()
	event := p.Expect[*vivid.OnKilled](within...)
	if target == nil || event == nil || !event.Ref.Equals(target) {
		p.kit.t.Fatalf("testkit: unexpected termination: %#v", event)
	}
}
