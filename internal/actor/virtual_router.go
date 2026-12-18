package actor

import (
	"container/list"
	"context"
	"errors"
	"reflect"
	"sync"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/virtual"
	"github.com/kercylan98/vivid/pkg/observability"
)

var (
	errVirtualRouteNotFound = errors.New("virtual actor ownership not found")
	errVirtualRouterBusy    = errors.New("virtual actor router concurrency limit exceeded")
)

type virtualRouteBackend interface {
	lookup(context.Context, virtualKey) (clusterstore.VirtualOwnership, bool, error)
	deliver(context.Context, clusterstore.VirtualOwnership, vivid.ActorRef, vivid.Message) (virtual.DeliveryStatus, error)
}

// virtualRouter 的缓存只提供联系线索，不能代替接收端对归属的多数派复核。
// 所有工作在调用方执行，不建立后台刷新或逐身份 goroutine。
type virtualRouter struct {
	observation *observability.Observer
	backend     virtualRouteBackend
	ctx         context.Context
	placements  map[string]string // 无归属时的显式首次入口覆盖；未指定时发现集群成员
	slots       chan struct{}
	limit       int
	mu          sync.Mutex
	cache       map[virtualKey]*virtualRouteHint
	recent      list.List
}

// virtualRouteHint 发布后不再修改归属；迟到失败只撤销实际使用的缓存观察。
type virtualRouteHint struct {
	key       virtualKey
	ownership clusterstore.VirtualOwnership
	element   *list.Element
	ready     bool // 本次解析已经取得初始化就绪回执
}

func newVirtualRouter(client *virtualOwnershipClient, capacity, concurrency int, placements map[string]string) (*virtualRouter, error) {
	if client == nil || client.control == nil || capacity <= 0 || concurrency <= 0 {
		return nil, vivid.ErrorIllegalArgument
	}
	r := &virtualRouter{backend: client, ctx: client.control.system.options.Context, slots: make(chan struct{}, concurrency), limit: capacity, cache: make(map[virtualKey]*virtualRouteHint)}
	r.observation = client.control.system.observer
	if len(placements) > 0 {
		r.placements = make(map[string]string, len(placements))
		for kind, address := range placements {
			ref, err := NewRef(address, virtualDeliveryPath)
			if err != nil {
				return nil, err
			}
			// 复用归属协议的地址与身份约束，不生成将被丢弃的随机启动 ID。
			owner := clusterstore.VirtualOwner{Address: ref.GetAddress(), InstanceID: [16]byte{1}}
			if _, err := clusterstore.ClaimVirtualOwnership(kind, "validate", owner, 0); err != nil {
				return nil, err
			}
			r.placements[kind] = owner.Address
		}
	}
	// 系统取消后释放缓存；不为每个缓存项安排定时任务。
	context.AfterFunc(r.ctx, func() {
		r.mu.Lock()
		clear(r.cache)
		r.recent.Init()
		r.mu.Unlock()
	})
	return r, nil
}

// route 只确认准入；总预算覆盖解析、按需激活、初次投递和至多一次重定位。
// 未知回执绝不重发；明确拒绝后须取得新代次或新的 Ready 确认。
func (r *virtualRouter) route(ctx context.Context, key virtualKey, sender vivid.ActorRef, message vivid.Message) (virtual.DeliveryStatus, error) {
	select {
	case r.slots <- struct{}{}:
		defer func() { <-r.slots }()
	default:
		return 0, errVirtualRouterBusy
	}
	return r.routeReserved(ctx, key, sender, message)
}

