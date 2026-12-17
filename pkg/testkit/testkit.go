// Package testkit 使用真实 ActorSystem 与有界消息探针测试业务 Actor。
package testkit

import (
	"errors"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/bootstrap"
	"github.com/kercylan98/vivid/pkg/log"
)

const defaultTimeout = 3 * time.Second

// Kit 为一次测试管理系统与探针；支持通过多个 Kit 建立真实多节点测试。
type Kit struct {
	t      testing.TB
	system vivid.ActorSystem
}

// New 启动真实系统并注册 Cleanup。默认静默日志，停止预算为三秒；options 可覆盖。
// Remoting 与集群沿用普通配置，不模拟消息、时间或故障恢复。
func New(t testing.TB, options ...vivid.ActorSystemOption) *Kit {
	t.Helper()
	options = append([]vivid.ActorSystemOption{
		vivid.WithActorSystemLogger(log.NewSilentLogger()),
		vivid.WithActorSystemStopTimeout(defaultTimeout),
	}, options...)
	system := bootstrap.NewActorSystem(options...)
	if err := system.Start(); err != nil {
		t.Fatalf("testkit: start actor system: %v", err)
		return nil
	}
	t.Cleanup(func() {
		if err := system.Stop(); err != nil && !errors.Is(err, vivid.ErrorActorSystemAlreadyStopped) {
			t.Errorf("testkit: stop actor system: %v", err)
		}
	})
	return &Kit{t: t, system: system}
}

func (k *Kit) System() vivid.ActorSystem { return k.system }

// Spawn 创建系统直属业务 Actor，创建失败时结束当前测试。
func (k *Kit) Spawn(actor vivid.Actor, options ...vivid.ActorOption) vivid.ActorRef {
	k.t.Helper()
	ref, err := k.system.ActorOf(actor, options...)
	if err != nil {
		k.t.Fatalf("testkit: spawn actor: %v", err)
	}
	return ref
}

// NewProbe 创建独立本地探针，默认保留 64 条捕获消息；capacity 为 1–32768。
// 容量耗尽会显式报告溢出，不把丢失消息解释成“没有消息”。
func (k *Kit) NewProbe(capacity ...int) *Probe {
	k.t.Helper()
	size := 64
	if len(capacity) > 0 {
		size = capacity[0]
	}
	if len(capacity) > 1 || size < 1 || size > 32768 {
		k.t.Fatal("testkit: probe capacity must be between 1 and 32768")
		return nil
	}
	p := &Probe{kit: k, messages: make(chan Received, size), overflow: make(chan struct{}), done: make(chan struct{})}
	p.ref = k.Spawn(&probeActor{probe: p, capacity: size})
	k.t.Cleanup(p.Close)
	return p
}
