package clusterstore

import (
	"crypto/sha256"
	"errors"
)

const maxRaftMessageEntries = 64

var (
	ErrRaftNotLeader      = errors.New("raft node is not the leader")
	ErrRaftNotVoter       = errors.New("raft non-voter cannot campaign")
	ErrInvalidRaftMessage = errors.New("invalid raft message")
	ErrRaftExhausted      = errors.New("raft term, index or request sequence exhausted")
	ErrRaftNodeFailed     = errors.New("raft node is unavailable after fatal failure")
)

type RaftRole uint8

const (
	RaftFollower RaftRole = iota
	RaftCandidate
	RaftLeader
)

type RaftMessageType uint8

const (
	RaftVoteRequest RaftMessageType = iota + 1
	RaftVoteResponse
	RaftAppendRequest
	RaftAppendResponse
	RaftSnapshotRequest
	RaftSnapshotResponse
	RaftReadRequest
	RaftReadResponse
)

// RaftMessage 的 Cluster 绑定初始组身份、版本、成员角色及地址锚点，不随角色变更而改变，也不提供认证。
// Append 的 Index/LogTerm 表示前一条位置/任期；Vote 表示候选者末尾位置/任期。
// 响应回显 Request；Append 成功时 Match 为本次匹配末尾，失败时 Hint 为重试位置。
// Snapshot 请求的 Index/LogTerm 与快照末尾一致，确认只表示已持久化，不代表业务已应用。
// Read 的 Request/Index 绑定一次读取确认及其提交下界，不推进复制或提交进度。
type RaftMessage struct {
	Cluster                 [sha256.Size]byte
	Type                    RaftMessageType
	Reject                  bool
	From, To, Term, Request uint64
	Index, LogTerm, Commit  uint64
	Entries                 []RaftEntry
	Snapshot                *RaftSnapshot
	Match, Hint             uint64
}

// RaftStatus 的 Leader 是本地所知信息，不保证当前仍有多数派或可执行线性一致读。
type RaftStatus struct {
	ID, Term, Leader, Commit, LastIndex, BaseIndex uint64
	ConfigurationVersion                           uint64
	Role                                           RaftRole
	Learner                                        bool
	Joint, Removed                                 bool
	Bootstrapping                                  bool // 仅接收原组复制，尚未成为成员
}

// RaftPeerStatus 暴露复制进度；SnapshotRequired 表示普通日志复制已无法补齐。
type RaftPeerStatus struct {
	ID, Match        uint64
	SnapshotRequired bool
	Learner          bool
	Bootstrapping    bool // 已登记且正在接收，尚未成为成员
}

type raftNodeStorage interface {
	Configuration() RaftConfig
	ConfigurationIndex() (uint64, error)
	configurationProgress() *raftConfigurationProgress
	snapshotConfiguration(RaftSnapshot) (*raftConfigurationProgress, error)
	State() (RaftHardState, error)
	LastIndex() (uint64, error)
	LogBase() (uint64, uint64, error)
	Term(uint64) (uint64, error)
	Entry(uint64) (RaftEntry, error)
	Save(RaftUpdate) error
	Snapshot() (RaftSnapshot, error)
	Compact([]byte) error
	InstallSnapshot(RaftSnapshot) error
	SnapshotMetadata() (RaftSnapshotMetadata, error)
}

type raftPeer struct {
	next, match             uint64
	request, previous, sent uint64
	snapshot                bool
}

// RaftNode 是串行共识核心，无后台任务、时钟或网络，不直接执行业务。
// 初始成员与已提交接纳的Learner可通过配置日志调整角色；公共新节点加入尚未开放。
// 节点间按可信、非 Byzantine 故障模型复制；成员身份与日志校验不是多数派授权证明。
// 独占 storage，调用方不得并行访问或修改它；出站消息归调用方所有，错误时不发送消息。
// 调用方负责竞选退避、心跳周期及传输，不能将本地 Propose 成功视为已经提交。
type RaftNode struct {
	configuration *raftConfigurationProgress
	storage       raftNodeStorage
	config        RaftConfig
	members       []uint64 // 已发布配置的成员，与复制目标及只含投票成员的多数派边界分开
	bootstrap     []uint64 // 已提交登记中的待接纳编号，不进入成员或多数派集合
	bootstrapNext int      // 每次广播只为一个待接纳副本构造有界批次
	targets       []uint64 // 当前成员优先，其后为待接纳副本，不参与角色或多数派判断
	cluster       [sha256.Size]byte
	hard          RaftHardState
	role          RaftRole
	leader        uint64
	sequence      uint64
	votes         map[uint64]bool
	peers         map[uint64]*raftPeer
	failed        error
	read          *raftReadRound
	pending       *raftPersistence
	termHint      uint64 // 已校验但尚未持久化的任期，只能用于停止旧角色，不能授予新权限
}

