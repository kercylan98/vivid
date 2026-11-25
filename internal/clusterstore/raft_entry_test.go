package clusterstore

import (
	"bytes"
	"encoding/binary"
	"os"
	"testing"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

type raftEntryTestSystem struct{ vivid.ActorSystem }

func (*raftEntryTestSystem) IsMetricsEnabled() bool { return false }

func raftConfigurationPayload(t testing.TB) []byte {
	t.Helper()
	data, err := encodeRaftConfigurationChange(raftTestConfig(), []uint64{1, 2, 4}, []uint64{3})
	require.NoError(t, err)
	return data
}

func raftJournalImage(t testing.TB, storage *RaftStorage) []byte {
	t.Helper()
	data := make([]byte, storage.journal.offset)
	_, err := storage.journal.file.ReadAt(data, 0)
	require.NoError(t, err)
	return data
}

func TestRaftEntry_TypeRoundTrip(t *testing.T) {
	configuration := raftConfigurationPayload(t)
	entries := []RaftEntry{
		{Index: 1, Term: 1, Data: []byte{}},
		{Index: 2, Term: 1, Data: configuration}, // 普通负载即使含配置前缀，也不能被隐式改成配置条目。
		{Index: 3, Term: 1, Data: configuration, Type: RaftEntryConfiguration},
		{Index: 4, Term: 1, Data: configuration, Type: RaftEntryConfigurationFinal},
	}
	update := RaftUpdate{HardState: RaftHardState{Term: 1, Commit: 1}, Entries: entries}
	decoded, err := decodeRaftUpdate(encodeRaftUpdate(update))
	require.NoError(t, err)
	require.Equal(t, update, decoded)
	message := RaftMessage{Type: RaftAppendRequest, From: 1, To: 2, Term: 1, Request: 1, Entries: entries}
	packet, err := EncodeRaftPacket(message)
	require.NoError(t, err)
	actual, err := DecodeRaftPacket(packet)
	require.NoError(t, err)
	require.Equal(t, message, actual)
	for _, entry := range actual.Entries {
		require.Equal(t, len(entry.Data), cap(entry.Data), "借用负载不能通过 append 覆盖下一条记录")
	}
}

func TestRaftEntry_StorageAndRestart(t *testing.T) {
	storage, path := createRaftStorage(t)
	configuration := raftConfigurationPayload(t)
	update := RaftUpdate{HardState: RaftHardState{Term: 1, Commit: 1}, Entries: []RaftEntry{
		{Index: 1, Term: 1}, {Index: 2, Term: 1, Data: configuration, Type: RaftEntryConfiguration},
		{Index: 3, Term: 1, Data: []byte("suffix")},
	}}
	require.NoError(t, storage.Save(update))
	configuration[0] ^= 1
	require.NoError(t, storage.Compact(remoteSnapshot(1, 1).Data), "配置前缀之前的压缩仍可保留有类型后缀")
	require.NoError(t, storage.Close())
	restored, err := OpenRaftStorage(path, raftTestConfig())
	require.NoError(t, err)
	defer restored.Close()
	index, err := restored.ConfigurationIndex()
	require.NoError(t, err)
	require.EqualValues(t, 2, index)
	entry, err := restored.Entry(2)
	require.NoError(t, err)
	require.Equal(t, RaftEntryConfiguration, entry.Type)
	require.Equal(t, raftConfigurationPayload(t), entry.Data)
	_, err = NewRaftNode(restored)
	require.ErrorIs(t, err, ErrRaftConfigurationUnsupported, "未提交配置也不能在重启后被忽略")
	entry.Type = RaftEntryNormal
	before := raftJournalImage(t, restored)
	require.ErrorIs(t, restored.Save(RaftUpdate{HardState: restored.state.hard, Entries: []RaftEntry{entry}}), ErrInvalidRaftUpdate, "同位置同任期不能只改变条目用途")
	after := raftJournalImage(t, restored)
	require.Equal(t, before, after)
	entry.Term = 2
	require.NoError(t, restored.Save(RaftUpdate{HardState: RaftHardState{Term: 2, Commit: 1}, Entries: []RaftEntry{entry}}), "正常冲突规则仍允许更高任期替换未提交配置后缀")
	index, err = restored.ConfigurationIndex()
	require.NoError(t, err)
	require.Zero(t, index)
	_, err = NewRaftNode(restored)
	require.NoError(t, err)
	require.NoError(t, restored.Close())
	_, err = restored.ConfigurationIndex()
	require.ErrorIs(t, err, ErrJournalClosed)
}

func TestRaftEntry_InvalidTypeAndPayload(t *testing.T) {
	storage, _ := createRaftStorage(t)
	before := raftJournalImage(t, storage)
	for _, entry := range []RaftEntry{
		{Index: 1, Term: 1, Type: 255},
		{Index: 1, Term: 1, Type: RaftEntryConfiguration},
		{Index: 1, Term: 1, Type: RaftEntryConfiguration, Data: []byte("invalid")},
	} {
		update := RaftUpdate{HardState: RaftHardState{Term: 1}, Entries: []RaftEntry{entry}}
		require.ErrorIs(t, storage.Save(update), ErrInvalidRaftUpdate)
		_, err := decodeRaftUpdate(encodeRaftUpdate(update))
		require.ErrorIs(t, err, ErrInvalidRaftState)
		_, err = EncodeRaftPacket(RaftMessage{Type: RaftAppendRequest, From: 1, To: 2, Term: 1, Request: 1, Entries: update.Entries})
		require.ErrorIs(t, err, ErrInvalidRaftMessage)
	}
	after := raftJournalImage(t, storage)
	require.Equal(t, before, after, "无效类型和配置正文不得产生持久化副作用")
	packet, err := EncodeRaftPacket(RaftMessage{Type: RaftAppendRequest, From: 1, To: 2, Term: 1, Request: 1, Entries: []RaftEntry{{Index: 1, Term: 1}}})
	require.NoError(t, err)
	for _, kind := range []byte{byte(RaftEntryConfiguration), byte(RaftEntryConfigurationFinal), 255} {
		invalid := bytes.Clone(packet)
		invalid[raftPacketHeaderBytes+20] = kind
		binary.LittleEndian.PutUint32(invalid[12:], packetChecksum(invalid))
		_, err := DecodeRaftPacket(invalid)
		require.ErrorIs(t, err, ErrInvalidRaftMessage, "完整性正确也必须校验类型与正文")
	}
}

func TestRaftEntry_InvalidRecoveryDoesNotRewrite(t *testing.T) {
	config, err := normalizeRaftConfig(raftTestConfig())
	require.NoError(t, err)
	update := RaftUpdate{HardState: RaftHardState{Term: 1}, Entries: []RaftEntry{{Index: 1, Term: 1}}}
	legacyConfig, legacyUpdate := encodeRaftConfig(config), encodeRaftUpdate(update)
	previousConfig, previousUpdate := bytes.Clone(legacyConfig), bytes.Clone(legacyUpdate)
	copy(previousConfig, "VIVIDRF2")
	copy(previousUpdate, "VIVIDRF2")
	copy(legacyConfig, "VIVIDRF1")
	copy(legacyUpdate, "VIVIDRF1")
	// 构造旧版 20 字节条目头，防止只改版本标识而仍测试新版布局。
	legacyUpdate = append(legacyUpdate[:raftUpdateHeaderBytes+20], legacyUpdate[raftUpdateHeaderBytes+21:]...)
	for _, records := range [][][]byte{
		{previousConfig},
		{encodeRaftConfig(config), previousUpdate},
		{legacyConfig},
		{encodeRaftConfig(config), legacyUpdate},
		{encodeRaftConfig(config), encodeRaftUpdate(RaftUpdate{HardState: update.HardState, Entries: []RaftEntry{{Index: 1, Term: 1, Type: 255}}})},
		{encodeRaftConfig(config), encodeRaftUpdate(RaftUpdate{HardState: update.HardState, Entries: []RaftEntry{{Index: 1, Term: 1, Type: RaftEntryConfiguration}}})},
	} {
		journal, path := createJournal(t)
		for _, record := range records {
			_, err := journal.Append(record)
			require.NoError(t, err)
		}
		require.NoError(t, journal.Close())
		before, err := os.ReadFile(path)
		require.NoError(t, err)
		_, err = OpenRaftStorage(path, config)
		require.ErrorIs(t, err, ErrInvalidRaftState)
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, before, after)
		check, err := OpenJournal(path, nil)
		require.NoError(t, err, "拒绝恢复后须释放日志锁")
		require.NoError(t, check.Close())
	}
	packet, err := EncodeRaftPacket(RaftMessage{Type: RaftAppendRequest, From: 1, To: 2, Term: 1, Request: 1, Entries: update.Entries})
	require.NoError(t, err)
	copy(packet, "VIVIDRM1")
	packet = append(packet[:raftPacketHeaderBytes+20], packet[raftPacketHeaderBytes+21:]...)
	binary.LittleEndian.PutUint32(packet[12:], packetChecksum(packet))
	_, err = DecodeRaftPacket(packet)
	require.ErrorIs(t, err, ErrInvalidRaftMessage)
}