// routeReserved 使用调用方已预留的并发名额；异步入口必须先预留再启动任务。
func (r *virtualRouter) routeReserved(ctx context.Context, key virtualKey, sender vivid.ActorRef, message vivid.Message) (statusResult virtual.DeliveryStatus, resultErr error) {
	started := virtualObservationStart(r.observation)
	if !started.IsZero() {
		defer func() {
			recordVirtualObservation(r.observation, ctx, started, observability.PhaseRoute, "virtual.route", statusResult, resultErr)
		}()
	}
	if _, err := clusterstore.VirtualOwnershipKey(key.kind, key.name); err != nil {
		return 0, err
	}
	if sender == nil || reflect.ValueOf(sender).Kind() == reflect.Pointer && reflect.ValueOf(sender).IsNil() || sender.IsVirtual() {
		return 0, vivid.ErrorIllegalArgument
	}
	senderText := sender.String()
	if _, err := ParseRef(senderText); err != nil || len(senderText) > 4<<10 || !virtual.ValidDeliveryMessage(message) {
		return 0, virtual.ErrInvalidRoutedDelivery
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if r.ctx.Err() != nil {
		return 0, vivid.ErrorActorSystemStopped
	}
	// 即使调用方没有期限，也只有一次有限等待，重定位不重置预算。
	var cancel context.CancelFunc
	if _, ok := ctx.Deadline(); ok {
		ctx, cancel = context.WithCancel(ctx)
	} else {
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
	}
	defer cancel()
	stop := context.AfterFunc(r.ctx, cancel)
	defer stop()
	hint, err := r.resolve(ctx, key)
	if err != nil {
		return 0, err
	}
	status, err := r.send(ctx, hint, sender, message)
	if err != nil || !relocatableDelivery(status) {
		return status, err
	}
	next, err := r.resolve(ctx, key)
	if err != nil {
		return status, err
	}
	if next.ownership.Generation < hint.ownership.Generation || next.ownership.Generation == hint.ownership.Generation && !next.ready {
		// 新增 Ready 确认才允许向同代次再发一次；其余情况不轮询等待激活。
		r.invalidate(next)
		return status, nil
	}
	return r.send(ctx, next, sender, message)
}

func relocatableDelivery(status virtual.DeliveryStatus) bool {
	return status == virtual.DeliveryStale || status == virtual.DeliveryUnavailable || status == virtual.DeliveryStopped
}

func (r *virtualRouter) send(ctx context.Context, hint *virtualRouteHint, sender vivid.ActorRef, message vivid.Message) (virtual.DeliveryStatus, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	status, err := r.backend.deliver(ctx, hint.ownership, sender, message)
	if err != nil || relocatableDelivery(status) || status == virtual.DeliveryInvalid {
		r.invalidate(hint)
	}
	return status, err
}

func (r *virtualRouter) resolve(ctx context.Context, key virtualKey) (*virtualRouteHint, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	if err := ctx.Err(); err != nil {
		r.mu.Unlock()
		return nil, err
	}
	if r.ctx.Err() != nil {
		r.mu.Unlock()
		return nil, vivid.ErrorActorSystemStopped
	}
	hint := r.cache[key]
	if hint != nil && hint.ownership.Generation != 0 {
		r.recent.MoveToFront(hint.element)
		r.mu.Unlock()
		return hint, nil
	}
	if hint == nil {
		hint = &virtualRouteHint{key: key}
		hint.element = r.recent.PushFront(hint)
		r.cache[key] = hint
		if len(r.cache) > r.limit {
			oldest := r.recent.Back()
			delete(r.cache, oldest.Value.(*virtualRouteHint).key)
			r.recent.Remove(oldest)
		}
	}
	r.mu.Unlock()
	// 冷查询也受 route 的并发名额限制。不共享调用方的取消预算，避免一个慢查询阻塞其他调用。
	ownership, initialized, err := r.resolveFresh(ctx, key)
	if err != nil {
		r.invalidate(hint)
		return nil, err
	}
	resolved := &virtualRouteHint{key: key, ownership: ownership, ready: initialized}
	r.mu.Lock()
	// 槽位已被淘汰、失效或被另一查询更新时，迟到结果只供本次使用，不覆盖新缓存。
	if r.cache[key] == hint && ctx.Err() == nil && r.ctx.Err() == nil {
		resolved.element = hint.element
		resolved.element.Value = resolved
		r.cache[key] = resolved
		r.recent.MoveToFront(resolved.element)
	}
	r.mu.Unlock()
	return resolved, nil
}

// resolveFresh 每次重新读取归属和会话，用于冷路由及未完成迁移；不发送业务消息。
func (r *virtualRouter) resolveFresh(ctx context.Context, key virtualKey) (clusterstore.VirtualOwnership, bool, error) {
	started := virtualObservationStart(r.observation)
	ownership, exists, err := r.backend.lookup(ctx, key)
	recordVirtualObservation(r.observation, ctx, started, observability.PhaseOwnership, "virtual.lookup", 0, err)
	if err == nil {
		err = ctx.Err()
	}
	if err == nil && exists {
		if _, invalid := ownership.Release(); invalid != nil || ownership.Kind != key.kind || ownership.Name != key.name {
			err = clusterstore.ErrInvalidVirtualOwnership
		}
	}
	initialized := false
	if err == nil && exists {
		if recovery, ok := r.backend.(virtualRecoveryBackend); ok {
			var recovered bool
			recovered, err = recovery.recoverOwnership(ctx, ownership)
			if recovered {
				ownership, exists = clusterstore.VirtualOwnership{}, false
			}
		}
	}
	if err == nil {
		if activation, ok := r.backend.(virtualActivationBackend); ok {
			target, generation := ownership.Owner, ownership.Generation
			if !exists {
				address := r.placements[key.kind]
				if address == "" {
					if placement, ok := r.backend.(virtualPlacementBackend); ok {
						target, err = placement.selectOwner(ctx, key)
					} else {
						err = errVirtualRouteNotFound
					}
				} else {
					target, err = activation.discover(ctx, address, key.kind)
					if err == nil && target.Address != address {
						err = clusterstore.ErrInvalidVirtualOwnership
					}
				}
			}
			if err == nil {
				err = ctx.Err()
			}
			if err == nil {
				ownership, err = activation.activate(ctx, key, target, generation)
				initialized = err == nil
				if err == nil {
					_, invalid := ownership.Release()
					if invalid != nil || ownership.Kind != key.kind || ownership.Name != key.name || ownership.Owner != target || generation != 0 && ownership.Generation != generation {
						err = clusterstore.ErrInvalidVirtualOwnership
					}
				}
			}
		} else if !exists {
			err = errVirtualRouteNotFound
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	return ownership, initialized, err
}

func (r *virtualRouter) invalidate(hint *virtualRouteHint) {
	r.mu.Lock()
	if r.cache[hint.key] == hint {
		delete(r.cache, hint.key)
		r.recent.Remove(hint.element)
	}
	r.mu.Unlock()
}
