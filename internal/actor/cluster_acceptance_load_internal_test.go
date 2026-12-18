package actor

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math/rand"
	"os"
	"runtime"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

// 每个身份只有一个写入者，checksum 串联所有操作，不用业务去重掩盖重复投递。
type acceptanceLoadState struct {
	Count    uint64 `json:"count"`
	Last     string `json:"last"`
	Checksum uint64 `json:"checksum"`
}

func (s acceptanceLoadState) next(id string) acceptanceLoadState {
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "%d/%d/%s", s.Count, s.Checksum, id)
	return acceptanceLoadState{Count: s.Count + 1, Last: id, Checksum: h.Sum64()}
}

type acceptanceLoadReply struct {
	State acceptanceLoadState `json:"state"`
	Error string              `json:"error,omitempty"`
}

// 夹具默认只注册框架消息，业务线协议使用标准 string 和 []byte。
type acceptanceLoadCodec struct{}

func (acceptanceLoadCodec) Encode(w *vivid.Writer, message any) error {
	switch value := message.(type) {
	case string:
		return w.Write(uint8(1), value).Err()
	case []byte:
		return w.Write(uint8(2), value).Err()
	default:
		return fmt.Errorf("unsupported load message %T", message)
	}
}

func (acceptanceLoadCodec) Decode(r *vivid.Reader) (any, error) {
	var kind uint8
	if err := r.Read(&kind); err != nil {
		return nil, err
	}
	switch kind {
	case 1:
		var value string
		err := r.Read(&value)
		return value, err
	case 2:
		var value []byte
		err := r.Read(&value)
		return value, err
	default:
		return nil, fmt.Errorf("invalid load message kind %d", kind)
	}
}

func acceptanceLoadSystem(t *testing.T, n *raftRuntimeNetwork, id uint64, options virtualClusterTestOptions, provider virtualTestFactory) *System {
	t.Helper()
	// 与 newFailoverSystem 使用相同 TCP 故障代理；业务 Codec 必须在启动前安装。
	return newRemoteControlSystemAt(t, n, id, nil, func(s *System) {
		testVirtualRoutingOption(options)(s.options)
		vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterGossipInterval(50 * time.Millisecond))(s.options)
		s.options.RemotingCodec = acceptanceLoadCodec{}
		if provider != nil {
			s.options.VirtualActors = map[string]vivid.VirtualActorRegistration{"worker": virtualRegistrationForTest("worker", provider)}
		}
		s.virtualCoordinator.clusterError = s.initializeVirtualCluster()
	})
}

func restartAcceptanceLoadCoordinator(t *testing.T, n *raftRuntimeNetwork, members map[uint64]string, id uint64) {
	t.Helper()
	o := coordinationTestConfig{GroupID: "runtime", NodeID: id, Members: members, Path: n.paths[id], HeartbeatInterval: 20 * time.Millisecond, ElectionMin: time.Second, ElectionMax: 2 * time.Second}
	// 网络夹具统一清理当前系统，避免逐次 Cleanup 闭包保留已经停止的旧节点。
	n.systems[id] = NewSystem(vivid.WithActorSystemLogger(&loggerProbe{}),
		vivid.WithActorSystemRemoting(n.backends[id], members[id]), testCoordinationOption(o),
		vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterSeeds(members[id%3+1]), vivid.WithActorSystemClusterGossipInterval(50*time.Millisecond)))
	require.NoError(t, n.systems[id].Start())
	// 本地引用缓存绑定旧邮箱；重建后使用本次实例的协调引用查询状态。
	n.refs[id] = n.systems[id].coordinationRef
	require.NoError(t, n.systems[id].clusterReady(3*time.Second).Wait())
}

func TestClusterAcceptanceLoad_CoordinatorRestartReleasesOldSystems(t *testing.T) {
	n, members := newFailoverNetwork(t)
	require.NoError(t, n.systems[3].Stop(3*time.Second))
	restartAcceptanceLoadCoordinator(t, n, members, 3)
	var retired []weak.Pointer[System]
	for range 6 {
		retired = append(retired, weak.Make(n.systems[3]))
		require.NoError(t, n.systems[3].Stop(3*time.Second))
		restartAcceptanceLoadCoordinator(t, n, members, 3)
		n.leader(t, 1, 2, 3)
	}
	require.Eventually(t, func() bool {
		runtime.GC()
		for _, previous := range retired {
			if previous.Value() != nil {
				return false
			}
		}
		return true
	}, 3*time.Second, 20*time.Millisecond, "重启前的系统应可回收，不能被清理登记或旧引用永久保留")
}