func NewRaftNode(storage *RaftStorage) (*RaftNode, error) {
	if storage == nil {
		return nil, ErrJournalClosed
	}
	return newRaftNode(storage)
}

func newRaftNode(storage raftNodeStorage) (*RaftNode, error) {
	config, err := normalizeRaftConfig(storage.Configuration())
	if err != nil {
		return nil, err
	}
	hard, err := storage.State()
	if err != nil {
		return nil, err
	}
	members := raftMembers(config)
	node := &RaftNode{storage: storage, config: config, members: members, targets: members, hard: hard, cluster: raftGroupToken(config), peers: make(map[uint64]*raftPeer)}
	if err := node.refreshConfiguration(); err != nil {
		return nil, err
	}
	return node, nil
}

func (n *RaftNode) Status() (RaftStatus, error) {
	if err := n.available(); err != nil {
		return RaftStatus{}, err
	}
	last, err := n.storage.LastIndex()
	if err != nil {
		return RaftStatus{}, n.fail(err)
	}
	base, _, err := n.storage.LogBase()
	if err != nil {
		return RaftStatus{}, n.fail(err)
	}
	return RaftStatus{ID: n.config.NodeID, Term: n.hard.Term, Leader: n.leader, Commit: n.hard.Commit, LastIndex: last, BaseIndex: base, ConfigurationVersion: n.configurationVersion(), Role: n.role, Learner: n.member(n.config.NodeID) && !n.quorum().voter(n.config.NodeID), Removed: !n.member(n.config.NodeID) && !n.bootstrapping(), Bootstrapping: n.bootstrapping(), Joint: n.configuration != nil && n.configuration.jointIndex != 0}, nil
}

func (n *RaftNode) Peers() ([]RaftPeerStatus, error) {
	if err := n.available(); err != nil {
		return nil, err
	}
	var result []RaftPeerStatus
	for _, id := range n.targets {
		if peer := n.peers[id]; peer != nil {
			bootstrap := n.bootstrapReplica(id)
			result = append(result, RaftPeerStatus{ID: id, Match: peer.match, SnapshotRequired: peer.snapshot, Learner: !bootstrap && !n.quorum().voter(id), Bootstrapping: bootstrap})
		}
	}
	return result, nil
}

// Campaign 由上层在选举超时后调用，自投票刷盘后才发送请求；Follower 重启从未当选状态开始。
func (n *RaftNode) Campaign() ([]RaftMessage, error) {
	hard, last, term, entries, err := n.campaignUpdate()
	if err != nil {
		return nil, err
	}
	if err := n.save(hard, entries); err != nil {
		return nil, err
	}
	return n.campaignMessages(last, term)
}

// Heartbeat 发送有界日志批次或重试未确认批次，不累计内部发送队列。
func (n *RaftNode) Heartbeat() ([]RaftMessage, error) {
	if err := n.writable(); err != nil {
		return nil, err
	}
	if n.role != RaftLeader {
		return nil, ErrRaftNotLeader
	}
	return n.broadcast()
}

// Propose 保存一个非空负载并开始复制，返回分配的位置；空负载保留给选举空操作。
// 返回成功只保证本地保存，调用方应以 Commit 和已应用结果确认业务完成。
// 本地保存后推进提交或广播失败时仍返回该位置，错误不能证明命令未生效。
func (n *RaftNode) Propose(data []byte) (uint64, []RaftMessage, error) {
	if err := n.writable(); err != nil {
		return 0, nil, err
	}
	if n.role != RaftLeader {
		return 0, nil, ErrRaftNotLeader
	}
	if len(data) == 0 || len(data) > maxRaftEntryBytes {
		return 0, nil, ErrInvalidRaftUpdate
	}
	last, err := n.storage.LastIndex()
	if err != nil {
		return 0, nil, n.fail(err)
	}
	if last == ^uint64(0) {
		return 0, nil, ErrRaftExhausted
	}
	index := last + 1
	if err := n.saveLocalEntry(RaftEntry{Index: index, Term: n.hard.Term, Data: data}); err != nil {
		return 0, nil, err
	}
	if err := n.advanceCommit(); err != nil {
		return index, nil, err
	}
	messages, err := n.broadcast()
	return index, messages, err
}

