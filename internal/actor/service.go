package actor

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/mailbox"
	wire "github.com/kercylan98/vivid/internal/routing"
	"github.com/kercylan98/vivid/pkg/observability"
	"github.com/kercylan98/vivid/pkg/ves"
)

const serviceNodeLimit = 256

type serviceRegistry struct {
	system         *System
	mu             sync.Mutex
	entries        map[string]*serviceRegistration
	byName         map[string]map[*serviceRegistration]struct{}
	owners         map[*eventStreamLifetime]map[*serviceRegistration]struct{}
	instance       string
	closed         bool
	slots          chan struct{}
	ctx            context.Context
	cancel         context.CancelFunc
	workers        sync.WaitGroup
	lookupSequence atomic.Uint64
	ingress        serviceIngress
}
type serviceRegistration struct {
	registry *serviceRegistry
	name, id string
	ref      *Ref
	closed   bool
}

func newServiceRegistry(s *System) *serviceRegistry {
	b := &serviceRegistry{system: s, entries: make(map[string]*serviceRegistration), byName: make(map[string]map[*serviceRegistration]struct{}), owners: make(map[*eventStreamLifetime]map[*serviceRegistration]struct{}), instance: uuid.NewString(), slots: make(chan struct{}, 64)}
	b.ctx, b.cancel = context.WithCancel(context.Background())
	b.ingress.registry = b
	return b
}
func (s *System) Services() vivid.ServiceRegistry { return s.services }
func validServiceName(name string) bool {
	return name != "" && len(name) <= 256 && utf8.ValidString(name) && !strings.ContainsAny(name, "\x00\r\n")
}
func (b *serviceRegistry) available() error {
	b.system.statusLock.Lock()
	status := b.system.status
	b.system.statusLock.Unlock()
	switch status {
	case ready:
		return vivid.ErrorActorSystemNotStarted
	case stopping, stop:
		return vivid.ErrorActorSystemStopped
	}
	return nil
}
func (b *serviceRegistry) Register(name string, reference vivid.ActorRef) (vivid.ServiceRegistration, error) {
	if !validServiceName(name) {
		return nil, vivid.ErrorIllegalArgument
	}
	if err := b.available(); err != nil {
		return nil, err
	}
	ref, ok := reference.(*Ref)
	if !ok || ref == nil || ref.events == nil || ref.events.scope != b.system.eventStreamScope || ref.path == "/" || strings.HasPrefix(ref.path, "/@") || len(ref.String()) > 4096 {
		return nil, vivid.ErrorIllegalArgument
	}
	// 只登记系统实际创建的实例，不接纳解析、远程或其他系统的同路径引用。
	if b.system.consumerOwner(ref) == nil {
		return nil, vivid.ErrorActorDeaded
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, vivid.ErrorActorSystemStopped
	}
	if ref.events.closed.Load() {
		return nil, vivid.ErrorActorDeaded
	}
	for entry := range b.owners[ref.events] {
		if entry.name == name {
			return nil, vivid.ErrorServiceAlreadyRegistered
		}
	}
	if len(b.entries) >= wire.MaxEndpoints {
		return nil, vivid.ErrorServiceOverloaded
	}
	entry := &serviceRegistration{registry: b, name: name, id: uuid.NewString(), ref: ref}
	b.entries[entry.id] = entry
	if b.byName[name] == nil {
		b.byName[name] = make(map[*serviceRegistration]struct{})
	}
	b.byName[name][entry] = struct{}{}
	if b.owners[ref.events] == nil {
		b.owners[ref.events] = make(map[*serviceRegistration]struct{})
	}
	b.owners[ref.events][entry] = struct{}{}
	return entry, nil
}
func (r *serviceRegistration) Close() {
	b := r.registry
	b.mu.Lock()
	defer b.mu.Unlock()
	b.removeLocked(r)
}
func (b *serviceRegistry) removeLocked(r *serviceRegistration) {
	if r.closed {
		return
	}
	r.closed = true
	delete(b.entries, r.id)
	delete(b.byName[r.name], r)
	if len(b.byName[r.name]) == 0 {
		delete(b.byName, r.name)
	}
	delete(b.owners[r.ref.events], r)
	if len(b.owners[r.ref.events]) == 0 {
		delete(b.owners, r.ref.events)
	}
}
func (b *serviceRegistry) closeOwner(owner *eventStreamLifetime) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for entry := range b.owners[owner] {
		b.removeLocked(entry)
	}
}
func (b *serviceRegistry) close() {
	b.mu.Lock()
	b.closed = true
	for _, entry := range b.entries {
		b.removeLocked(entry)
	}
	b.cancel()
	b.mu.Unlock()
	b.workers.Wait()
}
func (b *serviceRegistry) setInstance(instance string) {
	b.mu.Lock()
	b.instance = instance
	b.mu.Unlock()
}
func (b *serviceRegistry) clusterName() string {
	if b.system.options.ClusterOptions == nil {
		return ""
	}
	return b.system.options.ClusterOptions.Name
}
func (b *serviceRegistry) entryAvailable(r *serviceRegistration) bool {
	if r.closed || r.ref.events.closed.Load() {
		return false
	}
	value, exists := b.system.actorContexts.Load(r.ref.path)
	owner, ok := value.(*Context)
	return exists && ok && owner.ref.(*Ref).events == r.ref.events && atomic.LoadInt32(&owner.state) == running
}
func (b *serviceRegistry) query(q *wire.Query) *wire.Listing {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := &wire.Listing{Cluster: q.Cluster, Instance: q.Instance, Service: q.Service}
	switch {
	case b.closed:
		r.Status = wire.Stopped
	case !validServiceName(q.Service) || q.Cluster != b.clusterName():
		r.Status = wire.Invalid
	case q.Instance != b.instance:
		r.Status = wire.Stale
	}
	if r.Status != wire.OK {
		return r
	}
	for entry := range b.byName[q.Service] {
		if b.entryAvailable(entry) {
			r.Entries = append(r.Entries, wire.Endpoint{ID: entry.id, Ref: entry.ref.String()})
		}
	}
	slices.SortFunc(r.Entries, func(a, b wire.Endpoint) int { return strings.Compare(a.ID, b.ID) })
	return r
}