type acceptanceLoadActor struct {
	state acceptanceLoadState
	save  vivid.VirtualStateSaver
}

var _ vivid.StatefulVirtualActor = (*acceptanceLoadActor)(nil)

func (a *acceptanceLoadActor) OnRestoreVirtualState(data []byte, save vivid.VirtualStateSaver) error {
	a.save = save
	if len(data) != 0 {
		return json.Unmarshal(data, &a.state)
	}
	return nil
}

func (a *acceptanceLoadActor) OnReceive(ctx vivid.ActorContext) {
	message, ok := ctx.Message().(string)
	if !ok {
		return
	}
	reply := acceptanceLoadReply{State: a.state}
	if strings.HasPrefix(message, "write:") {
		next := a.state.next(strings.TrimPrefix(message, "write:"))
		data, _ := json.Marshal(next)
		if err := a.save(data); err != nil {
			reply.Error = err.Error()
		} else {
			a.state, reply.State = next, next
		}
	} else if message != "read" {
		reply.Error = "protocol: unknown operation"
	}
	data, _ := json.Marshal(reply)
	ctx.Reply(data)
}

type acceptanceLoadCounts struct {
	Attempted    uint64 `json:"attempted"`
	Acked        uint64 `json:"acked"`
	Unknown      uint64 `json:"unknown"`
	ReadAttempts uint64 `json:"read_attempts"`
	ReadChecks   uint64 `json:"read_checks"`
	Failures     uint64 `json:"failures"`
}

type acceptanceLoadSample struct {
	ElapsedSeconds float64 `json:"elapsed_seconds"`
	Phase          string  `json:"phase"`
	Acked          uint64  `json:"acked"`
	ReadChecks     uint64  `json:"read_checks"`
	HeapAlloc      uint64  `json:"heap_alloc_bytes"`
	HeapObjects    uint64  `json:"heap_objects"`
	Goroutines     int     `json:"goroutines"`
	WALBytes       int64   `json:"wal_bytes"`
	AfterGC        bool    `json:"after_gc"`
}

type acceptanceLoadReport struct {
	DurationSeconds float64 `json:"duration_seconds"`
	Actors          int     `json:"actors"`
	Workers         int     `json:"workers"`
	Seed            int64   `json:"seed"`
	ElapsedSeconds  float64 `json:"elapsed_seconds"`
	acceptanceLoadCounts
	FaultCycles         int                             `json:"fault_cycles"`
	CoordinatorRestarts int                             `json:"coordinator_restarts"`
	Phases              map[string]acceptanceLoadCounts `json:"phases"`
	Samples             []acceptanceLoadSample          `json:"samples"`
	LastErrors          []string                        `json:"last_errors"`
	WALPaths            map[uint64]string               `json:"wal_paths"`
}

type acceptanceLoadMetrics struct {
	mu     sync.Mutex
	phase  string
	report acceptanceLoadReport
}

func (m *acceptanceLoadMetrics) add(phase string, change func(*acceptanceLoadCounts)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	change(&m.report.acceptanceLoadCounts)
	c := m.report.Phases[phase]
	change(&c)
	m.report.Phases[phase] = c
}

func (m *acceptanceLoadMetrics) current() (string, acceptanceLoadCounts) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.phase, m.report.acceptanceLoadCounts
}

func (m *acceptanceLoadMetrics) setPhase(phase string) acceptanceLoadCounts {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.phase = phase
	return m.report.acceptanceLoadCounts
}

