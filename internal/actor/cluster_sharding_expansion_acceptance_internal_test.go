package actor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/stretchr/testify/require"
)

type expansionSeries struct {
	Shard     int    `json:"shard"`
	Kind      string `json:"kind"`
	Attempted int    `json:"attempted"`
	storageMixSeries
	MaxGap float64 `json:"max_confirmation_gap_seconds"`
}
type expansionPhase struct {
	Name    string             `json:"name"`
	Started float64            `json:"started_seconds"`
	Seconds float64            `json:"seconds"`
	Series  []*expansionSeries `json:"series"`
}
type expansionResource struct {
	Seconds    float64 `json:"seconds"`
	Phase      string  `json:"phase"`
	Heap       uint64  `json:"heap_alloc_bytes"`
	Goroutines int     `json:"goroutines"`
	WAL        int64   `json:"wal_bytes"`
	InFlight   int     `json:"in_flight"`
	Peak       int     `json:"peak_in_flight"`
	Queued     *int    `json:"queued_operations"`
	Pending    *int    `json:"pending_executions"`
	Observed   int     `json:"observed_replicas"`
	Expected   int     `json:"expected_replicas"`
}
type expansionAction struct {
	Name    string  `json:"name"`
	Shard   int     `json:"shard"`
	Seconds float64 `json:"seconds"`
	Outcome string  `json:"outcome"`
	Phase   string  `json:"phase"`
}
type expansionReport struct {
	Duration       float64             `json:"duration_seconds"`
	Requested      int                 `json:"requested_seconds"`
	Shards         int                 `json:"shards"`
	Actors         int                 `json:"actors"`
	Interval       int                 `json:"rate_interval_ms"`
	ValueBytes     int                 `json:"value_bytes"`
	StateBytes     int                 `json:"state_padding_bytes"`
	Phases         []*expansionPhase   `json:"phases"`
	Resources      []expansionResource `json:"resources"`
	Actions        []expansionAction   `json:"actions"`
	Restarts       int                 `json:"restarts"`
	Replacements   int                 `json:"completed_replacements"`
	Drained        int                 `json:"drained_hosts"`
	Cold           bool                `json:"cold_client_verified"`
	AuditedRecords int                 `json:"audited_records"`
	AuditedActors  int                 `json:"audited_actors"`
}