// Step 处理一个完整消息，所有必要刷盘完成后才返回应答；拒绝组身份或成员不匹配的消息。
func (n *RaftNode) Step(m RaftMessage) ([]RaftMessage, error) {
	if err := n.available(); err != nil {
		return nil, err
	}
	if !n.validMessage(m) {
		return nil, ErrInvalidRaftMessage
	}
	if err := n.writable(); err != nil {
		return nil, err
	}
	if err := n.observeTerm(m.Term); err != nil {
		return nil, err
	}
	if m.Term < n.hard.Term {
		if m.Type == RaftVoteRequest || m.Type == RaftAppendRequest || m.Type == RaftSnapshotRequest || m.Type == RaftReadRequest {
			typeID := RaftVoteResponse
			index := uint64(0)
			if m.Type == RaftAppendRequest {
				typeID = RaftAppendResponse
				index = m.Index
			}
			if m.Type == RaftSnapshotRequest {
				typeID, index = RaftSnapshotResponse, m.Index
			}
			if m.Type == RaftReadRequest {
				typeID, index = RaftReadResponse, m.Index
			}
			reply := n.message(typeID, m.From, m.Request, index, 0)
			reply.Reject = true
			return []RaftMessage{reply}, nil
		}
		return nil, nil
	}
	switch m.Type {
	case RaftVoteRequest:
		return n.vote(m)
	case RaftVoteResponse:
		if n.electionVote(m) {
			return n.becomeLeader()
		}
	case RaftAppendRequest:
		return n.appendRequest(m)
	case RaftAppendResponse:
		return n.appendResponse(m)
	case RaftSnapshotRequest:
		return n.snapshotRequest(m)
	case RaftSnapshotResponse:
		return n.snapshotResponse(m)
	case RaftReadRequest:
		return n.readRequest(m), nil
	case RaftReadResponse:
		n.readResponse(m)
	}
	return nil, nil
}

// Committed 返回 after 之后的有界已提交日志副本，调用方在成功应用后自行推进位置。
// 空负载也必须推进应用位置；若 after 落后于压缩基准，先恢复快照。
func (n *RaftNode) Committed(after uint64) ([]RaftEntry, error) {
	if err := n.available(); err != nil {
		return nil, err
	}
	base, _, err := n.storage.LogBase()
	if err != nil {
		return nil, n.fail(err)
	}
	if after < base {
		return nil, ErrRaftCompacted
	}
	if after > n.hard.Commit {
		return nil, ErrInvalidRaftUpdate
	}
	var entries []RaftEntry
	size := raftUpdateHeaderBytes
	for after < n.hard.Commit && len(entries) < maxRaftMessageEntries {
		entry, err := n.storage.Entry(after + 1)
		if err != nil {
			return nil, n.fail(err)
		}
		if size+raftEntryHeaderBytes+len(entry.Data) > maxJournalRecordBytes {
			break
		}
		entries = append(entries, entry)
		size += raftEntryHeaderBytes + len(entry.Data)
		after++
	}
	return entries, nil
}

func (n *RaftNode) vote(m RaftMessage) ([]RaftMessage, error) {
	hard, reply, err := n.voteUpdate(m, n.hard)
	if err == nil && !reply.Reject {
		err = n.save(hard, nil)
	}
	if err != nil {
		return nil, err
	}
	return []RaftMessage{reply}, nil
}

func (n *RaftNode) becomeLeader() ([]RaftMessage, error) {
	hard, last, entries, err := n.leaderUpdate()
	if err != nil {
		return nil, err
	}
	if err := n.save(hard, entries); err != nil {
		return nil, n.fail(err)
	}
	return n.leaderMessages(last)
}

func (n *RaftNode) appendRequest(m RaftMessage) ([]RaftMessage, error) {
	n.follow(m.From)
	hard, reply, err := n.appendUpdate(m, n.hard)
	if err == nil && !reply.Reject {
		err = n.save(hard, m.Entries)
	}
	if err != nil {
		return nil, err
	}
	return []RaftMessage{reply}, nil
}

func (n *RaftNode) appendResponse(m RaftMessage) ([]RaftMessage, error) {
	peer, out, err := n.acknowledgeAppend(m)
	if err != nil || peer == nil {
		return out, err
	}
	before := n.hard.Commit
	if err := n.advanceCommit(); err != nil {
		return nil, err
	}
	return n.afterAppendResponse(m.From, n.hard.Commit != before)
}

