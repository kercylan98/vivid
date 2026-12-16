package gossip_test

import (
	"net"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/actor"
	"github.com/kercylan98/vivid/internal/gossip"
	"github.com/kercylan98/vivid/internal/gossip/endpoint"
	"github.com/kercylan98/vivid/internal/gossip/gossipmessages"
	"github.com/kercylan98/vivid/pkg/bootstrap"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newMemberValidationSystems(t *testing.T) ([]vivid.PrimaryActorSystem, []vivid.ActorRef, func(int) gossip.SnapshotResponse) {
	t.Helper()
	var systems []vivid.PrimaryActorSystem
	var refs []vivid.ActorRef
	for range 2 {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		address := listener.Addr().String()
		require.NoError(t, listener.Close())
		system := bootstrap.NewActorSystem(
			vivid.WithActorSystemRemoting(address),
			vivid.WithActorSystemLogger(log.NewTextLogger(log.WithLevel(log.LevelError), log.WithErrorStack(false))),
		)
		require.NoError(t, system.Start())
		t.Cleanup(func() { require.NoError(t, system.Stop(3*time.Second)) })
		member := gossip.NewSnapshotActor(vivid.NewActorSystemClusterOptions(
			vivid.WithActorSystemClusterName("vivid-test"),
			vivid.WithActorSystemClusterLaunchDelay(0),
			vivid.WithActorSystemClusterGossipInterval(time.Hour),
			vivid.WithActorSystemClusterGracefulShutdownTimeout(50*time.Millisecond),
		))
		ref, err := system.ActorOf(member)
		require.NoError(t, err)
		_, err = member.Readiness().Wait(system, time.Second).Result()
		require.NoError(t, err)
		systems, refs = append(systems, system), append(refs, ref)
	}
	read := func(index int) gossip.SnapshotResponse {
		message, err := systems[index].Ask(refs[index], gossip.TestSnapshotRequest{}, time.Second).Result()
		require.NoError(t, err)
		return message.(gossip.SnapshotResponse)
	}
	return systems, refs, read
}

func verifyValidationPeer(t *testing.T, systems []vivid.PrimaryActorSystem, refs []vivid.ActorRef, read func(int) gossip.SnapshotResponse) gossip.SnapshotResponse {
	t.Helper()
	origin := read(0)
	_, err := systems[0].Ask(refs[1], gossipmessages.NewPing("vivid-test", gossipmessages.GossipTypeCycleSYNC, origin.View.Members().Get(origin.ID), origin.View.Members(), origin.View.Version()), time.Second).Result()
	require.NoError(t, err)
	require.Eventually(t, func() bool { return read(1).View.Members().Get(origin.ID) != nil }, 3*time.Second, 10*time.Millisecond)
	return origin
}

func TestActor_GossipMemberValidationTCP(t *testing.T) {
	systems, refs, read := newMemberValidationSystems(t)
	origin := verifyValidationPeer(t, systems, refs, read)
	remote := origin.View.Members().Get(origin.ID)
	for _, protocol := range []string{"ping", "pong"} {
		t.Run(protocol, func(t *testing.T) {
			bad := remote.Clone()
			bad.Status = endpoint.Status(255)
			version := origin.View.Version().Clone()
			version.Increment(bad.ID())
			// 无效成员先经实际注册 Codec 和 TCP，到达后用同源合法 Ping 确认处理顺序。
			if protocol == "ping" {
				systems[0].Tell(refs[1], gossipmessages.NewPing("vivid-test", gossipmessages.GossipTypeCycleSYNC, bad, origin.View.Members(), version))
			} else {
				systems[0].Tell(refs[1], gossipmessages.NewPong("vivid-test", gossipmessages.GossipTypeCycleSYNC, bad, origin.View.Members(), version))
			}
			message, err := systems[0].Ask(refs[1], gossipmessages.NewPing("vivid-test", gossipmessages.GossipTypeCycleSYNC, remote, origin.View.Members(), origin.View.Version()), time.Second).Result()
			require.NoError(t, err)
			pong, ok := message.(*gossipmessages.Pong)
			require.True(t, ok)
			assert.Equal(t, endpoint.StatusUp, pong.MemberList.Get(remote.ID()).Status)
			assert.Equal(t, origin.View.Version().Get(remote.ID()), pong.Version.Get(remote.ID()), "无效高版本不能阻止后续合法版本")
			after := read(1)
			observed, found := after.Snapshot.Member(remote.ID())
			require.True(t, found)
			assert.Equal(t, endpoint.StatusUp, observed.Status)
			assert.Equal(t, origin.View.Version().Get(remote.ID()), observed.Revision)
			assert.Equal(t, 2, after.Snapshot.Len())
		})
	}
}

func TestActor_GossipMemberAddressTCP(t *testing.T) {
	systems, refs, read := newMemberValidationSystems(t)
	origin := verifyValidationPeer(t, systems, refs, read)
	remote := origin.View.Members().Get(origin.ID)
	barrier := func() *gossipmessages.Pong {
		message, err := systems[0].Ask(refs[1], gossipmessages.NewPing("vivid-test", gossipmessages.GossipTypeCycleSYNC, remote, origin.View.Members(), origin.View.Version()), time.Second).Result()
		require.NoError(t, err)
		pong, ok := message.(*gossipmessages.Pong)
		require.True(t, ok)
		return pong
	}
	for _, protocol := range []string{"ping", "pong"} {
		for _, direct := range []bool{false, true} {
			for _, address := range []string{"node.example", "0.0.0.0:10002", "[0:0:0:0:0:0:0:0]:10002", "[::ffff:0.0.0.0]:10002", "node:+10002"} {
				t.Run(protocol+"/"+map[bool]string{true: "direct", false: "relayed"}[direct]+"/"+address, func(t *testing.T) {
					ref, err := actor.NewRef(address, remote.ActorRef.GetPath())
					require.NoError(t, err)
					bad := endpoint.NewInformation(ref, remote.CreatedAt)
					bad.Status = endpoint.StatusUp
					good := endpoint.NewInformation(remote.ActorRef.Clone(), remote.CreatedAt)
					good.Status = endpoint.StatusUp
					members, version := origin.View.Members().Clone(), origin.View.Version().Clone()
					members.Upsert(bad)
					members.Upsert(good)
					version.Update(bad.ID(), 100)
					version.Update(good.ID(), 1)
					sender := remote
					if direct {
						sender = bad
					}
					// 使用普通 ActorRef 可编码的异常地址，验证真实传输后的成员边界。
					if protocol == "ping" {
						systems[0].Tell(refs[1], gossipmessages.NewPing("vivid-test", gossipmessages.GossipTypeCycleSYNC, sender, members, version))
					} else {
						systems[0].Tell(refs[1], gossipmessages.NewPong("vivid-test", gossipmessages.GossipTypeCycleSYNC, sender, members, version))
					}
					pong := barrier()
					assert.Nil(t, pong.MemberList.Get(bad.ID()))
					assert.Zero(t, pong.Version.Get(bad.ID()))
					assert.Nil(t, pong.MemberList.Get(good.ID()), "地址合法也不能导入不存在的实例")
					_, exists := read(1).Snapshot.Member(bad.ID())
					assert.False(t, exists)
					bad.ActorRef = remote.ActorRef.Clone()
					members.Upsert(bad)
					version = origin.View.Version().Clone()
					version.Update(good.ID(), 1)
					version.Update(bad.ID(), 1)
					systems[0].Tell(refs[1], gossipmessages.NewPing("vivid-test", gossipmessages.GossipTypeCycleSYNC, remote, members, version))
					pong = barrier()
					assert.Nil(t, pong.MemberList.Get(bad.ID()), "修正地址不能绕过当前实例核实")
					assert.Zero(t, pong.Version.Get(bad.ID()))
					assert.NotNil(t, pong.MemberList.Get(remote.ID()))
				})
			}
		}
	}
}

func TestActor_GossipMemberLifecycleTCP(t *testing.T) {
	for _, protocol := range []string{"ping", "pong"} {
		for _, direct := range []bool{false, true} {
			for _, status := range []endpoint.Status{endpoint.StatusLeaving, endpoint.StatusRemoved} {
				name := protocol + "/" + map[bool]string{true: "direct", false: "relayed"}[direct] + "/" + status.String()
				t.Run(name, func(t *testing.T) {
					systems, refs, read := newMemberValidationSystems(t)
					origin := verifyValidationPeer(t, systems, refs, read)
					remote := origin.View.Members().Get(origin.ID)
					receiver := read(1)
					relay := receiver.View.Members().Get(receiver.ID)
					known := remote.Clone()
					known.Status = status
					version := origin.View.Version().Clone()
					version.Update(relay.ID(), receiver.View.Version().Get(relay.ID()))
					revision := version.Get(known.ID()) + 1
					version.Update(known.ID(), revision)
					send := func(info *endpoint.Information) {
						members := origin.View.Members().Clone()
						members.Upsert(info)
						sender := relay
						if direct {
							sender = info
						}
						if protocol == "ping" {
							systems[0].Tell(refs[1], gossipmessages.NewPing("vivid-test", gossipmessages.GossipTypeCycleSYNC, sender, members, version))
						} else {
							systems[0].Tell(refs[1], gossipmessages.NewPong("vivid-test", gossipmessages.GossipTypeCycleSYNC, sender, members, version))
						}
						// 同一源连接的合法 Ping 只作处理屏障。
						_, err := systems[0].Ask(refs[1], gossipmessages.NewPing("vivid-test", gossipmessages.GossipTypeCycleSYNC, known, origin.View.Members(), origin.View.Version()), time.Second).Result()
						require.NoError(t, err)
					}
					send(known)
					before := read(1).Snapshot
					member, exists := before.Member(known.ID())
					require.True(t, exists)
					require.Equal(t, status, member.Status)
					bad := known.Clone()
					bad.Status = endpoint.StatusJoining
					if status == endpoint.StatusRemoved {
						bad.Status = endpoint.StatusUp
					}
					version.Update(known.ID(), 100)
					send(bad)
					observed, exists := read(1).Snapshot.Member(known.ID())
					require.True(t, exists)
					assert.Equal(t, status, observed.Status)
					assert.Equal(t, revision, observed.Revision, "回退记录不能进入公开成员快照")
					version = origin.View.Version().Clone()
					version.Update(relay.ID(), receiver.View.Version().Get(relay.ID()))
					version.Update(known.ID(), revision+1)
					send(known)
					observed, _ = read(1).Snapshot.Member(known.ID())
					assert.Equal(t, revision+1, observed.Revision, "拒绝版本 100 后仍可接收合法更新")
					old, _ := before.Member(known.ID())
					assert.Equal(t, revision, old.Revision)
				})
			}
		}
	}
}
