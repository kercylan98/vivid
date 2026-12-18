package actor

import (
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"sync/atomic"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/utils"
)

// raftControlClient 只缓存已登记成员的联系线索，不缓存归属地址或多数派授权。
// 每次联络最多遍历一次成员；写入只有明确的提案前非 Leader 拒绝才允许另寻入口。
type raftControlClient struct {
	system    *System
	group     [sha256.Size]byte
	leader    atomic.Uint64
	discovery atomic.Uint64 // 仅发现失败回退时轮换，避免短预算反复停在同一批非副本入口。
	contact   time.Duration
	initial   clusterstore.RaftConfig
	path      string // 同组所有副本共用路径，新增成员发现不能退回全局控制组
	contacts  atomic.Pointer[raftControlContacts]
}

type raftControlContacts struct {
	revision uint64
	routes   map[uint64]vivid.ActorRef
	peers    []uint64
}

func newRaftControlClient(system *System, config clusterstore.RaftConfig, routes map[uint64]vivid.ActorRef) (*raftControlClient, error) {
	group, err := clusterstore.RaftControlGroup(config)
	if err != nil || system == nil || len(routes) != len(config.Voters)+len(config.Learners) {
		return nil, vivid.ErrorIllegalArgument
	}
	client := &raftControlClient{system: system, group: group, contact: 200 * time.Millisecond}
	contacts := &raftControlContacts{routes: make(map[uint64]vivid.ActorRef, len(routes)), peers: slices.Concat(config.Voters, config.Learners)}
	slices.Sort(contacts.peers)
	addresses := make(map[string]bool, len(routes))
	for _, id := range contacts.peers {
		ref := routes[id]
		if ref == nil || ref.IsVirtual() || ref.GetAddress() == "" || len(ref.String()) > 4<<10 || addresses[ref.GetAddress()] {
			return nil, vivid.ErrorIllegalArgument
		}
		addresses[ref.GetAddress()] = true
		if client.path == "" {
			client.path = ref.GetPath()
		} else if client.path != ref.GetPath() {
			return nil, vivid.ErrorIllegalArgument
		}
		contacts.routes[id] = ref.Clone()
	}
	config.Voters, config.Learners = slices.Clone(config.Voters), slices.Clone(config.Learners)
	config.Registration = slices.Clone(config.Registration)
	if config.Bootstrap != nil {
		bootstrap := *config.Bootstrap
		config.Bootstrap = &bootstrap
	}
	client.initial = config
	client.contacts.Store(contacts)
	return client, nil
}

func (c *raftControlClient) ask(ctx context.Context, node uint64, request *clusterstore.RaftControlRequest) (*clusterstore.RaftControlResponse, error) {
	return c.askRef(ctx, c.contacts.Load().routes[node], node, request)
}

func (c *raftControlClient) askRef(ctx context.Context, ref vivid.ActorRef, node uint64, request *clusterstore.RaftControlRequest) (*clusterstore.RaftControlResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	request.Group, request.Node, request.Timeout = c.group, node, ownershipTimeout(ctx)
	future := c.system.askObservedContext(ctx, ref, request, 0)
	stop := context.AfterFunc(ctx, func() { future.Close(ctx.Err()) })
	defer stop()
	result, err := future.Result()
	if err != nil {
		return nil, err
	}
	response, ok := result.(*clusterstore.RaftControlResponse)
	if !ok || response == nil || response.Group != c.group || response.Node != node && !(node == 0 && request.Operation == clusterstore.RaftControlDiscover) || response.Operation != request.Operation || response.Role > clusterstore.RaftLeader {
		return nil, clusterstore.ErrInvalidRaftControl
	}
	return response, nil
}