// acknowledgeAppend 只接纳当前复制批次的确认，不提前发布提交位置。
func (n *RaftNode) acknowledgeAppend(m RaftMessage) (*raftPeer, []RaftMessage, error) {
	if n.role != RaftLeader {
		return nil, nil, nil
	}
	peer := n.peers[m.From]
	if peer == nil || peer.snapshot || peer.request == 0 || m.Request != peer.request || m.Index != peer.previous {
		return nil, nil, nil
	}
	if m.Reject {
		// 待接纳副本可能已压缩并重启；向前提示只改变探测位置，不确认跳过的日志。
		forward := n.bootstrapReplica(m.From) && peer.previous != ^uint64(0) && m.Hint > peer.previous+1
		if peer.previous <= peer.match && !forward {
			return nil, nil, nil
		}
		last, err := n.storage.LastIndex()
		if err != nil {
			return nil, nil, n.fail(err)
		}
		hint := m.Hint
		if hint == 0 {
			hint = max(uint64(1), peer.previous)
		}
		limit := last
		if forward && limit != ^uint64(0) {
			limit++ // 可探测本地末尾；后续请求仍须核对前一条任期。
		}
		if hint > limit {
			hint = limit
		}
		peer.next = max(peer.match+1, hint)
		peer.request = 0
		out, err := n.sendAppend(m.From)
		return nil, out, err
	}
	if m.Match != peer.sent {
		return nil, nil, ErrInvalidRaftMessage
	}
	peer.match = max(peer.match, m.Match)
	peer.request = 0
	if peer.match == ^uint64(0) {
		peer.next = peer.match
	} else {
		peer.next = peer.match + 1
	}
	return peer, nil, nil
}

func (n *RaftNode) afterAppendResponse(id uint64, committed bool) ([]RaftMessage, error) {
	if committed {
		return n.broadcast()
	}
	last, err := n.storage.LastIndex()
	if err != nil {
		return nil, n.fail(err)
	}
	if peer := n.peers[id]; peer != nil && peer.match < last {
		return n.sendAppend(id)
	}
	return nil, nil
}

func (n *RaftNode) advanceCommit() error {
	index, err := n.commitIndex()
	if err != nil || index == n.hard.Commit {
		return err
	}
	hard := n.hard
	hard.Commit = index
	return n.save(hard, nil)
}

func (n *RaftNode) commitIndex() (uint64, error) {
	last, err := n.storage.LastIndex()
	if err != nil {
		return 0, n.fail(err)
	}
	if last <= n.hard.Commit {
		return n.hard.Commit, nil
	}
	index := n.quorum().matched(n.config.NodeID, last, n.peers)
	if index <= n.hard.Commit {
		return n.hard.Commit, nil
	}
	term, err := n.storage.Term(index)
	if err != nil {
		return 0, n.fail(err)
	}
	if term != n.hard.Term {
		return n.hard.Commit, nil
	}
	return index, nil
}

func (n *RaftNode) broadcast() ([]RaftMessage, error) {
	if n.role != RaftLeader {
		return nil, nil
	}
	var messages []RaftMessage
	for _, id := range n.members {
		if id == n.config.NodeID {
			continue
		}
		out, err := n.sendAppend(id)
		if err != nil {
			return nil, err
		}
		messages = append(messages, out...)
	}
	if len(n.bootstrap) != 0 {
		id := n.bootstrap[n.bootstrapNext]
		n.bootstrapNext = (n.bootstrapNext + 1) % len(n.bootstrap)
		if n.bootstrapReplica(id) {
			out, err := n.sendAppend(id)
			if err != nil {
				return nil, err
			}
			messages = append(messages, out...)
		}
	}
	return messages, nil
}