func TestRaftEntry_ConfigurationPublicBoundaryAndInvalidApplication(t *testing.T) {
	storage, path := createRaftStorage(t)
	require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: 2}, Entries: []RaftEntry{
		{Index: 1, Term: 1}, {Index: 2, Term: 1, Type: RaftEntryConfiguration, Data: raftConfigurationPayload(t)},
	}}))
	require.NoError(t, storage.Compact(remoteSnapshot(2, 1).Data))
	before := raftJournalImage(t, storage)
	require.ErrorIs(t, storage.InstallSnapshot(remoteSnapshot(3, 1)), ErrRaftConfigurationUnsupported)
	after := raftJournalImage(t, storage)
	require.Equal(t, before, after, "仅含业务数据的远端快照不能丢弃本地配置")
	require.NoError(t, storage.Close())
	ctx := &operationTestContext{system: &operationTestSystem{ActorSystem: &raftEntryTestSystem{}}, self: &proposalRouteRef{id: 1}}
	driver := &RaftActor{opts: RaftActorOptions{Config: raftTestConfig(), Path: path, Routes: map[uint64]vivid.ActorRef{1: ctx.self}}}
	t.Cleanup(driver.close)
	driver.start(ctx)
	require.ErrorIs(t, driver.err, ErrRaftConfigurationUnsupported)
	require.Nil(t, driver.node)
	restored, err := OpenRaftStorage(path, raftTestConfig())
	require.NoError(t, err, "运行时拒绝恢复后不能保留 WAL 锁")
	require.NoError(t, restored.Close())
	for _, kind := range []RaftEntryType{RaftEntryConfiguration, RaftEntryConfigurationFinal, 255} {
		network := newRaftNetwork(t, 1)
		network.campaign(t, 1)
		node := network.nodes[1]
		proposeCommand(t, node, Command{Operation: Put, Key: "before", Value: []byte("kept")})
		index := proposeCommand(t, node, Command{Operation: Put, Key: "blocked", Value: []byte("must not run")})
		// 模拟存储或未来配置应用层交付非业务条目，即使正文是合法业务命令也不能执行。
		network.disks[1].state.entries[index-1].Type = kind
		var applied []uint64
		store, err := replayRaftStore(node, &Store{}, func(entry RaftEntry, _ Result) { applied = append(applied, entry.Index) })
		if kind == RaftEntryConfiguration || kind == RaftEntryConfigurationFinal {
			require.ErrorIs(t, err, ErrInvalidRaftConfigurationChange)
		} else {
			require.ErrorIs(t, err, ErrInvalidRaftState)
		}
		require.Equal(t, index-1, store.Index())
		require.Equal(t, []uint64{1, 2}, applied)
		_, exists := store.Get("blocked")
		require.False(t, exists)
	}
}

