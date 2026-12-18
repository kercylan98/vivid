package actor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/stretchr/testify/require"
)

type multiRegionCounts struct {
	Attempts   int `json:"attempts"`
	ActorAcked int `json:"actor_acked"`
	KVAcked    int `json:"kv_acked"`
	Unknown    int `json:"unknown"`
}

type multiRegionPhase struct {
	// 计数按操作开始时归属；在途操作可以在后续阶段完成。
	Name    string               `json:"name"`
	Regions [3]multiRegionCounts `json:"regions"`
	Seconds float64              `json:"seconds"`
}

type multiRegionRecord struct {
	Name       string
	Kind       string
	ActorAcked bool
	KVCreated  bool
	KVAcked    bool
}

type multiRegionReport struct {
	RoutingTimeoutMilliseconds int                `json:"routing_timeout_milliseconds"`
	DelayMilliseconds          int                `json:"delay_milliseconds"`
	JitterMilliseconds         int                `json:"jitter_milliseconds"`
	Phases                     []multiRegionPhase `json:"phases"`
	DelayedFrames              int                `json:"delayed_frames"`
	RejectedConnections        int                `json:"rejected_connections"`
	Audited                    int                `json:"audited"`
	KVRecords                  int                `json:"kv_records"`
	Restarts                   int                `json:"restarts"`
	Failbacks                  int                `json:"failbacks"`
	CrossRegionReads           int                `json:"cross_region_reads"`
	ContinuedWrites            int                `json:"continued_writes"`
	Takeovers                  int                `json:"takeovers"`
	IsolatedRegion             int                `json:"isolated_region"`
	IntraregionChecks          int                `json:"intraregion_checks"`
	MinorityRejections         int                `json:"minority_rejections"`
	ElapsedSeconds             float64            `json:"elapsed_seconds"`
}