func (n *RaftNode) sendAppend(id uint64) ([]RaftMessage, error) {
	peer := n.peers[id]
	base, _, err := n.storage.LogBase()
	if err != nil {
		return nil, n.fail(err)
	}
	if peer.next <= base || !n.config.member(n.config.NodeID) && n.bootstrapReplica(id) && peer.match == 0 {
		peer.snapshot = true
		return nil, nil
	}
	peer.snapshot = false
	previous := peer.next - 1
	if peer.match == ^uint64(0) {
		previous = peer.match
	}
	last, err := n.storage.LastIndex()
	if err != nil {
		return nil, n.fail(err)
	}
	request := peer.request
	if request != 0 {
		// 重发同一批次，避免高频提案或心跳持续作废仍在途的确认。
		previous, last = peer.previous, peer.sent
	} else {
		if n.sequence == ^uint64(0) {
			return nil, n.fail(ErrRaftExhausted)
		}
		n.sequence++
		request = n.sequence
	}
	term, err := n.storage.Term(previous)
	if err != nil {
		return nil, n.fail(err)
	}
	m := n.message(RaftAppendRequest, id, request, previous, term)
	m.Commit = n.hard.Commit
	size := raftPacketHeaderBytes
	for index := previous + 1; previous != ^uint64(0) && index <= last && len(m.Entries) < maxRaftMessageEntries; index++ {
		entry, err := n.storage.Entry(index)
		if err != nil {
			return nil, n.fail(err)
		}
		if size+raftEntryHeaderBytes+len(entry.Data) > maxRaftPacketBytes {
			break
		}
		m.Entries = append(m.Entries, entry)
		size += raftEntryHeaderBytes + len(entry.Data)
		if index == ^uint64(0) {
			break
		}
	}
	peer.request, peer.previous, peer.sent = m.Request, previous, previous+uint64(len(m.Entries))
	return []RaftMessage{m}, nil
}

func (n *RaftNode) message(kind RaftMessageType, to, request, index, term uint64) RaftMessage {
	return RaftMessage{Cluster: n.cluster, Type: kind, From: n.config.NodeID, To: to, Term: n.hard.Term, Request: request, Index: index, LogTerm: term}
}

func (n *RaftNode) follow(leader uint64) {
	n.role, n.leader = RaftFollower, leader
	n.votes = nil
	n.read = nil
	clear(n.peers)
}

func (n *RaftNode) observeTerm(term uint64) error {
	if term <= n.hard.Term {
		return nil
	}
	hard := n.hard
	hard.Term, hard.Vote = term, 0
	if err := n.save(hard, nil); err != nil {
		return err
	}
	n.follow(0)
	return nil
}

func (n *RaftNode) available() error {
	if n.failed != nil {
		return errors.Join(ErrRaftNodeFailed, n.failed)
	}
	_, err := n.storage.State()
	if err != nil {
		return n.fail(err)
	}
	return nil
}

func (n *RaftNode) fail(err error) error { n.failed = err; return err }

// saveLocalEntry 保存本任期的新条目；单投票成员自身构成多数派，追加与提交共用一次刷盘。
// 多投票成员仍由复制确认推进提交，不能以本地追加替代多数派。
func (n *RaftNode) saveLocalEntry(entry RaftEntry) error {
	hard := n.hard
	if n.quorum().single(n.config.NodeID) {
		hard.Commit = entry.Index
	}
	return n.save(hard, []RaftEntry{entry})
}

func (n *RaftNode) save(hard RaftHardState, entries []RaftEntry) error {
	err := n.storage.Save(RaftUpdate{HardState: hard, Entries: entries})
	if err != nil {
		return n.saveError(err)
	}
	n.hard = hard
	return n.refreshConfiguration()
}

func (n *RaftNode) saveError(err error) error {
	if !errors.Is(err, ErrRaftCapacity) && !errors.Is(err, ErrJournalCapacity) && !errors.Is(err, ErrInvalidRaftUpdate) {
		n.fail(err)
	}
	return err
}