func (b *serviceRegistry) Lookup(ctx context.Context, name string) (result vivid.ServiceListing, err error) {
	if ctx == nil || !validServiceName(name) {
		return result, vivid.ErrorIllegalArgument
	}
	if err = ctx.Err(); err != nil {
		return result, err
	}
	if err = b.available(); err != nil {
		return result, err
	}
	b.system.statusLock.Lock()
	startingNow := b.system.status == starting
	b.system.statusLock.Unlock()
	if startingNow {
		return result, vivid.ErrorActorSystemNotStarted
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return result, vivid.ErrorActorSystemStopped
	}
	select {
	case b.slots <- struct{}{}:
		b.workers.Add(1)
	default:
		b.mu.Unlock()
		return result, vivid.ErrorServiceOverloaded
	}
	b.mu.Unlock()
	defer func() { <-b.slots; b.workers.Done() }()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	stop := context.AfterFunc(b.ctx, cancel)
	defer stop()
	observation := b.system.observeChannelParent(observability.TraceFromContext(ctx), nil)
	defer func() {
		outcome, reason := observationError(err)
		observation.record(observability.KindService, observability.PhaseRoute, outcome, reason, true)
	}()
	var members []vivid.ClusterMember
	if b.system.options.ClusterOptions == nil {
		b.mu.Lock()
		instance := b.instance
		b.mu.Unlock()
		members = []vivid.ClusterMember{{ID: instance, Address: b.system.Ref().GetAddress(), Status: vivid.ClusterMemberStatusUp}}
	} else {
		snapshot, e := b.system.routingSnapshot(ctx)
		if e != nil {
			return result, e
		}
		members = snapshot.Members()
	}
	targets := make(map[string]vivid.ClusterMember)
	ambiguous := make(map[string]bool)
	for _, member := range members {
		if member.Status != vivid.ClusterMemberStatusUp {
			continue
		}
		if old, ok := targets[member.Address]; ok && old.ID != member.ID {
			ambiguous[member.Address] = true
		}
		targets[member.Address] = member
	}
	if len(targets) > serviceNodeLimit {
		return result, vivid.ErrorServiceOverloaded
	}
	for address, member := range targets {
		node := vivid.ServiceNodeResult{Address: address, InstanceID: member.ID}
		if ambiguous[address] {
			node.Error = vivid.ErrorServiceStale
		}
		result.Nodes = append(result.Nodes, node)
	}
	slices.SortFunc(result.Nodes, func(a, b vivid.ServiceNodeResult) int { return strings.Compare(a.Address, b.Address) })
	endpoints := make([][]vivid.ServiceEndpoint, len(result.Nodes))
	result.ObservedAt = time.Now()
	var endpointCount atomic.Int64
	var overflow atomic.Bool
	jobs := make(chan int)
	var workers sync.WaitGroup
	for range min(8, len(result.Nodes)) {
		workers.Go(func() {
			for i := range jobs {
				node := &result.Nodes[i]
				if node.Error != nil {
					continue
				}
				if e := ctx.Err(); e != nil {
					node.Error = e
					continue
				}
				q := &wire.Query{Cluster: b.clusterName(), Instance: node.InstanceID, Service: name}
				var response *wire.Listing
				if node.Address == b.system.Ref().GetAddress() {
					response = b.query(q)
				} else {
					ref, _ := NewRef(node.Address, wire.Path)
					f := b.system.askObservedContext(ctx, ref, q, 0)
					stop := context.AfterFunc(ctx, func() { f.Close(ctx.Err()) })
					value, e := f.Result()
					stop()
					if e != nil {
						node.Error = e
						continue
					}
					response, _ = value.(*wire.Listing)
				}
				if response == nil || response.Cluster != q.Cluster || response.Instance != q.Instance || response.Service != q.Service || response.Status != wire.OK || len(response.Entries) > wire.MaxEndpoints {
					node.Error = vivid.ErrorServiceStale
					continue
				}
				member := targets[node.Address]
				if endpointCount.Add(int64(len(response.Entries))) > wire.MaxEndpoints {
					overflow.Store(true)
					node.Error = vivid.ErrorServiceOverloaded
					continue
				}
				seen := make(map[string]bool)
				for _, entry := range response.Entries {
					ref, e := ParseRef(entry.Ref)
					if e != nil || len(entry.Ref) > 4096 || ref.GetAddress() != node.Address || ref.GetPath() == "/" || strings.HasPrefix(ref.GetPath(), "/@") || len(entry.ID) != 36 || seen[entry.ID] {
						node.Error = vivid.ErrorServiceStale
						endpoints[i] = nil
						break
					}
					if _, e = uuid.Parse(entry.ID); e != nil {
						node.Error = vivid.ErrorServiceStale
						endpoints[i] = nil
						break
					}
					seen[entry.ID] = true
					endpoints[i] = append(endpoints[i], vivid.ServiceEndpoint{ID: entry.ID, Ref: ref, NodeID: node.InstanceID, DataCenter: member.DataCenter})
				}
			}
		})
	}
	// 本地查询先占一个工作槽；其余节点轮换起点，避免不可达的固定前缀耗尽每次预算。
	local := -1
	var remote []int
	for i, node := range result.Nodes {
		if node.Address == b.system.Ref().GetAddress() {
			local = i
		} else {
			remote = append(remote, i)
		}
	}
	if local >= 0 {
		jobs <- local
	}
	if len(remote) > 0 {
		start := int(b.lookupSequence.Add(1) % uint64(len(remote)))
		for i := range remote {
			jobs <- remote[(start+i)%len(remote)]
		}
	}
	close(jobs)
	workers.Wait()
	if overflow.Load() {
		return result, vivid.ErrorServiceOverloaded
	}
	result.Complete = len(result.Nodes) > 0
	var failures []error
	for i, node := range result.Nodes {
		if node.Error != nil {
			result.Complete = false
			failures = append(failures, node.Error)
		}
		if len(result.Endpoints)+len(endpoints[i]) > wire.MaxEndpoints {
			return vivid.ServiceListing{}, vivid.ErrorServiceOverloaded
		}
		result.Endpoints = append(result.Endpoints, endpoints[i]...)
	}
	if !result.Complete {
		return result, errors.Join(append(failures, vivid.ErrorServiceIncomplete)...)
	}
	return result, nil
}

