package clusterstore

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/kercylan98/vivid/internal/serialization"
	"github.com/stretchr/testify/require"
)

func memberRegistration(t testing.TB, revision uint64, members ...RegisteredMember) Command {
	t.Helper()
	command, err := RegisterMembersCommand(revision, members)
	require.NoError(t, err)
	return command
}

func TestMemberRegistration_CompareAppendAndOwnership(t *testing.T) {
	var store Store
	input := []RegisteredMember{{ID: 3, Address: "node-c:9103"}, {ID: 1, Address: "127.0.0.1:9101"}}
	original := slices.Clone(input)
	command := memberRegistration(t, 0, input...)
	require.Equal(t, original, input, "规范排序不得修改输入")
	input[0].Address = "changed:9103"
	encoded, err := EncodeCommand(command)
	require.NoError(t, err)
	decoded, err := DecodeCommand(encoded)
	require.NoError(t, err)
	first := apply(t, &store, decoded)
	require.Equal(t, Result{Applied: true, Revision: 1}, first)
	clear(encoded)
	clear(command.Value)
	members, revision, err := store.RegisteredMembers()
	require.NoError(t, err)
	require.EqualValues(t, 1, revision)
	require.Equal(t, []RegisteredMember{original[1], original[0]}, members)
	members[0].Address = "modified:9101"
	members, _, err = store.RegisteredMembers()
	require.NoError(t, err)
	require.Equal(t, original[1], members[0])
	next := []RegisteredMember{original[0], {ID: 2, Address: "[2001:db8::2]:9102"}, original[1]}
	require.Equal(t, Result{Revision: 1}, apply(t, &store, memberRegistration(t, 0, next...)), "旧版本不能覆盖其他登记")
	require.Equal(t, Result{Applied: true, Revision: 3}, apply(t, &store, memberRegistration(t, 1, next...)))
	for _, target := range [][]RegisteredMember{
		{original[1], original[0]}, // 省略已登记编号
		{{ID: 1, Address: "different:9101"}, next[1], original[0]},
		{{ID: 4, Address: original[1].Address}, next[1], original[0]}, // 原地址转给另一编号
	} {
		result := apply(t, &store, memberRegistration(t, 3, target...))
		require.False(t, result.Applied)
		require.ErrorIs(t, result.Err, ErrMemberRegistrationConflict)
		require.EqualValues(t, 3, result.Revision)
	}
	// 比较或语义冲突都消费位置，重复完整目标仍按同一 CAS 规则写入新版本。
	require.Equal(t, Result{Applied: true, Revision: 7}, apply(t, &store, memberRegistration(t, 3, next...)))
	restored, err := Restore(store.Snapshot())
	require.NoError(t, err)
	got, revision, err := restored.RegisteredMembers()
	require.NoError(t, err)
	require.EqualValues(t, 7, revision)
	require.Equal(t, []RegisteredMember{original[1], next[1], original[0]}, got)
	require.Equal(t, store.Snapshot(), restored.Snapshot())
}