func (c *raftControlClient) call(ctx context.Context, operation clusterstore.RaftControlOperation, command clusterstore.Command, key string) (*clusterstore.RaftControlResponse, error) {
	// 调用方没有期限时仍使用一次有限等待，正常虚拟生命周期传入更短的剩余预算。
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	contacts := c.contacts.Load()
	visited := make(map[uint64]bool, len(contacts.peers))
	candidate := c.leader.Load()
	discovered := false
	var last error = clusterstore.ErrRaftNotLeader
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		contacts = c.contacts.Load()
		if candidate == 0 || visited[candidate] || contacts.routes[candidate] == nil {
			candidate = 0
			for _, peer := range contacts.peers {
				if !visited[peer] {
					candidate = peer
					break
				}
			}
		}
		if candidate == 0 {
			if !discovered {
				discovered = true
				if err := c.discoverContacts(ctx, visited); err == nil {
					continue
				} else {
					last = errors.Join(last, err)
				}
			}
			return nil, last
		}
		visited[candidate] = true
		// 只读请求直接执行；服务端仍逐次确认多数派，线索不提供授权。
		// 写入先定位，避免把不可达的旧入口当作已经发出未知业务写入。
		if operation == clusterstore.RaftControlExecute {
			contact, cancel := context.WithTimeout(ctx, c.contact)
			location, err := c.ask(contact, candidate, &clusterstore.RaftControlRequest{Operation: clusterstore.RaftControlLocate})
			cancel()
			if err != nil {
				c.leader.CompareAndSwap(candidate, 0)
				last, candidate = err, 0
				continue
			}
			if err = location.Err(); err != nil {
				last, candidate = err, 0
				continue
			}
			if location.Role != clusterstore.RaftLeader {
				if location.Leader != 0 && c.contacts.Load().routes[location.Leader] == nil {
					_ = c.discoverContact(ctx, contacts.routes[candidate])
				}
				candidate = location.Leader
				continue
			}
		}
		attempt := ctx
		cancel := func() {}
		if operation != clusterstore.RaftControlExecute {
			// 只读请求可换入口，给其余成员和登记发现留出预算；唯一旧入口也不能耗尽总期限。
			attempt, cancel = context.WithTimeout(ctx, ownershipTimeout(ctx)/time.Duration(min(len(contacts.peers)-len(visited)+2, 4)))
		}
		response, err := c.ask(attempt, candidate, &clusterstore.RaftControlRequest{Operation: operation, Command: command, Key: key})
		cancel()
		if err != nil {
			c.leader.CompareAndSwap(candidate, 0)
			if operation == clusterstore.RaftControlExecute {
				// 传输、解码及外层超时均无法证明远端尚未接纳，不重新发送写入。
				err = errors.Join(clusterstore.ErrRaftOutcomeUnknown, err)
				return nil, err
			}
			last, candidate = err, 0
			continue
		}
		if operation != clusterstore.RaftControlExecute && errors.Is(response.Err(), clusterstore.ErrRaftReadTimeout) {
			c.leader.CompareAndSwap(candidate, 0)
			last, candidate = response.Err(), 0
			continue
		}
		if errors.Is(response.Err(), clusterstore.ErrRaftNotLeader) {
			if operation == clusterstore.RaftControlExecute {
				execution := response.Execution()
				if execution.Index != 0 || execution.Term != 0 || execution.Result.Applied || execution.Result.Revision != 0 || execution.Result.Err != nil {
					return nil, errors.Join(clusterstore.ErrRaftOutcomeUnknown, clusterstore.ErrInvalidRaftControl)
				}
			}
			c.leader.CompareAndSwap(candidate, 0)
			if response.Leader != 0 && c.contacts.Load().routes[response.Leader] == nil {
				_ = c.discoverContact(ctx, c.contacts.Load().routes[candidate])
			}
			last, candidate = response.Err(), response.Leader
			continue
		}
		if response.Err() == nil {
			c.leader.Store(candidate)
		}
		return response, nil
	}
}