type serviceIngress struct{ registry *serviceRegistry }

func (*serviceIngress) Pause()         {}
func (*serviceIngress) Resume()        {}
func (*serviceIngress) IsPaused() bool { return false }
func (m *serviceIngress) Enqueue(e vivid.Envelop) {
	defer mailbox.ReleaseReceived(e)
	b := m.registry
	if e.System() || e.Sender() == nil || e.Receiver() == nil || e.Receiver().GetAddress() != b.system.Ref().GetAddress() || e.Receiver().GetPath() != wire.Path {
		return
	}
	switch message := e.Message().(type) {
	case *wire.Query:
		if message != nil {
			b.system.Tell(e.Sender(), b.query(message))
		}
	case *wire.Delivery:
		b.deliver(e, message)
	}
}
func (b *serviceRegistry) deliver(e vivid.Envelop, m *wire.Delivery) {
	err := vivid.ErrorServiceStale
	var ref *Ref
	if m != nil && m.Message != nil && validServiceName(m.Service) {
		b.mu.Lock()
		entry := b.entries[m.Registration]
		if !b.closed && m.Cluster == b.clusterName() && m.Instance == b.instance && entry != nil && entry.name == m.Service && b.entryAvailable(entry) {
			ref = entry.ref
		}
		b.mu.Unlock()
	}
	if ref == nil {
		b.system.rejectRouted(e, err)
		return
	}
	// 捕获原实例邮箱，撤销/退出后的在途投递也不能解析到同名新 Actor。
	owner := b.system.consumerOwner(ref)
	if owner == nil {
		b.system.rejectRouted(e, err)
		return
	}
	forward := routedEnvelope(e, e.Sender(), ref, m.Message)
	owner.mailbox.Enqueue(forward)
}