func (n *RaftNode) validMessage(m RaftMessage) bool {
	if m.Cluster != n.cluster || m.To != n.config.NodeID || m.From == n.config.NodeID || m.Term == 0 {
		return false
	}
	if n.bootstrapping() && m.Type != RaftAppendRequest && m.Type != RaftSnapshotRequest {
		return false
	}
	if !n.quorum().voter(m.From) {
		if m.Type == RaftSnapshotRequest && m.Snapshot != nil && n.snapshotSource(m.From, *m.Snapshot) != "" {
			return validRaftMessage(m)
		}
		if n.bootstrapReplica(m.From) {
			// 待接纳副本只确认本任 Leader 的在途复制，不能以高任期撤销其权限。
			return n.validBootstrapResponse(m) && validRaftMessage(m)
		}
		// 本地 Learner 视图可能落后于远端晋升，已登记成员可请求选票及补齐日志或快照。
		// 请求准入不改变竞选资格或计票集合；选票和读确认仍按已发布角色校验。
		if !n.member(m.From) || m.Type != RaftVoteRequest && m.Type != RaftAppendRequest && m.Type != RaftAppendResponse && m.Type != RaftSnapshotRequest && m.Type != RaftSnapshotResponse {
			return false
		}
	}
	progress := n.configuration
	for _, entry := range m.Entries {
		if entry.Type == RaftEntryLearnerAdmission {
			r, err := decodeLearnerAdmission(entry.Data)
			if err != nil || r.term != entry.Term || checkLearnerReservationIdentity(n.config, r.reservation.encode()) != nil || n.config.Bootstrap != nil && n.config.NodeID == r.reservation.ID && (r.reservation.Address != n.config.Bootstrap.Address || r.reservation.DataCenter != n.config.Bootstrap.DataCenter) {
				return false
			}
			// 同批后续配置可引用已经提交的接纳；这不改变发送方或本地成员准入。
			if entry.Index <= m.Commit {
				copy := raftConfigurationProgress{}
				if progress != nil {
					copy = *progress
				}
				copy.admitted = append(append([]raftLearnerAdmission(nil), copy.admitted...), r)
				progress = &copy
			}
			continue
		}
		if entry.Type != RaftEntryNormal {
			record, err := decodeRaftConfigurationChange(entry.Data)
			if err != nil || record.Group != raftGroupIdentity(n.config) || !supportsRaftConfiguration(n.config, progress, record.Voters, record.Learners) {
				return false
			}
		}
	}
	if m.Type == RaftSnapshotRequest && m.Snapshot != nil && !n.acceptSnapshotConfiguration(*m.Snapshot) {
		return false
	}
	return validRaftMessage(m)
}

func validRaftMessage(m RaftMessage) bool {
	if m.From == 0 || m.To == 0 || m.From == m.To || m.Term == 0 {
		return false
	}
	if m.Snapshot != nil && m.Type != RaftSnapshotRequest {
		return false
	}
	switch m.Type {
	case RaftVoteRequest:
		return m.Request == 0 && m.LogTerm <= m.Term && (m.Index == 0) == (m.LogTerm == 0) && m.Commit == 0 && len(m.Entries) == 0 && !m.Reject && m.Match == 0 && m.Hint == 0
	case RaftVoteResponse:
		return m.Request == 0 && m.Index == 0 && m.LogTerm == 0 && m.Commit == 0 && len(m.Entries) == 0 && m.Match == 0 && m.Hint == 0
	case RaftAppendResponse:
		return m.Request != 0 && m.LogTerm == 0 && m.Commit == 0 && len(m.Entries) == 0 && (m.Reject && m.Match == 0 || !m.Reject && m.Hint == 0)
	case RaftSnapshotRequest:
		return m.Request != 0 && m.Snapshot != nil && m.Index == m.Snapshot.Index && m.LogTerm == m.Snapshot.Term && m.LogTerm <= m.Term && m.Commit == 0 && len(m.Entries) == 0 && !m.Reject && m.Match == 0 && m.Hint == 0 && validateRaftSnapshot(*m.Snapshot) == nil
	case RaftSnapshotResponse:
		return m.Request != 0 && m.Index != 0 && m.LogTerm == 0 && m.Commit == 0 && len(m.Entries) == 0 && m.Hint == 0 && (m.Reject && m.Match == 0 || !m.Reject && m.Match == m.Index)
	case RaftReadRequest, RaftReadResponse:
		return m.Request != 0 && m.Index != 0 && m.LogTerm == 0 && m.Commit == 0 && len(m.Entries) == 0 && m.Hint == 0 && m.Match == 0 && (m.Type == RaftReadResponse || !m.Reject)
	case RaftAppendRequest:
		if m.Request == 0 || m.LogTerm > m.Term || (m.Index == 0) != (m.LogTerm == 0) || len(m.Entries) > maxRaftMessageEntries || m.Reject || m.Match != 0 || m.Hint != 0 {
			return false
		}
		index, term, size := m.Index, m.LogTerm, raftUpdateHeaderBytes
		for _, entry := range m.Entries {
			if index == ^uint64(0) || entry.Index != index+1 || entry.Term == 0 || entry.Term < term || entry.Term > m.Term || !validRaftEntry(entry) {
				return false
			}
			index, term = entry.Index, entry.Term
			size += raftEntryHeaderBytes + len(entry.Data)
			if size > maxJournalRecordBytes {
				return false
			}
		}
		return true
	}
	return false
}