func acceptanceLoadSettings(t *testing.T) (time.Duration, int, int, int64) {
	t.Helper()
	duration := 20 * time.Second
	if value := os.Getenv("VIVID_LOAD_ACCEPTANCE_DURATION"); value != "" {
		var err error
		duration, err = time.ParseDuration(value)
		require.NoError(t, err, "VIVID_LOAD_ACCEPTANCE_DURATION")
	}
	require.GreaterOrEqual(t, duration, 5*time.Second)
	require.LessOrEqual(t, duration, 30*time.Minute)
	integer := func(name string, fallback, minimum, maximum int) int {
		value := fallback
		if raw := os.Getenv(name); raw != "" {
			var err error
			value, err = strconv.Atoi(raw)
			require.NoError(t, err, name)
		}
		require.GreaterOrEqual(t, value, minimum, name)
		require.LessOrEqual(t, value, maximum, name)
		return value
	}
	actors := integer("VIVID_LOAD_ACCEPTANCE_ACTORS", 8, 2, 256)
	workers := integer("VIVID_LOAD_ACCEPTANCE_WORKERS", 2, 1, 16)
	require.LessOrEqual(t, workers, actors, "workers 必须不多于 actors")
	seed := int64(1)
	if raw := os.Getenv("VIVID_LOAD_ACCEPTANCE_SEED"); raw != "" {
		var err error
		seed, err = strconv.ParseInt(raw, 10, 64)
		require.NoError(t, err, "VIVID_LOAD_ACCEPTANCE_SEED")
	}
	return duration, actors, workers, seed
}

