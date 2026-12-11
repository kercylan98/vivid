package clusterstore

import "errors"

// raftIncoming 只保存一次入站授票或复制的完成动作，不借用请求的日志负载。
type raftIncoming struct {
	raftPersistence
	reply    RaftMessage
	activity bool
}

func (n *RaftNode) prepareIncoming(m RaftMessage) (*raftIncoming, error) {
	if err := n.available(); err != nil {
		return nil, err
	}
	if !n.validMessage(m) || m.Type != RaftVoteRequest && m.Type != RaftAppendRequest {
		return nil, ErrInvalidRaftMessage
	}
	if n.pending != nil {
		return nil, ErrRaftStorageBusy
	}
	hard := n.hard
	if term := max(m.Term, n.termHint); term > hard.Term {
		hard.Term, hard.Vote = term, 0
		n.termHint = term
		n.follow(0) // 观察只撤销旧角色；硬状态与应答须等待本次刷盘。
	}
	incoming := new(raftIncoming)
	var entries []RaftEntry
	var err error
	if m.Term < hard.Term {
		kind := RaftVoteResponse
		if m.Type == RaftAppendRequest {
			kind = RaftAppendResponse
		}
		incoming.reply = n.message(kind, m.From, m.Request, m.Index, 0)
		if m.Type == RaftVoteRequest {
			incoming.reply.Index = 0
		}
		incoming.reply.Term, incoming.reply.Reject = hard.Term, true
	} else if m.Type == RaftVoteRequest {
		hard, incoming.reply, err = n.voteUpdate(m, hard)
	} else {
		n.follow(m.From)
		hard, incoming.reply, err = n.appendUpdate(m, hard)
		if !incoming.reply.Reject {
			entries = m.Entries
		}
	}
	if err == nil {
		incoming.activity = m.Term == hard.Term && (m.Type == RaftAppendRequest || !incoming.reply.Reject)
		err = n.preparePersistence(&incoming.raftPersistence, hard, entries)
	}
	if err != nil {
		return nil, err
	}
	return incoming, nil
}

func (n *RaftNode) advanceIncoming(incoming *raftIncoming) ([]RaftMessage, error) {
	if incoming == nil {
		return nil, ErrInvalidRaftUpdate
	}
	if err := n.advancePersistence(&incoming.raftPersistence); err != nil {
		return nil, err
	}
	if n.termHint > n.hard.Term {
		return nil, nil // 新任期正文即使被入口拒绝，也不能再发送旧任期的授票或复制确认。
	}
	return []RaftMessage{incoming.reply}, nil
}

// voteUpdate 与 appendUpdate 共用同步及分离路径的校验，只构造变更，不保存硬状态。
func (n *RaftNode) voteUpdate(m RaftMessage, hard RaftHardState) (RaftHardState, RaftMessage, error) {
	reply := n.message(RaftVoteResponse, m.From, 0, 0, 0)
	reply.Term = hard.Term
	last, err := n.storage.LastIndex()
	if err != nil {
		return hard, reply, n.fail(err)
	}
	term, err := n.storage.Term(last)
	if err != nil {
		return hard, reply, n.fail(err)
	}
	// Learner 的本地配置可能尚未收到晋升，仍须保存每任期唯一选票以支持配置恢复。
	// 选票是否有效由候选者的已发布投票集合决定，本地不因此获得竞选资格。
	reply.Reject = !(n.member(n.config.NodeID) && (hard.Vote == 0 || hard.Vote == m.From) && (m.LogTerm > term || m.LogTerm == term && m.Index >= last))
	if !reply.Reject {
		hard.Vote = m.From
	}
	return hard, reply, nil
}

func (n *RaftNode) appendUpdate(m RaftMessage, hard RaftHardState) (RaftHardState, RaftMessage, error) {
	reply := n.message(RaftAppendResponse, m.From, m.Request, m.Index, 0)
	reply.Term = hard.Term
	last, err := n.storage.LastIndex()
	if err != nil {
		return hard, reply, n.fail(err)
	}
	base, _, err := n.storage.LogBase()
	if err != nil {
		return hard, reply, n.fail(err)
	}
	previousTerm, err := n.storage.Term(m.Index)
	if errors.Is(err, ErrRaftEntryMissing) || errors.Is(err, ErrRaftCompacted) || err == nil && previousTerm != m.LogTerm {
		reply.Reject = true
		reply.Hint = max(uint64(1), m.Index)
		if m.Index > last && last != ^uint64(0) {
			reply.Hint = last + 1
		}
		if m.Index < base && base != ^uint64(0) {
			reply.Hint = base + 1
		}
		return hard, reply, nil
	}
	if err != nil {
		return hard, reply, n.fail(err)
	}
	reply.Match = m.Index + uint64(len(m.Entries))
	hard.Commit = max(hard.Commit, min(m.Commit, reply.Match))
	return hard, reply, nil
}