func TestMemberRegistration_ReservedKeyAndBounds(t *testing.T) {
	valid := memberRegistration(t, 0, RegisteredMember{ID: 1, Address: "127.0.0.1:9101"})
	for _, command := range []Command{
		{Operation: Put, Key: memberRegistrationKey, Value: valid.Value},
		{Operation: Delete, Key: memberRegistrationKey},
		{Operation: RegisterMembers, Key: "ordinary", Value: valid.Value},
		{Operation: RegisterMembers, Key: memberRegistrationKey},
	} {
		var store Store
		_, err := store.Apply(1, command)
		require.ErrorIs(t, err, ErrInvalidCommand)
		require.Zero(t, store.Index())
		_, err = EncodeCommand(command)
		require.ErrorIs(t, err, ErrInvalidCommand)
	}
	for _, members := range [][]RegisteredMember{
		nil, make([]RegisteredMember, maxRaftMembers+1),
		{{Address: "node:9101"}}, {{ID: 1}},
		{{ID: 1, Address: "node:9101"}, {ID: 1, Address: "other:9102"}},
		{{ID: 1, Address: "node:9101"}, {ID: 2, Address: "node:9101"}},
	} {
		_, err := RegisterMembersCommand(0, members)
		require.ErrorIs(t, err, ErrInvalidCommand)
	}
	for _, address := range []string{"node", "node:0", "node:65536", "node:+1", "0.0.0.0:1", "[::]:1", " node:1", "node:1 ", string(bytes.Repeat([]byte("a"), maxMemberAddressBytes+1))} {
		_, err := RegisterMembersCommand(0, []RegisteredMember{{ID: 1, Address: address}})
		require.ErrorIs(t, err, ErrInvalidCommand, address)
	}
	maximum := make([]RegisteredMember, maxRaftMembers)
	for i := range maximum {
		maximum[i] = RegisteredMember{ID: uint64(i + 1), Address: fmt.Sprintf("member-%d:9101", i)}
	}
	maximum[len(maximum)-1].ID = ^uint64(0)
	var store Store
	require.True(t, apply(t, &store, memberRegistration(t, 0, maximum...)).Applied)
	got, _, err := store.RegisteredMembers()
	require.NoError(t, err)
	require.Equal(t, maximum, got)
	// 登记占用与普通记录相同的状态机额度，不能超限后部分发布。
	full := Store{bytes: maxStateBytes}
	result := apply(t, &full, valid)
	require.ErrorIs(t, result.Err, ErrCapacity)
	require.False(t, result.Applied)
	got, revision, err := full.RegisteredMembers()
	require.NoError(t, err)
	require.Nil(t, got)
	require.Zero(t, revision)
}

func TestMemberRegistration_CorruptEncodingAndSnapshot(t *testing.T) {
	command := memberRegistration(t, 0, RegisteredMember{ID: 1, Address: "node-a:9101"}, RegisteredMember{ID: 2, Address: "node-b:9102"})
	for size := range len(command.Value) {
		_, err := decodeRegisteredMembers(command.Value[:size])
		require.ErrorIs(t, err, ErrInvalidCommand)
	}
	for _, mutate := range []func([]byte) []byte{
		func(data []byte) []byte { data[0] ^= 1; return data },
		func(data []byte) []byte { binary.LittleEndian.PutUint16(data[8:], 0); return data },
		func(data []byte) []byte { binary.LittleEndian.PutUint16(data[8:], maxRaftMembers+1); return data },
		func(data []byte) []byte { binary.LittleEndian.PutUint64(data[10:], 0); return data },
		func(data []byte) []byte { binary.LittleEndian.PutUint64(data[30:], 1); return data },
		func(data []byte) []byte { copy(data[40:], data[20:30]); return data },
		func(data []byte) []byte { binary.LittleEndian.PutUint16(data[18:], 65535); return data },
		func(data []byte) []byte { data[20] = 255; return data },
		func(data []byte) []byte { return append(data, 0) },
	} {
		data := mutate(bytes.Clone(command.Value))
		_, err := decodeRegisteredMembers(data)
		require.ErrorIs(t, err, ErrInvalidCommand)
		// 使用真实快照编码重算摘要，证明拒绝语义损坏，不只是校验和不匹配。
		invalid := Store{index: 1, records: map[string]Record{memberRegistrationKey: {Value: data, Revision: 1}}, bytes: len(memberRegistrationKey) + len(data)}
		restored, err := Restore(invalid.Snapshot())
		require.ErrorIs(t, err, ErrInvalidSnapshot)
		require.Nil(t, restored)
	}
	var ordinary Store
	require.True(t, apply(t, &ordinary, Command{Operation: Put, Key: "opaque", Value: command.Value}).Applied)
	restored, err := Restore(ordinary.Snapshot())
	require.NoError(t, err)
	members, revision, err := restored.RegisteredMembers()
	require.NoError(t, err)
	require.Nil(t, members)
	require.Zero(t, revision, "不能从普通值的前缀猜测登记用途")
}