// TestClusterAcceptance_MultiRegion 使用真实 TCP/WAL 模拟三个地域，不代表真实地域网络或物理断电。
func TestClusterAcceptance_MultiRegion(t *testing.T) {
	if os.Getenv("VIVID_MULTIREGION_ACCEPTANCE") != "1" {
		t.Skip("通过 scripts/validate.ps1 -Mode MultiRegion 显式运行三地域演练")
	}
	delay := 50
	if raw := os.Getenv("VIVID_MULTIREGION_DELAY_MS"); raw != "" {
		var err error
		delay, err = strconv.Atoi(raw)
		require.NoError(t, err)
	}
	require.GreaterOrEqual(t, delay, 0)
	require.LessOrEqual(t, delay, 100)
	report := multiRegionReport{DelayMilliseconds: delay, JitterMilliseconds: delay * 2 / 5}
	// 新身份会经过发现、归属提交、恢复和执行复核，预算覆盖多个跨地域往返。
	routingTimeout := 6*time.Second + time.Duration(delay)*300*time.Millisecond
	report.RoutingTimeoutMilliseconds = int(routingTimeout / time.Millisecond)
	askTimeout := routingTimeout + 5*time.Second
	started := time.Now()
	defer func() {
		report.ElapsedSeconds = time.Since(started).Seconds()
		data, err := json.Marshal(report)
		require.NoError(t, err)
		t.Logf("VIVID_MULTIREGION_REPORT %s", data)
	}()
	n := newRaftRuntimeConfigurationTuned(t, false, nil, clusterstore.RaftConfig{GroupID: "runtime", Voters: []uint64{1, 2, 3}}, true, nil)
	members := make(map[uint64]string)
	for id := uint64(1); id <= 3; id++ {
		require.NoError(t, n.systems[id].Stop(5*time.Second))
		members[id] = n.refs[id].GetAddress()
		n.refs[id], _ = NewRef(members[id], "/@coordination")
	}
	regions := [3]string{"east", "west", "north"}
	kinds := [3]string{"worker", "worker", "worker"}
	preferred := func(kind, name string) string {
		for i, region := range regions {
			if name == "sentinel-"+region || strings.HasPrefix(name, fmt.Sprintf("region-%d-", i)) {
				return region
			}
		}
		return ""
	}
	providers := map[string]vivid.VirtualActorRegistration{"worker": virtualRegistrationForTest("worker", virtualActorTestFactory(func(string, string) vivid.Actor { return new(acceptanceLoadActor) }))}
	coordinator := func(id uint64, create bool) {
		o := coordinationTestConfig{GroupID: "runtime", NodeID: id, Members: members, Path: n.paths[id], Create: create,
			HeartbeatInterval: 200 * time.Millisecond, ElectionMin: 1500 * time.Millisecond, ElectionMax: 2500 * time.Millisecond}
		s := NewSystem(vivid.WithActorSystemLogger(&loggerProbe{}),
			vivid.WithActorSystemRemoting(n.backends[id], members[id]), testCoordinationOption(o),
			vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterDataCenter(regions[id-1]),
				vivid.WithActorSystemClusterBootstrap(id == 1), vivid.WithActorSystemClusterSeeds(members[1]),
				vivid.WithActorSystemClusterGossipInterval(time.Second)))
		n.systems[id] = s
		require.NoError(t, s.Start())
		n.refs[id] = s.coordinationRef
	}
	for id := uint64(1); id <= 3; id++ {
		coordinator(id, false)
		require.NoError(t, n.systems[id].clusterReady(5*time.Second).Wait())
	}
	n.leader(t, 1, 2, 3)
	hosts := make([]*System, 3)
	for i := range hosts {
		hosts[i] = newRemoteControlSystemAt(t, n, uint64(i+4), nil, func(s *System) {
			testVirtualRoutingOption(virtualClusterTestOptions{GroupID: "runtime", Members: members, Timeout: routingTimeout,
				HeartbeatInterval: 2 * time.Second, FailureTimeout: 12 * time.Second, GossipInterval: time.Second})(s.options)
			vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterDataCenter(regions[i]),
				vivid.WithActorSystemClusterVirtualActors(vivid.VirtualActorRoutingOptions{Timeout: routingTimeout,
					HeartbeatInterval: 2 * time.Second, FailureTimeout: 12 * time.Second, RebalanceInterval: 2 * time.Second, PreferredDataCenter: preferred}))(s.options)
			s.options.RemotingCodec = acceptanceLoadCodec{}
			s.options.VirtualActors = providers
			s.virtualCoordinator.clusterError = s.initializeVirtualCluster()
			s.cluster.storeError = s.cluster.initializeStore()
			require.NoError(t, s.cluster.storeError)
		})
	}
	for _, host := range hosts {
		waitPlacementMembers(t, host, hosts[0].Ref().GetAddress(), hosts[1].Ref().GetAddress(), hosts[2].Ref().GetAddress())
	}
	t.Cleanup(func() {
		for _, host := range hosts {
			if !host.requestsStopped() {
				require.NoError(t, host.Stop(askTimeout+5*time.Second))
			}
		}
	})
	var sentinels [3]vivid.VirtualActorOwnership
	for i, host := range hosts {
		name := "sentinel-" + regions[i]
		value, err := host.Ask(host.Cluster().VirtualRef(kinds[i], name), "write:"+name, askTimeout).Result()
		require.NoError(t, err)
		var reply acceptanceLoadReply
		require.NoError(t, json.Unmarshal(value.([]byte), &reply))
		require.Empty(t, reply.Error)
		require.Equal(t, (acceptanceLoadState{}).next(name), reply.State)
		sentinels[i], err = host.lookupVirtualActorOwnership(kinds[i], name).Result()
		require.NoError(t, err)
		require.Equal(t, host.Ref().GetAddress(), sentinels[i].OwnerAddress)
	}
	// 六个节点的延迟帧仍有限保留；此演练最多每条连接方向保留一个帧。
	n.delayed = make(chan struct{}, 64)
	regionOf := func(id uint64) uint64 { return (id - 1) % 3 }
	collectNetwork := func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		for _, stats := range n.faults {
			report.DelayedFrames += stats.delayed
			report.RejectedConnections += stats.rejected
		}
	}
	defer collectNetwork()
	setNetwork := func(isolated int) {
		collectNetwork()
		faults := make(map[raftRuntimeDirection]raftRuntimeFault)
		for from := uint64(1); from <= 6; from++ {
			for to := uint64(1); to <= 6; to++ {
				if from == to || regionOf(from) == regionOf(to) {
					continue
				}
				faults[raftRuntimeDirection{from, to}] = raftRuntimeFault{Delay: time.Duration(delay) * time.Millisecond,
					Jitter:     time.Duration(report.JitterMilliseconds) * time.Millisecond,
					Disconnect: isolated >= 0 && (int(regionOf(from)) == isolated || int(regionOf(to)) == isolated)}
			}
		}
		n.setFaults(t, faults)
	}
	setNetwork(-1)
	readActor := func(host *System, kind, name string, budget time.Duration) acceptanceLoadReply {
		deadline := time.Now().Add(budget)
		var last error
		for time.Now().Before(deadline) {
			value, err := host.Ask(host.Cluster().VirtualRef(kind, name), "read", min(askTimeout, time.Until(deadline))).Result()
			if err == nil {
				var reply acceptanceLoadReply
				data, ok := value.([]byte)
				require.True(t, ok, "kind=%s name=%s response=%T", kind, name, value)
				require.NoError(t, json.Unmarshal(data, &reply))
				require.Empty(t, reply.Error)
				return reply
			}
			last = err
			t.Logf("multiregion read kind=%s name=%s elapsed=%s error=%v", kind, name, budget-time.Until(deadline), err)
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("kind=%s name=%s read budget=%s error=%v", kind, name, budget, last)
		return acceptanceLoadReply{}
	}
	for region, host := range hosts {
		for home := range hosts {
			if region == home {
				continue
			}
			name := "sentinel-" + regions[home]
			reply := readActor(host, "worker", name, 60*time.Second)
			require.Equal(t, (acceptanceLoadState{}).next(name), reply.State)
			report.CrossRegionReads++
		}
	}
	var mu sync.Mutex
	phase := &multiRegionPhase{Name: "all_regions"}
	phases := []*multiRegionPhase{phase}
	phaseStarted := time.Now()
	beginPhase := func(name string) {
		mu.Lock()
		phase.Seconds = time.Since(phaseStarted).Seconds()
		phase = &multiRegionPhase{Name: name}
		phases = append(phases, phase)
		phaseStarted = time.Now()
		mu.Unlock()
	}
	var records []multiRegionRecord
	var lastErrors [3]string
	failures := make(chan error, 3)
	stop := make(chan struct{})
	var group sync.WaitGroup
	var stopOnce sync.Once
	stopWorkers := func() { stopOnce.Do(func() { close(stop) }); group.Wait() }
	t.Cleanup(stopWorkers)
	defer func() {
		stopWorkers()
		if phase.Seconds == 0 {
			phase.Seconds = time.Since(phaseStarted).Seconds()
		}
		for _, p := range phases {
			report.Phases = append(report.Phases, *p)
		}
	}()
	for region, host := range hosts {
		group.Go(func() {
			for seq := 0; ; seq++ {
				select {
				case <-stop:
					return
				default:
				}
				name := fmt.Sprintf("region-%d-operation-%d", region, seq)
				mu.Lock()
				p := phase
				p.Regions[region].Attempts++
				mu.Unlock()
				record := multiRegionRecord{Name: name, Kind: kinds[region]}
				// 每个身份只写一次；未知结果保留至最终核对，不重发或用去重掩盖重复执行。
				value, err := host.Ask(host.Cluster().VirtualRef(kinds[region], name), "write:"+name, askTimeout).Result()
				if err == nil {
					var reply acceptanceLoadReply
					data, ok := value.([]byte)
					if !ok || json.Unmarshal(data, &reply) != nil {
						failures <- fmt.Errorf("region %d invalid actor response %T", region, value)
						return
					}
					if reply.Error == "" {
						if reply.State != (acceptanceLoadState{}).next(name) {
							failures <- fmt.Errorf("region %d invalid actor state: %+v", region, reply.State)
							return
						}
						record.ActorAcked = true
					}
				}
				store := host.Cluster().Store("multiregion")
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				revision, kvErr := store.Create(ctx, name, []byte("created:"+name))
				cancel()
				if kvErr == nil {
					record.KVCreated = true
					ctx, cancel = context.WithTimeout(context.Background(), 4*time.Second)
					_, kvErr = store.CompareAndSwap(ctx, name, revision, []byte("updated:"+name))
					cancel()
					record.KVAcked = kvErr == nil
				}
				mu.Lock()
				if record.ActorAcked {
					p.Regions[region].ActorAcked++
				} else {
					p.Regions[region].Unknown++
				}
				if record.KVAcked {
					p.Regions[region].KVAcked++
				} else {
					p.Regions[region].Unknown++
				}
				lastErrors[region] = fmt.Sprintf("actor=%v kv=%v", err, kvErr)
				records = append(records, record)
				mu.Unlock()
				select {
				case <-stop:
					return
				case <-time.After(time.Second):
				}
			}
		})
	}
	checkFailure := func() {
		select {
		case err := <-failures:
			t.Fatal(err)
		default:
		}
	}
	finishPhase := func(healthy ...int) {
		mu.Lock()
		p := phase
		mu.Unlock()
		deadline := time.Now().Add(90 * time.Second)
		for {
			checkFailure()
			mu.Lock()
			progress := true
			for _, i := range healthy {
				progress = progress && p.Regions[i].ActorAcked > 0 && p.Regions[i].KVAcked > 0
			}
			counts, errors := p.Regions, lastErrors
			mu.Unlock()
			if progress {
				break
			}
			require.True(t, time.Now().Before(deadline), "phase=%s counts=%+v errors=%v", p.Name, counts, errors)
			time.Sleep(100 * time.Millisecond)
		}
		mu.Lock()
		t.Logf("multiregion phase=%s counts=%+v errors=%v", p.Name, p.Regions, lastErrors)
		mu.Unlock()
	}
	finishPhase(0, 1, 2)
	// 隔离当前 Leader 所在的整个地域，同时保留该地域内部的业务与协调连接。
	old := n.leader(t, 1, 2, 3)
	isolated := int(old - 1)
	report.IsolatedRegion = isolated
	setNetwork(isolated)
	beginPhase("region_partition")
	// Probe 不需要多数派；用新的远程引用证明隔离地域内部仍可通信。
	localCoordinator, err := NewRef(members[old], "/@coordination")
	require.NoError(t, err)
	heartbeat, err := hosts[isolated].Probe(localCoordinator, 3*time.Second).Result()
	require.NoError(t, err)
	require.True(t, heartbeat.Available)
	report.IntraregionChecks++
	var healthy []int
	for i := range hosts {
		if i != isolated {
			healthy = append(healthy, i)
		}
	}
	finishPhase(healthy...)
	// 已提交的原地域状态必须在多数派自动接管，且取得新归属代次。
	sentinelName := "sentinel-" + regions[isolated]
	caller := hosts[healthy[0]]
	restored := readActor(caller, kinds[isolated], sentinelName, 120*time.Second)
	require.Equal(t, (acceptanceLoadState{}).next(sentinelName), restored.State)
	after, err := caller.lookupVirtualActorOwnership(kinds[isolated], sentinelName, 6*time.Second).Result()
	require.NoError(t, err)
	require.NotEqual(t, sentinels[isolated].OwnerAddress, after.OwnerAddress)
	require.Greater(t, after.Generation, sentinels[isolated].Generation)
	report.Takeovers++
	// 接管后的同一身份继续写入；回迁必须携带这次新状态，不能只恢复故障前的副本。
	continued := "takeover-" + regions[isolated]
	value, err := caller.Ask(caller.Cluster().VirtualRef("worker", sentinelName), "write:"+continued, askTimeout).Result()
	require.NoError(t, err)
	var continuation acceptanceLoadReply
	require.NoError(t, json.Unmarshal(value.([]byte), &continuation))
	require.Empty(t, continuation.Error)
	expectedSentinel := (acceptanceLoadState{}).next(sentinelName).next(continued)
	require.Equal(t, expectedSentinel, continuation.State)
	report.ContinuedWrites++
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_, err = hosts[isolated].Cluster().Store("multiregion").Create(ctx, "minority-forbidden", []byte("forbidden"))
	cancel()
	require.Error(t, err, "少数地域不能确认写入")
	report.MinorityRejections++
	ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
	_, err = hosts[isolated].Cluster().Store("multiregion").Get(ctx, "minority-forbidden")
	cancel()
	require.Error(t, err, "少数地域不能返回本地状态冒充一致性读取")
	report.MinorityRejections++
	setNetwork(-1)
	beginPhase("region_recovery")
	finishPhase(0, 1, 2)
	// 原地域重新开放后通过相同身份亲和策略回迁，不手工撤销归属或重放写入。
	deadline := time.Now().Add(120 * time.Second)
	for {
		current, lookupErr := caller.lookupVirtualActorOwnership("worker", sentinelName, 6*time.Second).Result()
		if lookupErr == nil && current.OwnerAddress == sentinels[isolated].OwnerAddress && current.Generation > after.Generation {
			break
		}
		require.True(t, time.Now().Before(deadline), "回迁未完成 ownership=%+v error=%v", current, lookupErr)
		time.Sleep(500 * time.Millisecond)
	}
	for _, host := range hosts {
		reply := readActor(host, "worker", sentinelName, 60*time.Second)
		require.Equal(t, expectedSentinel, reply.State)
	}
	report.Failbacks++
	// 回迁后从另一个地域入口续写，所有入口须观察到相同的新版本。
	continued = "failback-" + regions[isolated]
	value, err = hosts[healthy[1]].Ask(hosts[healthy[1]].Cluster().VirtualRef("worker", sentinelName), "write:"+continued, askTimeout).Result()
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(value.([]byte), &continuation))
	require.Empty(t, continuation.Error)
	expectedSentinel = expectedSentinel.next(continued)
	require.Equal(t, expectedSentinel, continuation.State)
	report.ContinuedWrites++
	for _, host := range hosts {
		reply := readActor(host, "worker", sentinelName, 60*time.Second)
		require.Equal(t, expectedSentinel, reply.State)
	}
	// 停止同一地域的协调副本，业务负载继续；恢复必须使用原 WAL，不重新创建存储。
	require.NoError(t, n.systems[old].Stop(5*time.Second))
	beginPhase("coordinator_restart")
	finishPhase(healthy...)
	coordinator(old, false)
	report.Restarts++
	beginPhase("coordinator_recovery")
	finishPhase(0, 1, 2)
	stopWorkers()
	phase.Seconds = time.Since(phaseStarted).Seconds()
	checkFailure()
	setNetwork(-1)
	require.Greater(t, report.RejectedConnections, 0, "隔离规则必须实际拒绝跨地域连接")
	if delay > 0 {
		require.Greater(t, report.DelayedFrames, 0, "业务必须实际经过延迟路径")
	}
	// 最终只读取，不重放未知写入；所有确认成功的记录必须保留，未知操作至多执行一次。
	var verifiedIndex uint64
	for i, record := range records {
		host := hosts[i%3]
		reply := readActor(host, record.Kind, record.Name, 60*time.Second)
		expected := (acceptanceLoadState{}).next(record.Name)
		if record.ActorAcked {
			require.Equal(t, expected, reply.State)
		} else {
			require.True(t, reply.State == (acceptanceLoadState{}) || reply.State == expected)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		kv, err := host.Cluster().Store("multiregion").Get(ctx, record.Name)
		cancel()
		require.NoError(t, err)
		if record.KVCreated {
			require.True(t, kv.Exists)
		}
		if record.KVAcked {
			require.Equal(t, "updated:"+record.Name, string(kv.Value))
		}
		verifiedIndex = max(verifiedIndex, kv.Revision.Index)
		if kv.Exists {
			require.True(t, string(kv.Value) == "created:"+record.Name || record.KVCreated && string(kv.Value) == "updated:"+record.Name)
			report.KVRecords++
		}
		report.Audited++
	}
	n.committed(t, verifiedIndex, old)
	ctx, cancel = context.WithTimeout(context.Background(), 6*time.Second)
	forbidden, err := hosts[healthy[0]].Cluster().Store("multiregion").Get(ctx, "minority-forbidden")
	cancel()
	require.NoError(t, err)
	require.False(t, forbidden.Exists, "完全隔离期间的少数派写入不能在恢复后出现")
}