// TestClusterAcceptance_ShardingExpansion 持续业务期间接纳未预声明地域的新副本并退役原节点。
// 管理与业务写入均只发送一次；未知结果仅通过读取恢复，资源是同进程自然采样。
func TestClusterAcceptance_ShardingExpansion(t *testing.T) {
	if os.Getenv("VIVID_SHARDING_EXPANSION_ACCEPTANCE") != "1" {
		t.Skip("通过 scripts/validate.ps1 -Mode ShardingExpansion 显式运行")
	}
	report := expansionReport{Requested: storageMixInteger(t, "VIVID_SHARDING_EXPANSION_SECONDS", 60, 15, 1800), Shards: 2, Actors: 4, Interval: 40, ValueBytes: 4096, StateBytes: 1024}
	var mu sync.Mutex
	var group sync.WaitGroup
	stop := make(chan struct{})
	var stopOnce sync.Once
	stopWorkers := func() { stopOnce.Do(func() { close(stop) }); group.Wait() }
	// 后登记的清理先执行，先停工作者再关闭系统与TCP代理。
	started := time.Now()
	defer func() {
		stopWorkers()
		report.Duration = time.Since(started).Seconds()
		data, err := json.Marshal(report)
		require.NoError(t, err)
		t.Logf("VIVID_SHARDING_EXPANSION_REPORT %s", data)
	}()
	n := newRaftRuntimeConfigurationAnchored(t, false, nil, clusterstore.RaftConfig{GroupID: "sharding-expansion", Voters: []uint64{1, 2}}, true)
	members := map[uint64]string{1: n.refs[1].GetAddress(), 2: n.refs[2].GetAddress()}
	addresses := map[uint64]string{1: members[1], 2: members[2], 4: admissionSystemAddress(t), 5: admissionSystemAddress(t)}
	directories := map[uint64]string{}
	bootstraps := map[uint64]*vivid.CoordinationBootstrap{}
	for _, id := range []uint64{1, 2, 4, 5} {
		directories[id] = t.TempDir()
	}
	for _, id := range []uint64{1, 2} {
		require.NoError(t, n.systems[id].Stop(5*time.Second))
	}
	declaration := vivid.ClusterShardingOptions{Shards: []vivid.ClusterShardOptions{{Voters: []uint64{1}, MinDataCenters: 1}, {Voters: []uint64{2}, MinDataCenters: 1}}, DataCenters: map[uint64]string{1: "east", 2: "west"}}
	startReplica := func(id uint64, create bool) {
		local := declaration
		local.NodeID, local.Path, local.Create = id, directories[id], create
		if bootstraps[id] != nil {
			local.Bootstraps = map[uint32]*vivid.CoordinationBootstrap{uint32(id - 4): bootstraps[id]}
		}
		backend := addresses[id]
		dataCenter := declaration.DataCenters[id]
		if id >= 4 {
			dataCenter = fmt.Sprintf("new-region-%d", id-4)
		}
		if id <= 2 {
			backend = n.backends[id]
		}
		s := NewSystem(vivid.WithActorSystemRemoting(backend, addresses[id]), vivid.WithActorSystemLogger(log.NewSilentLogger()),
			vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterName("sharding-expansion"), vivid.WithActorSystemClusterDataCenter(dataCenter), vivid.WithActorSystemClusterCoordinationMembers(members), vivid.WithActorSystemClusterSharding(local), vivid.WithActorSystemClusterBootstrap(true), vivid.WithActorSystemClusterLaunchDelay(0), vivid.WithActorSystemClusterGossipInterval(50*time.Millisecond), vivid.WithActorSystemClusterGracefulShutdownTimeout(50*time.Millisecond)))
		delete(n.systems, id)
		require.NoError(t, s.Start())
		n.systems[id] = s
	}
	startReplica(1, true)
	startReplica(2, true)
	options := virtualClusterTestOptions{GroupID: "sharding-expansion", Members: members, Timeout: 2 * time.Second, HeartbeatInterval: 200 * time.Millisecond, FailureTimeout: 2 * time.Second}
	provider := virtualActorTestFactory(func(string, string) vivid.Actor {
		return &shardingMixActor{padding: strings.Repeat("s", report.StateBytes)}
	})
	business := func(id uint64, host bool, seed string) *System {
		return newRemoteControlSystemAt(t, n, id, nil, func(s *System) {
			testVirtualRoutingOption(options)(s.options)
			vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterSharding(declaration), vivid.WithActorSystemClusterGossipInterval(50*time.Millisecond))(s.options)
			if seed != "" {
				vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterSeeds(seed))(s.options)
			}
			s.options.RemotingCodec = acceptanceLoadCodec{}
			if host {
				s.options.VirtualActors = map[string]vivid.VirtualActorRegistration{"worker": virtualRegistrationForTest("worker", provider)}
			}
			s.virtualCoordinator.clusterError = s.initializeVirtualCluster()
			s.cluster.storeError = s.cluster.initializeStore()
			require.NoError(t, s.virtualCoordinator.clusterError)
			require.NoError(t, s.cluster.storeError)
		})
	}
	host, caller := business(6, true, ""), business(8, false, "")
	waitPlacementMembers(t, caller, host.Ref().GetAddress())
	admin := func(id uint64, shard int) *ClusterManagement {
		a, err := NewClusterManagement(n.systems[id])
		require.NoError(t, err)
		a, err = a.Shard(uint32(shard))
		require.NoError(t, err)
		return a
	}
	waitReadable := func(shard int) {
		require.Eventually(t, func() bool {
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			r, e := caller.cluster.stores[shard].call(ctx, clusterstore.RaftControlGet, clusterstore.Command{}, "expansion-ready")
			return e == nil && r.Record().Err == nil
		}, 10*time.Second, 20*time.Millisecond)
	}
	for shard := range 2 {
		waitReadable(shard)
		require.NoError(t, host.virtualShards[shard].cluster.client.session.ensure(context.Background()))
	}
	names := make([]string, 4)
	keys := make([]string, 4)
	for shard := range 2 {
		for i, found := 0, 0; found < 2; i++ {
			name := fmt.Sprintf("actor-%d", i)
			if int(logicalShard(2, "actor", "worker", name)) == shard {
				names[shard*2+found] = name
				found++
			}
		}
		for i, found := 0, 0; found < 2; i++ {
			key := fmt.Sprintf("key-%d", i)
			if int(logicalShard(2, "store", "expansion", key)) == shard {
				keys[shard*2+found] = key
				found++
			}
		}
	}
	request := func(system *System, i int, message string) (acceptanceLoadReply, error) {
		var reply acceptanceLoadReply
		v, e := system.Ask(system.Cluster().VirtualRef("worker", names[i]), message, 3*time.Second).Result()
		if e != nil {
			return reply, e
		}
		data, ok := v.([]byte)
		if !ok {
			return reply, fmt.Errorf("unexpected response %T", v)
		}
		e = json.Unmarshal(data, &reply)
		if e == nil && reply.Error != "" {
			e = fmt.Errorf("state save: %s", reply.Error)
		}
		return reply, e
	}
	states := make([]acceptanceLoadState, 4)
	type sharedModel struct {
		value, pending []byte
		revision       vivid.ClusterStoreRevision
	}
	shared := make([]sharedModel, 4)
	store := caller.Cluster().Store("expansion")
	for i := range 4 {
		r, e := request(caller, i, "write:initial")
		require.NoError(t, e)
		states[i] = (acceptanceLoadState{}).next("initial")
		require.Equal(t, states[i], r.State)
		shared[i].value = bytes.Repeat([]byte{'0'}, report.ValueBytes)
		shared[i].revision, e = store.Create(context.Background(), keys[i], shared[i].value)
		require.NoError(t, e)
	}
	standby := business(7, true, host.Ref().GetAddress())
	waitPlacementMembers(t, caller, standby.Ref().GetAddress())
	for shard := range 2 {
		require.NoError(t, standby.virtualShards[shard].cluster.client.session.ensure(context.Background()))
	}
	t.Cleanup(stopWorkers)
	started = time.Now()
	inFlight, peak := 0, 0
	current := 0
	begin := func(name string) {
		mu.Lock()
		defer mu.Unlock()
		now := time.Since(started).Seconds()
		if len(report.Phases) > 0 {
			report.Phases[current].Seconds = now - report.Phases[current].Started
		}
		p := &expansionPhase{Name: name, Started: now}
		for shard := range 2 {
			for _, kind := range []string{"shared_store_write", "actor_state_save", "ownership_check"} {
				p.Series = append(p.Series, &expansionSeries{Shard: shard, Kind: kind})
			}
		}
		report.Phases = append(report.Phases, p)
		current = len(report.Phases) - 1
	}
	series := func(phase, shard int, kind string) *expansionSeries {
		for _, s := range report.Phases[phase].Series {
			if s.Shard == shard && s.Kind == kind {
				return s
			}
		}
		panic("missing operation series")
	}
	failures := make(chan error, 8)
	pending := make([]*acceptanceLoadState, 4)
	begin("baseline")
	for lane := range 8 {
		group.Go(func() {
			kind, shard := "actor_state_save", lane/2
			if lane >= 4 {
				shard = (lane - 4) / 2
				kind = "shared_store_write"
				if lane%2 == 1 {
					kind = "ownership_check"
				}
			}
			lastConfirmed := time.Now()
			sequence := 0
			for {
				select {
				case <-stop:
					return
				case <-time.After(time.Duration(report.Interval) * time.Millisecond):
				}
				mu.Lock()
				phase := current
				mu.Unlock()
				if kind == "actor_state_save" && pending[lane] != nil {
					r, e := request(caller, lane, "read")
					if e != nil {
						continue
					}
					if r.State != states[lane] && r.State != *pending[lane] {
						failures <- fmt.Errorf("actor %d uncertain state mismatch", lane)
						return
					}
					states[lane], pending[lane] = r.State, nil
					mu.Lock()
					series(phase, shard, kind).ReadChecks++
					mu.Unlock()
					continue
				}
				if kind == "shared_store_write" {
					unresolved := false
					for i := shard * 2; i < shard*2+2; i++ {
						m := &shared[i]
						if m.pending == nil {
							continue
						}
						r, e := store.Get(context.Background(), keys[i])
						if e != nil {
							unresolved = true
							continue
						}
						if !r.Exists || !bytes.Equal(r.Value, m.value) && !bytes.Equal(r.Value, m.pending) {
							failures <- fmt.Errorf("record %d uncertain value mismatch", i)
							return
						}
						m.value, m.revision, m.pending = r.Value, r.Revision, nil
						mu.Lock()
						series(phase, shard, kind).ReadChecks++
						mu.Unlock()
					}
					if unresolved {
						continue
					}
				}
				mu.Lock()
				phase = current
				series(phase, shard, kind).Attempted++
				inFlight++
				peak = max(peak, inFlight)
				mu.Unlock()
				opStart := time.Now()
				sequence++
				var e error
				switch kind {
				case "actor_state_save":
					id := fmt.Sprintf("lane%d/%d", lane, sequence)
					next := states[lane].next(id)
					r, err := request(caller, lane, "write:"+id)
					e = err
					if e == nil {
						if r.State != next {
							failures <- fmt.Errorf("actor %d acknowledgement mismatch", lane)
							return
						}
						states[lane] = next
					} else {
						pending[lane] = &next
					}
				case "shared_store_write":
					i := shard*2 + sequence%2
					m := &shared[i]
					v := bytes.Repeat([]byte{'x'}, report.ValueBytes)
					copy(v, fmt.Sprintf("%d/%d/", lane, sequence))
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					revision, err := store.CompareAndSwap(ctx, keys[i], m.revision, v)
					cancel()
					e = err
					if e == nil {
						m.value, m.revision = v, revision
					} else {
						m.pending = v
					}
				case "ownership_check":
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					client := caller.virtualShards[shard].cluster.client
					ownership, exists, err := client.lookup(ctx, virtualKey{"worker", names[shard*2]})
					e = err
					if e == nil && !exists {
						e = fmt.Errorf("ownership temporarily absent")
					}
					if e == nil {
						e = client.validate(ctx, ownership)
					}
					cancel()
				}
				mu.Lock()
				s := series(phase, shard, kind)
				s.Samples = append(s.Samples, time.Since(opStart).Nanoseconds())
				inFlight--
				if e == nil {
					s.Confirmed++
					s.MaxGap = max(s.MaxGap, time.Since(lastConfirmed).Seconds())
					lastConfirmed = time.Now()
				} else if kind == "ownership_check" {
					s.Failed++
				} else if kind == "actor_state_save" {
					s.Unknown++
				} else {
					s.writeFailure(e)
				}
				mu.Unlock()
			}
		})
	}
	checkErrors := func() {
		select {
		case e := <-failures:
			t.Fatal(e)
		default:
		}
	}
	sample := func() {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		mu.Lock()
		r := expansionResource{Seconds: time.Since(started).Seconds(), Phase: report.Phases[current].Name, Heap: m.HeapAlloc, Goroutines: runtime.NumGoroutine(), InFlight: inFlight, Peak: peak, Expected: 2}
		mu.Unlock()
		for _, dir := range directories {
			_ = filepath.WalkDir(dir, func(path string, entry os.DirEntry, e error) error {
				if e != nil || entry.IsDir() || !strings.HasSuffix(path, ".wal") {
					return nil
				}
				info, e := entry.Info()
				if e == nil {
					r.WAL += info.Size()
				}
				return nil
			})
		}
		for shard := range 2 {
			id := uint64(shard + 1)
			if report.Replacements > shard {
				id = uint64(shard + 4)
			}
			if n.systems[id] == nil || n.systems[id].requestsStopped() {
				continue
			}
			v, e := admin(id, shard).Observe(300 * time.Millisecond).Result()
			if e == nil && v.Error == "" {
				r.Observed++
				if r.Queued == nil {
					r.Queued = new(int)
					r.Pending = new(int)
				}
				*r.Queued += v.QueuedOperations
				*r.Pending += v.PendingExecutions
			} else {
				r.Queued, r.Pending = nil, nil
			}
		}
		if r.Observed != r.Expected {
			r.Queued, r.Pending = nil, nil
		}
		report.Resources = append(report.Resources, r)
	}
	hold := func() {
		began := time.Now()
		require.Eventually(t, func() bool {
			checkErrors()
			mu.Lock()
			ready := true
			for _, s := range report.Phases[current].Series {
				ready = ready && s.Attempted > 0 && s.Confirmed > 0
			}
			mu.Unlock()
			return ready && time.Since(began) >= 500*time.Millisecond
		}, 12*time.Second, 40*time.Millisecond, "各阶段两片三类请求均须有新确认")
		sample()
	}
	action := func(name string, shard int, fn func() error, reconcile ...func() bool) {
		began := time.Now()
		e := fn()
		outcome := "confirmed"
		if e != nil {
			outcome = "failed"
			if errors.Is(e, vivid.ErrorCoordinationOutcomeUnknown) || errors.Is(e, vivid.ErrorFutureTimeout) || errors.Is(e, context.DeadlineExceeded) {
				outcome = "unknown"
				if len(reconcile) > 0 {
					require.Eventually(t, reconcile[0], 12*time.Second, 40*time.Millisecond, "未知管理请求只能只读恢复")
					outcome = "unknown_reconciled"
					e = nil
				}
			}
		}
		mu.Lock()
		phase := report.Phases[current].Name
		mu.Unlock()
		report.Actions = append(report.Actions, expansionAction{Name: name, Shard: shard, Seconds: time.Since(began).Seconds(), Outcome: outcome, Phase: phase})
		require.NoError(t, e)
	}
	hold()
	for shard := range 2 {
		id, old := uint64(shard+4), uint64(shard+1)
		var prepared clusterstore.CoordinationLearnerPreparation
		action("prepare", shard, func() error {
			var e error
			prepared, e = admin(old, shard).PrepareNode(clusterstore.CoordinationLearnerRequest{ID: id, Address: addresses[id], DataCenter: fmt.Sprintf("new-region-%d", shard)}).Result()
			return e
		}, func() bool {
			value, e := admin(old, shard).Node(id, time.Second).Result()
			if e != nil || value.Phase != clusterstore.CoordinationLearnerReserved {
				return false
			}
			prepared = value
			return true
		})
		bootstraps[id] = prepared.Bootstrap
		require.NotNil(t, prepared.Bootstrap)
		action("declare_replacement", shard, func() error {
			_, e := admin(old, shard).ReplaceMember(vivid.CoordinationMemberReplacement{OldID: old, LearnerID: id}).Result()
			return e
		}, func() bool {
			c, e := admin(old, shard).Configuration(time.Second).Result()
			return e == nil && c.Replacement != nil && c.Replacement.OldID == old && c.Replacement.LearnerID == id
		})
		if shard == 0 {
			begin("replacement_declared")
			hold()
			action("restart_source", shard, func() error {
				if e := n.systems[old].Stop(5 * time.Second); e != nil {
					return e
				}
				startReplica(old, false)
				report.Restarts++
				return nil
			})
			waitReadable(shard)
			c, e := admin(old, shard).Configuration(time.Second).Result()
			require.NoError(t, e)
			require.NotNil(t, c.Replacement)
			require.Equal(t, id, c.Replacement.LearnerID)
			begin("source_restarted")
			hold()
		}
		startReplica(id, true)
		action("add", shard, func() error { _, e := admin(old, shard).AddNode(id, 5*time.Second).Result(); return e }, func() bool {
			c, e := admin(id, shard).Configuration(time.Second).Result()
			return e == nil && (slices.Contains(c.Stable.Learners, id) || slices.Contains(c.Stable.Voters, id))
		})
		require.Eventually(t, func() bool {
			c, e := admin(id, shard).Configuration(time.Second).Result()
			return e == nil && slices.Equal(c.Stable.Voters, []uint64{id}) && c.Pending == nil && c.Replacement != nil && c.Replacement.Phase == vivid.CoordinationReplacementCompleted
		}, 12*time.Second, 20*time.Millisecond, "已提交意图须自动完成替换")
		report.Replacements++
		require.NoError(t, n.systems[old].Stop(5*time.Second))
		delete(n.systems, old)
	}
	begin("replicas_replaced")
	hold()
	// 主动排空旧宿主，不将保存状态等同于仍持有执行授权。
	oldOwners := make([]vivid.VirtualActorOwnership, 4)
	for i, name := range names {
		var e error
		oldOwners[i], e = caller.lookupVirtualActorOwnership("worker", name).Result()
		require.NoError(t, e)
	}
	action("drain_host", -1, func() error { return host.drainVirtualActors(10 * time.Second) })
	report.Drained++
	begin("host_drained")
	hold()
	for i, name := range names {
		require.Eventually(t, func() bool {
			o, e := caller.lookupVirtualActorOwnership("worker", name).Result()
			return e == nil && o.OwnerAddress == standby.Ref().GetAddress() && (oldOwners[i].OwnerAddress != host.Ref().GetAddress() || o.Generation > oldOwners[i].Generation)
		}, 8*time.Second, 20*time.Millisecond)
	}
	for shard := range 2 {
		id := uint64(shard + 4)
		action("restart_target", shard, func() error {
			if e := n.systems[id].Stop(5 * time.Second); e != nil {
				return e
			}
			startReplica(id, false)
			report.Restarts++
			return nil
		})
		waitReadable(shard)
	}
	begin("replicas_restarted")
	hold()
	// 原目录的两个副本已退出，新调用方通过存活Gossip入口发现当前副本，不手工注入新路由。
	cold := business(9, false, standby.Ref().GetAddress())
	waitPlacementMembers(t, cold, standby.Ref().GetAddress())
	for i := range 4 {
		var lastErr error
		require.Eventually(t, func() bool {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			r, e := cold.Cluster().Store("expansion").Get(ctx, keys[i])
			lastErr = e
			return e == nil && r.Exists
		}, 10*time.Second, 40*time.Millisecond, "新调用方须发现新副本：key=%s lastError=%v", keys[i], &lastErr)
	}
	report.Cold = true
	begin("steady")
	hold()
	for time.Since(started) < time.Duration(report.Requested)*time.Second {
		checkErrors()
		sample()
		time.Sleep(250 * time.Millisecond)
	}
	stopWorkers()
	checkErrors()
	mu.Lock()
	report.Phases[current].Seconds = time.Since(started).Seconds() - report.Phases[current].Started
	mu.Unlock()
	// 工作者退出后只读核对所有待定结果，再逐身份审计完整状态链与版本。
	for i := range 4 {
		require.Eventually(t, func() bool {
			r, e := request(caller, i, "read")
			if e != nil {
				return false
			}
			require.True(t, r.State == states[i] || pending[i] != nil && r.State == *pending[i])
			states[i], pending[i] = r.State, nil
			return true
		}, 10*time.Second, 20*time.Millisecond)
		r, e := request(caller, i, "read")
		require.NoError(t, e)
		require.Equal(t, states[i], r.State)
		report.AuditedActors++
		m := &shared[i]
		record, e := store.Get(context.Background(), keys[i])
		require.NoError(t, e)
		require.True(t, record.Exists)
		if m.pending != nil {
			require.True(t, bytes.Equal(record.Value, m.value) || bytes.Equal(record.Value, m.pending))
			m.value, m.revision, m.pending = record.Value, record.Revision, nil
		}
		require.Equal(t, m.value, record.Value)
		require.Equal(t, m.revision, record.Revision)
		report.AuditedRecords++
	}
	sample()
}