func TestMemberRegistration_WALReplayAndCompaction(t *testing.T) {
	config := RaftConfig{GroupID: "member-registration", NodeID: 1, Voters: []uint64{1}}
	path := filepath.Join(t.TempDir(), "node.wal")
	storage, err := CreateRaftStorage(path, config)
	require.NoError(t, err)
	t.Cleanup(func() { storage.Close() })
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	_, err = node.Campaign()
	require.NoError(t, err)
	first := []RegisteredMember{{ID: 1, Address: "node-a:9101"}}
	proposeCommand(t, node, memberRegistration(t, 0, first...))
	store, err := replayRaftStore(node, &Store{}, nil)
	require.NoError(t, err)
	require.NoError(t, node.Compact(store.Snapshot()))
	next := append(slices.Clone(first), RegisteredMember{ID: 4, Address: "node-d:9104"})
	proposeCommand(t, node, memberRegistration(t, 2, next...))
	proposeCommand(t, node, memberRegistration(t, 3, first...)) // 已提交但执行失败，不能破坏原登记。
	for i := range 70 {
		proposeCommand(t, node, Command{Operation: Put, Key: fmt.Sprint(i)})
	}
	store, err = replayRaftStore(node, store, nil)
	require.NoError(t, err)
	require.NoError(t, storage.Close())
	storage, err = OpenRaftStorage(path, config)
	require.NoError(t, err)
	node, err = NewRaftNode(storage)
	require.NoError(t, err)
	restored, err := replayRaftStore(node, &Store{}, nil)
	require.NoError(t, err)
	require.Equal(t, store.Snapshot(), restored.Snapshot())
	members, revision, err := restored.RegisteredMembers()
	require.NoError(t, err)
	require.Equal(t, next, members)
	require.EqualValues(t, 3, revision)
	require.False(t, node.member(4), "登记已提交也不能擅自改变通信成员或投票配置")
	require.Equal(t, []uint64{1}, node.quorum().incoming)
}

func TestMemberRegistration_WaitsForPersistenceAndApply(t *testing.T) {
	driver, ctx, gate, _ := newOperationDriver(t)
	command := memberRegistration(t, 0, RegisteredMember{ID: 8, Address: "node-h:9108"})
	ctx.message = RaftRuntimeExecute{Command: command}
	driver.OnReceive(ctx)
	waitStorageSave(t, gate.entered)
	members, _, err := driver.store.RegisteredMembers()
	require.NoError(t, err)
	require.Empty(t, members)
	require.Empty(t, ctx.system.box.replies)
	close(gate.resume)
	waitStorageSave(t, driver.operations.active.done)
	members, _, err = driver.store.RegisteredMembers()
	require.NoError(t, err)
	require.Empty(t, members, "Sync 返回尚未交接给 Actor，不能提前发布登记")
	receiveOperation(t, driver, ctx)
	result := operationReply(t, ctx).(RaftRuntimeExecution)
	require.NoError(t, result.Err)
	require.True(t, result.Result.Applied)
	members, revision, err := driver.store.RegisteredMembers()
	require.NoError(t, err)
	require.Equal(t, []RegisteredMember{{ID: 8, Address: "node-h:9108"}}, members)
	require.Equal(t, result.Index, revision)
}