// TestClusterAcceptance_ContinuousLoad 在同一 TCP/WAL 集群持续推进模型，故障期间不暂停业务。
func TestClusterAcceptance_ContinuousLoad(t *testing.T) {
	duration, actorCount, workers, seed := acceptanceLoadSettings(t)
	n, members := newFailoverNetwork(t)
	t.Logf("continuous load WAL paths: %v", n.paths)
	options := virtualClusterTestOptions{GroupID: "runtime", Members: members, Timeout: time.Second, HeartbeatInterval: 150 * time.Millisecond, FailureTimeout: 750 * time.Millisecond}
	provider := virtualActorTestFactory(func(string, string) vivid.Actor { return new(acceptanceLoadActor) })
	hosts := []*System{acceptanceLoadSystem(t, n, 4, options, provider), acceptanceLoadSystem(t, n, 5, options, provider)}
	caller := acceptanceLoadSystem(t, n, 6, options, nil)
	for _, host := range hosts {
		require.NoError(t, host.virtualCoordinator.cluster.client.session.ensure(context.Background()))
	}
	waitPlacementMembers(t, caller, hosts[0].Ref().GetAddress(), hosts[1].Ref().GetAddress())
	metrics := &acceptanceLoadMetrics{phase: "baseline", report: acceptanceLoadReport{
		DurationSeconds: duration.Seconds(), Actors: actorCount, Workers: workers, Seed: seed,
		WALPaths: n.paths,
		Phases:   make(map[string]acceptanceLoadCounts), LastErrors: make([]string, workers),
	}}
	started := time.Now()
	defer func() {
		metrics.mu.Lock()
		metrics.report.ElapsedSeconds = time.Since(started).Seconds()
		data, err := json.Marshal(metrics.report)
		metrics.mu.Unlock()
		require.NoError(t, err)
		t.Logf("VIVID_LOAD_REPORT %s", data)
	}()
	type model struct {
		ref     vivid.ActorRef
		state   acceptanceLoadState
		pending *acceptanceLoadState
		read    bool
		seq     uint64
		acked   uint64
		checks  uint64
		ready   bool
	}
	models := make([]model, actorCount)
	var readyActors atomic.Int64
	for i := range models {
		models[i].ref = caller.Cluster().VirtualRef("worker", fmt.Sprintf("load-%d-%d", seed, i))
	}
	stop := make(chan struct{})
	failures := make(chan error, workers)
	var group sync.WaitGroup
	var stopOnce sync.Once
	stopWorkers := func() { stopOnce.Do(func() { close(stop) }); group.Wait() }
	t.Cleanup(stopWorkers)
	request := func(ref vivid.ActorRef, message string) (acceptanceLoadReply, error) {
		var reply acceptanceLoadReply
		value, err := caller.Ask(ref, message, 2*time.Second).Result()
		if err != nil {
			return reply, err
		}
		data, ok := value.([]byte)
		if !ok {
			return reply, fmt.Errorf("unexpected response %T", value)
		}
		err = json.Unmarshal(data, &reply)
		return reply, err
	}
	rememberFailure := func(worker, actor int, operation string, err error, reply acceptanceLoadReply) {
		metrics.mu.Lock()
		metrics.report.LastErrors[worker] = fmt.Sprintf("actor=%d operation=%s error=%v reply=%s", actor, operation, err, reply.Error)
		metrics.mu.Unlock()
	}
	for worker := 0; worker < workers; worker++ {
		worker := worker
		group.Go(func() {
			// 随机只改变独立身份的访问顺序；每个身份固定属于一个 worker。
			indices := make([]int, 0)
			for i := worker; i < actorCount; i += workers {
				indices = append(indices, i)
			}
			rng := rand.New(rand.NewSource(seed + int64(worker)))
			for {
				select {
				case <-stop:
					return
				default:
				}
				rng.Shuffle(len(indices), func(i, j int) { indices[i], indices[j] = indices[j], indices[i] })
				for _, i := range indices {
					select {
					case <-stop:
						return
					default:
					}
					m := &models[i]
					phase, _ := metrics.current()
					if m.pending != nil || m.read {
						metrics.add(phase, func(c *acceptanceLoadCounts) { c.ReadAttempts++ })
						reply, err := request(m.ref, "read")
						if err != nil || reply.Error != "" {
							rememberFailure(worker, i, "read", err, reply)
							metrics.add(phase, func(c *acceptanceLoadCounts) { c.Failures++ })
							continue
						}
						if reply.State != m.state && (m.pending == nil || reply.State != *m.pending) {
							failures <- fmt.Errorf("actor %d lost/duplicated write: old=%+v pending=%+v actual=%+v", i, m.state, m.pending, reply.State)
							return
						}
						m.state, m.pending, m.read = reply.State, nil, false
						m.checks++
						if !m.ready && m.acked > 0 {
							m.ready = true
							readyActors.Add(1)
						}
						metrics.add(phase, func(c *acceptanceLoadCounts) { c.ReadChecks++ })
						continue
					}
					m.seq++
					id := fmt.Sprintf("%d/%d/%d", seed, i, m.seq)
					next := m.state.next(id)
					metrics.add(phase, func(c *acceptanceLoadCounts) { c.Attempted++ })
					// 每个 ID 只发送一次，错误以后仅用只读请求确定旧或新状态。
					reply, err := request(m.ref, "write:"+id)
					if err != nil || reply.Error != "" {
						rememberFailure(worker, i, "write", err, reply)
						if strings.HasPrefix(reply.Error, "protocol:") {
							failures <- fmt.Errorf("actor %d: %s", i, reply.Error)
							return
						}
						m.pending = &next
						metrics.add(phase, func(c *acceptanceLoadCounts) { c.Unknown++; c.Failures++ })
						continue
					}
					if reply.State != next {
						failures <- fmt.Errorf("actor %d invalid acknowledgement: expected=%+v actual=%+v", i, next, reply.State)
						return
					}
					m.state, m.read = next, true
					m.acked++
					metrics.add(phase, func(c *acceptanceLoadCounts) { c.Acked++ })
				}
				// 有限速率仍持续写实盘，避免空闲 worker 或健康链路独占 CPU。
				select {
				case <-stop:
					return
				case <-time.After(5 * time.Millisecond):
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
	var lastSample, lastGCSample time.Time
	sample := func(force, afterGC bool) {
		if !force && time.Since(lastSample) < 2*time.Second {
			return
		}
		if afterGC {
			runtime.GC()
			lastGCSample = time.Now()
		}
		lastSample = time.Now()
		var memory runtime.MemStats
		runtime.ReadMemStats(&memory)
		var bytes int64
		for _, path := range n.paths {
			stat, err := os.Stat(path)
			require.NoError(t, err)
			bytes += stat.Size()
		}
		metrics.mu.Lock()
		metrics.report.Samples = append(metrics.report.Samples, acceptanceLoadSample{time.Since(started).Seconds(), metrics.phase, metrics.report.Acked, metrics.report.ReadChecks, memory.HeapAlloc, memory.HeapObjects, runtime.NumGoroutine(), bytes, afterGC})
		metrics.mu.Unlock()
	}
	wait := func(duration time.Duration) {
		deadline := time.Now().Add(duration)
		for time.Now().Before(deadline) {
			checkFailure()
			sample(false, false)
			time.Sleep(min(250*time.Millisecond, time.Until(deadline)))
		}
	}
	progress := func(before acceptanceLoadCounts, baseline bool) {
		deadline := time.Now().Add(10 * time.Second)
		for {
			checkFailure()
			_, after := metrics.current()
			if after.Acked > before.Acked && after.ReadChecks > before.ReadChecks && (!baseline || readyActors.Load() == int64(actorCount)) {
				return
			}
			if !time.Now().Before(deadline) {
				metrics.mu.Lock()
				t.Logf("load progress diagnosis errors=%v", metrics.report.LastErrors)
				metrics.mu.Unlock()
				for h, host := range hosts {
					v := host.virtualCoordinator
					v.mu.Lock()
					recovering, creating, active := 0, 0, 0
					for _, entry := range v.entries {
						if entry.ownership != nil && entry.ownership.recovering {
							recovering++
						}
						if entry.creating {
							creating++
						}
						if entry.mailbox != nil {
							active++
						}
					}
					t.Logf("load progress diagnosis host=%d entries=%d recovering=%d creating=%d active=%d running=%d pending=%d fenced=%v session=%+v", h, len(v.entries), recovering, creating, active, v.running, v.pending, v.cluster.client.session.fenced.Load(), v.cluster.client.session.result.Load())
					v.mu.Unlock()
				}
				for id := uint64(1); id <= 3; id++ {
					t.Logf("load progress diagnosis coordinator=%d status=%+v", id, n.status(t, id))
				}
				t.Fatalf("业务必须继续确认写入并核对读取: baseline=%v ready_actors=%d/%d", baseline, readyActors.Load(), actorCount)
			}
			wait(100 * time.Millisecond)
		}
	}
	// 每个身份先取得确认写入并完成模型读取，再开始故障；全局首条进展不能代表所有身份已建立基线。
	progress(acceptanceLoadCounts{}, true)
	wait(500 * time.Millisecond)
	sample(true, true)
	faultRandom := rand.New(rand.NewSource(seed))
	for cycle := 0; time.Since(started) < duration || cycle == 0; cycle++ {
		before := metrics.setPhase("host_partition")
		sample(true, false)
		n.partition(uint64(4 + faultRandom.Intn(2)))
		_, before = metrics.current()
		wait(1500 * time.Millisecond)
		// 前一阶段的在途请求可能仍在等待，保持隔离直到实际开始新的请求。
		requestDeadline := time.Now().Add(3 * time.Second)
		for {
			_, current := metrics.current()
			if current.Attempted+current.ReadAttempts > before.Attempted+before.ReadAttempts {
				break
			}
			require.True(t, time.Now().Before(requestDeadline), "宿主隔离期间负载没有请求进展")
			wait(100 * time.Millisecond)
		}
		_, during := metrics.current()
		require.Greater(t, during.Attempted+during.ReadAttempts, before.Attempted+before.ReadAttempts, "宿主隔离期间必须实际发送请求")
		n.partition()
		before = metrics.setPhase("host_recovery")
		sample(true, false)
		progress(before, false)
		for _, index := range faultRandom.Perm(3) {
			id := uint64(index + 1)
			before = metrics.setPhase("coordination_stop")
			sample(true, false)
			require.NoError(t, n.systems[id].Stop(3*time.Second))
			_, before = metrics.current()
			wait(500 * time.Millisecond)
			// 在途请求可能覆盖整个短暂停止窗口，保持停机直到实际开始一条新请求。
			requestDeadline := time.Now().Add(3 * time.Second)
			for {
				_, current := metrics.current()
				if current.Attempted+current.ReadAttempts > before.Attempted+before.ReadAttempts {
					break
				}
				require.True(t, time.Now().Before(requestDeadline), "协调节点停止期间负载没有请求进展")
				wait(100 * time.Millisecond)
			}
			_, during = metrics.current()
			require.Greater(t, during.Attempted+during.ReadAttempts, before.Attempted+before.ReadAttempts, "协调节点停止期间必须实际发送请求")
			// 先验证停机后存活多数派已经选主并可读，再独立演练旧副本恢复。
			// leader 保留最终角色、任期及日志位置，不能用重启掩盖多数派恢复失败。
			var survivors []uint64
			for peer := uint64(1); peer <= 3; peer++ {
				if peer != id {
					survivors = append(survivors, peer)
				}
			}
			n.leader(t, survivors...)
			restartAcceptanceLoadCoordinator(t, n, members, id)
			n.leader(t, 1, 2, 3)
			before = metrics.setPhase("coordination_recovery")
			sample(true, false)
			progress(before, false)
			metrics.report.CoordinatorRestarts++
		}
		metrics.report.FaultCycles++
		metrics.setPhase("steady")
		wait(500 * time.Millisecond)
		if time.Since(lastGCSample) >= time.Minute {
			sample(true, true)
		}
	}
	metrics.setPhase("drain")
	stopWorkers()
	checkFailure()
	// 单写者结束后排空未知结果，最终读取必须包含此前所有确认写入。
	deadline := time.Now().Add(15 * time.Second)
	for i := range models {
		m := &models[i]
		for {
			metrics.add("drain", func(c *acceptanceLoadCounts) { c.ReadAttempts++ })
			reply, err := request(m.ref, "read")
			if err == nil && reply.Error == "" {
				require.True(t, reply.State == m.state || m.pending != nil && reply.State == *m.pending, "actor %d final state: expected=%+v pending=%+v actual=%+v", i, m.state, m.pending, reply.State)
				m.state, m.pending = reply.State, nil
				metrics.add("drain", func(c *acceptanceLoadCounts) { c.ReadChecks++ })
				break
			}
			metrics.add("drain", func(c *acceptanceLoadCounts) { c.Failures++ })
			if !time.Now().Before(deadline) {
				for h, host := range hosts {
					v := host.virtualCoordinator
					v.mu.Lock()
					entry := v.entries[virtualKey{"worker", fmt.Sprintf("load-%d-%d", seed, i)}]
					var detail string
					if entry == nil {
						detail = "entry=nil"
					} else {
						detail = fmt.Sprintf("creating=%v mailbox=%v ownership=%+v queue=%d activating=%d", entry.creating, entry.mailbox != nil, entry.ownership, len(entry.queue), len(entry.activating))
					}
					owner := v.gate.owner
					running, pending := v.running, v.pending
					v.mu.Unlock()
					t.Logf("load recovery diagnosis actor=%d host=%d owner=%+v fenced=%v running=%d pending=%d %s", i, h, owner, v.cluster.client.session.fenced.Load(), running, pending, detail)
				}
				lookup, lookupErr := caller.lookupVirtualActorOwnership("worker", fmt.Sprintf("load-%d-%d", seed, i), 2*time.Second).Result()
				t.Fatalf("actor %d 最终排空超时: %v %s ownership=%+v lookup=%v", i, err, reply.Error, lookup, lookupErr)
			}
		}
		require.Positive(t, m.acked, "每个 actor 必须有已确认写入: %d", i)
		require.Positive(t, m.checks, "每个 actor 必须有模型读取检查: %d", i)
	}
	_, total := metrics.current()
	require.GreaterOrEqual(t, total.Acked, uint64(actorCount*2))
	require.GreaterOrEqual(t, total.ReadChecks, uint64(actorCount*2))
	require.GreaterOrEqual(t, time.Since(started), duration)
	sample(true, false)
	// 只断言框架公开停止后的明确边界，资源曲线保留实采数据供长时验收分析。
	for _, system := range append(hosts, caller) {
		require.NoError(t, system.Stop(5*time.Second))
		session := system.virtualCoordinator.cluster.client.session
		if session.started.Load() {
			select {
			case <-session.done:
			default:
				t.Fatal("Stop 返回后已启动的会话续约任务仍运行")
			}
		}
	}
	for _, system := range n.systems {
		require.NoError(t, system.Stop(5*time.Second))
	}
	metrics.setPhase("stopped")
	sample(true, false)
	sample(true, true)
	if path := os.Getenv("VIVID_LOAD_ACCEPTANCE_HEAP_PROFILE"); path != "" {
		profile, err := os.Create(path)
		require.NoError(t, err)
		err = pprof.WriteHeapProfile(profile)
		closeErr := profile.Close()
		require.NoError(t, err)
		require.NoError(t, closeErr)
	}
}