// discoverContact 仅从匹配原始锚点的已应用登记追加线索，发布不可变快照供并发调用读取。
func (c *raftControlClient) discoverContact(ctx context.Context, ref vivid.ActorRef) error {
	probe, cancel := context.WithTimeout(ctx, c.contact)
	defer cancel()
	r, err := c.askRef(probe, ref, 0, &clusterstore.RaftControlRequest{Operation: clusterstore.RaftControlDiscover})
	if err != nil {
		return err
	}
	if err = probe.Err(); err != nil {
		return err
	}
	members, err := clusterstore.RaftControlRegistration(c.initial, r)
	if err != nil {
		return err
	}
	if err := probe.Err(); err != nil {
		return err
	}
	return c.publishContacts(ref, r, members)
}

func (c *raftControlClient) publishContacts(source vivid.ActorRef, response *clusterstore.RaftControlResponse, members []clusterstore.RegisteredMember) error {
	if source == nil || source.IsVirtual() || len(source.String()) > 4<<10 || source.GetPath() != c.path {
		return clusterstore.ErrInvalidRaftControl
	}
	routes := make(map[uint64]vivid.ActorRef, len(members))
	peers := make([]uint64, 0, len(members))
	for _, member := range members {
		ref, err := NewRef(member.Address, source.GetPath())
		if err != nil {
			return err
		}
		routes[member.ID], peers = ref, append(peers, member.ID)
	}
	if routes[response.Node] == nil || !routes[response.Node].Equals(source) || response.Leader != 0 && routes[response.Leader] == nil {
		return clusterstore.ErrInvalidRaftControl
	}
	for {
		old := c.contacts.Load()
		if response.Revision < old.revision {
			return nil
		}
		for id, ref := range old.routes {
			if routes[id] == nil || !routes[id].Equals(ref) {
				return clusterstore.ErrInvalidRaftControl
			}
		}
		if response.Revision == old.revision {
			if len(routes) != len(old.routes) {
				return clusterstore.ErrInvalidRaftControl
			}
			return nil
		}
		if c.contacts.CompareAndSwap(old, &raftControlContacts{revision: response.Revision, routes: routes, peers: peers}) {
			return nil
		}
	}
}

// discoverContacts 仅在已知入口耗尽后查询本地成员视图，每次轮换至多八个去重地址。
// 各入口共享剩余预算并为后续请求留出份额；短预算不能反复耗尽在固定前缀。
func (c *raftControlClient) discoverContacts(ctx context.Context, visited map[uint64]bool) error {
	if len(c.initial.Registration) == 0 {
		return clusterstore.ErrRaftNotLeader
	}
	snapshot, err := c.system.routingSnapshot(ctx)
	if err != nil {
		return err
	}
	members := snapshot.Members()
	if len(members) == 0 {
		return clusterstore.ErrRaftNotLeader
	}
	const candidates = 8
	start := (c.discovery.Add(candidates) - candidates) % uint64(len(members))
	refs := make([]vivid.ActorRef, 0, candidates)
	seen := make(map[string]bool, candidates)
	var last error = clusterstore.ErrRaftNotLeader
	for scanned := 0; scanned < len(members) && len(refs) < candidates; scanned++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		member := members[(int(start)+scanned)%len(members)]
		address, ok := utils.NormalizeRemoteAddress(member.Address)
		if !ok || member.Status != vivid.ClusterMemberStatusUp || seen[address] {
			continue
		}
		seen[address] = true
		ref, err := NewRef(address, c.path)
		if err != nil {
			continue
		}
		refs = append(refs, ref)
	}
	for i, ref := range refs {
		if err := ctx.Err(); err != nil {
			return err
		}
		attempt, cancel := context.WithTimeout(ctx, ownershipTimeout(ctx)/time.Duration(len(refs)-i+1))
		err = c.discoverContact(attempt, ref)
		cancel()
		if err == nil {
			for _, id := range c.contacts.Load().peers {
				if !visited[id] {
					return nil
				}
			}
		} else {
			last = err
		}
	}
	return last
}