func TestMemberRegistration_MinorityCannotReserveIdentity(t *testing.T) {
	network := newRaftNetwork(t, 3)
	network.campaign(t, 1)
	network.drain(t)
	network.blocked[2], network.blocked[3] = true, true
	command := memberRegistration(t, 0, RegisteredMember{ID: 8, Address: "minority:9108"})
	data, err := EncodeCommand(command)
	require.NoError(t, err)
	_, out, err := network.nodes[1].Propose(data)
	require.NoError(t, err)
	network.queue = append(network.queue, out...)
	network.drain(t)
	store, err := replayRaftStore(network.nodes[1], &Store{}, nil)
	require.NoError(t, err)
	members, revision, err := store.RegisteredMembers()
	require.NoError(t, err)
	require.Empty(t, members)
	require.Zero(t, revision, "少数派仅写入本地 WAL 不能预留编号或地址")
	network.blocked[1], network.blocked[2], network.blocked[3] = true, false, false
	network.campaign(t, 2)
	network.drain(t)
	command = memberRegistration(t, 0, RegisteredMember{ID: 8, Address: "majority:9108"})
	data, err = EncodeCommand(command)
	require.NoError(t, err)
	_, out, err = network.nodes[2].Propose(data)
	require.NoError(t, err)
	network.queue = append(network.queue, out...)
	network.drain(t)
	clear(network.blocked)
	out, err = network.nodes[2].Heartbeat()
	require.NoError(t, err)
	network.queue = append(network.queue, out...)
	network.drain(t)
	var snapshot []byte
	for id := uint64(1); id <= 3; id++ {
		restored, err := replayRaftStore(network.nodes[id], &Store{}, nil)
		require.NoError(t, err)
		members, _, err := restored.RegisteredMembers()
		require.NoError(t, err)
		require.Equal(t, []RegisteredMember{{ID: 8, Address: "majority:9108"}}, members)
		if snapshot == nil {
			snapshot = restored.Snapshot()
		} else {
			require.Equal(t, snapshot, restored.Snapshot())
		}
	}
}

// BenchmarkMemberRegistration 测量完整表的准备或已提交应用，不包含共识、刷盘与网络。
func BenchmarkMemberRegistration(b *testing.B) {
	for _, count := range []int{3, maxRaftMembers} {
		members := make([]RegisteredMember, count)
		for i := range members {
			members[i] = RegisteredMember{ID: uint64(i + 1), Address: fmt.Sprintf("member-%d:9101", i)}
		}
		b.Run(fmt.Sprintf("prepare/%d", count), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := RegisterMembersCommand(1, members); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("apply/%d", count), func(b *testing.B) {
			command := memberRegistration(b, 0, members...)
			var store Store
			b.ReportAllocs()
			for b.Loop() {
				result, err := store.Apply(store.Index()+1, command)
				if err != nil || !result.Applied {
					b.Fatal(result, err)
				}
				command.ExpectedRevision = result.Revision
			}
		})
	}
}

func TestMemberRegistration_ControlConflictRoundTrip(t *testing.T) {
	driver, original := newExecutionDriver(t)
	driver.opts.Config = driver.node.config
	ctx := &controlTestContext{sender: original.sender}
	request := &RaftControlRequest{Group: driver.node.cluster, Node: 1, Operation: RaftControlExecute,
		Command: memberRegistration(t, 0, RegisteredMember{ID: 1, Address: "node-a:9101"})}
	driver.control(ctx, request, time.Now())
	driver.apply(ctx)
	require.True(t, ctx.replies[0].Execution().Result.Applied)
	request.Command = memberRegistration(t, ctx.replies[0].Revision, RegisteredMember{ID: 1, Address: "other:9101"})
	driver.control(ctx, request, time.Now())
	driver.apply(ctx)
	response := ctx.replies[1]
	require.NoError(t, response.Err())
	require.ErrorIs(t, response.Execution().Result.Err, ErrMemberRegistrationConflict)
	w := serialization.NewWriter()
	require.NoError(t, response.Encode(w, response))
	var decoded RaftControlResponse
	require.NoError(t, decoded.Decode(serialization.NewReader(w.Bytes()), &decoded))
	require.NoError(t, decoded.Err())
	require.False(t, decoded.Applied)
	require.ErrorIs(t, decoded.Execution().Result.Err, ErrMemberRegistrationConflict)
}