// rejectRouted 仅向框架 Ask 的 Future 返回错误，普通 Tell 通过死信与观测报告。
func (s *System) rejectRouted(e vivid.Envelop, err error) {
	if isRequestSender(e.Sender()) {
		s.Tell(e.Sender(), err)
	}
	trace, requestID, messageID := envelopObservation(e)
	if s.observer != nil {
		_, reason := observationError(err)
		if errors.Is(err, vivid.ErrorRouterNoRoutees) {
			reason = observability.ReasonNoRoute
		}
		if errors.Is(err, vivid.ErrorServiceStale) {
			reason = observability.ReasonUnavailable
		}
		s.observer.Record(observability.Event{Context: trace, RequestID: requestID, MessageID: messageID, Kind: observability.KindRouter, Phase: observability.PhaseReject, Outcome: observability.OutcomeRejected, Reason: reason})
	}
	s.EventStream().Publish(s, ves.DeathLetterEvent{Envelope: routedEnvelope(e, e.Sender(), e.Receiver(), e.Message()), Time: time.Now()})
}
func isRequestSender(ref vivid.ActorRef) bool {
	if ref == nil {
		return false
	}
	index := strings.LastIndexByte(ref.GetPath(), '/')
	name := ref.GetPath()[index+1:]
	if !strings.HasPrefix(name, agentFutureMarker) {
		return false
	}
	_, err := uuid.Parse(strings.TrimPrefix(name, agentFutureMarker))
	return err == nil
}
func routedEnvelope(e vivid.Envelop, sender, recipient vivid.ActorRef, message vivid.Message) vivid.Envelop {
	inner := mailbox.NewEnvelop(false, sender, recipient, message)
	trace, requestID, messageID := envelopObservation(e)
	if trace.IsValid() || requestID != "" || messageID != "" {
		return &observedEnvelop{Envelop: inner, trace: trace, requestID: requestID, messageID: messageID, queuedAt: time.Now()}
	}
	return inner
}