func TestRaftEntry_ConfigurationRejectedBeforeTermObservation(t *testing.T) {
	for _, kind := range []RaftEntryType{RaftEntryConfiguration, RaftEntryConfigurationFinal} {
		node, storage, _ := newProposalNode(t, []uint64{1, 2, 3})
		configuration, err := encodeRaftConfigurationChange(node.config, []uint64{1, 2, 4}, []uint64{3})
		require.NoError(t, err)
		packet := RaftMessage{Cluster: node.cluster, Type: RaftAppendRequest, From: 2, To: 1, Term: node.hard.Term + 100, Request: 1,
			Entries: []RaftEntry{{Index: 1, Term: 1}, {Index: 2, Term: 1, Type: kind, Data: configuration}}}
		data, err := EncodeRaftPacket(packet)
		require.NoError(t, err)
		packet, err = DecodeRaftPacket(data)
		require.NoError(t, err, "配置条目结构合法，拒绝须来自当前运行时边界")
		before, err := node.Status()
		require.NoError(t, err)
		hard, hint, saves := node.hard, node.termHint, storage.journal.Sequence()
		out, err := node.Step(packet)
		require.ErrorIs(t, err, ErrInvalidRaftMessage)
		require.Empty(t, out)
		incoming, err := node.prepareIncoming(packet)
		require.ErrorIs(t, err, ErrInvalidRaftMessage)
		require.Nil(t, incoming)
		proposal, err := node.prepareProposal([]byte("pending"))
		require.NoError(t, err)
		require.False(t, node.observePersistence(packet))
		require.False(t, proposal.revoked)
		require.NoError(t, proposal.persist())
		_, _, err = node.advanceProposal(proposal)
		require.NoError(t, err)
		after, err := node.Status()
		require.NoError(t, err)
		after.LastIndex = before.LastIndex // 唯一新增日志来自本地提案，不来自被拒绝的配置包。
		require.Equal(t, before, after)
		require.Equal(t, hard, node.hard)
		require.Equal(t, hint, node.termHint)
		require.Equal(t, saves+1, storage.journal.Sequence())
	}
}

func FuzzRaftEntry_UpdateDecode(f *testing.F) {
	f.Add(encodeRaftUpdate(RaftUpdate{HardState: RaftHardState{Term: 1}, Entries: []RaftEntry{{Index: 1, Term: 1}}}))
	f.Add(encodeRaftUpdate(RaftUpdate{HardState: RaftHardState{Term: 1}, Entries: []RaftEntry{
		{Index: 1, Term: 1, Type: RaftEntryConfiguration, Data: raftConfigurationPayload(f)},
	}}))
	f.Add(encodeRaftUpdate(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: 1}, Entries: []RaftEntry{
		{Index: 1, Term: 1, Type: RaftEntryConfiguration, Data: raftConfigurationPayload(f)},
		{Index: 2, Term: 1, Type: RaftEntryConfigurationFinal, Data: raftConfigurationPayload(f)},
	}}))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 16<<10 {
			return
		}
		update, err := decodeRaftUpdate(data)
		if err == nil {
			require.Equal(t, data, encodeRaftUpdate(update))
		}
	})
}
