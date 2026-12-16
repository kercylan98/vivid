package clusterstore

import (
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/serialization"
	"github.com/stretchr/testify/require"
)

func TestVirtualValidation_StateAndCodec(t *testing.T) {
	store := new(Store)
	owner, err := NewVirtualOwner("127.0.0.1:9001")
	require.NoError(t, err)
	session, ok := applyVirtualSession(t, store, VirtualSession{Owner: owner, FailureTimeout: time.Second})
	require.True(t, ok)
	change, err := ClaimVirtualOwnership("worker/a", "name/b", owner, 0)
	require.NoError(t, err)
	result, err := store.Apply(store.Index()+1, change.Request(0).Command)
	require.NoError(t, err)
	require.True(t, result.Applied)
	ownership := VirtualOwnership{Kind: "worker/a", Name: "name/b", Owner: owner, Generation: result.Revision}
	guard, err := VirtualOwnershipValidation(ownership)
	require.NoError(t, err)
	require.True(t, validOwnershipValidation(guard))
	require.True(t, store.validateOwnership(guard))
	group, err := RaftControlGroup(RaftConfig{GroupID: "guard", NodeID: 1, Voters: []uint64{1}})
	require.NoError(t, err)
	request := &RaftControlRequest{Group: group, Node: 1, Operation: RaftControlValidate, Command: guard}
	w := serialization.NewWriter()
	require.NoError(t, request.Encode(w, request))
	var decoded RaftControlRequest
	require.NoError(t, decoded.Decode(serialization.NewReader(w.Bytes()), &decoded))
	require.Equal(t, *request, decoded)
	for size := range len(w.Bytes()) {
		previous := *request
		require.Error(t, decoded.Decode(serialization.NewReader(w.Bytes()[:size]), &previous))
		require.Equal(t, *request, previous)
	}
	for _, mutate := range []func(*Command){
		func(c *Command) { c.Key = "ordinary-key" },
		func(c *Command) { c.Key = "virtual:worker%2fa/name%2fb" },
		func(c *Command) { c.ExpectedRevision = 0 },
		func(c *Command) { c.Operation = Put },
		func(c *Command) { c.Value = nil },
	} {
		copy := guard
		mutate(&copy)
		require.False(t, validOwnershipValidation(copy))
	}
	wrong := guard
	wrong.ExpectedRevision++
	require.False(t, store.validateOwnership(wrong))
	other, err := NewVirtualOwner(owner.Address)
	require.NoError(t, err)
	wrong = guard
	wrong.Value = encodeVirtualOwner(other)
	require.False(t, store.validateOwnership(wrong), "同地址的新实例不能复用旧归属")
	session.Fenced = true
	_, ok = applyVirtualSession(t, store, session)
	require.True(t, ok)
	require.False(t, store.validateOwnership(guard), "归属仍存在时，已封禁会话也不能授权")
	delete(store.records, VirtualSessionKey(owner.InstanceID))
	require.False(t, store.validateOwnership(guard))
	for _, exists := range []bool{false, true} {
		response := &RaftControlResponse{Group: group, Node: 1, Operation: RaftControlValidate, Index: 10, Term: 1, Exists: exists}
		if exists {
			response.Revision = ownership.Generation
		}
		w := serialization.NewWriter()
		require.NoError(t, response.Encode(w, response))
		var actual RaftControlResponse
		require.NoError(t, actual.Decode(serialization.NewReader(w.Bytes()), &actual))
		require.Equal(t, *response, actual)
		actual.Value = []byte("unexpected")
		require.False(t, actual.valid())
	}
}

type validationReadContext struct {
	*readTestContext
	responses []*RaftControlResponse
}

func (c *validationReadContext) Tell(_ vivid.ActorRef, message vivid.Message) {
	c.responses = append(c.responses, message.(*RaftControlResponse))
}

func (c *validationReadContext) Reply(message vivid.Message) { c.Tell(c.sender, message) }

func TestRaftControlValidate_MajorityAndCurrentView(t *testing.T) {
	for _, fence := range []bool{false, true} {
		t.Run(map[bool]string{false: "valid", true: "fenced_during_confirmation"}[fence], func(t *testing.T) {
			a, original, network := newReadDriver(t, 3)
			a.opts.Config = a.node.config
			ctx := &validationReadContext{readTestContext: original}
			owner, err := NewVirtualOwner("127.0.0.1:9001")
			require.NoError(t, err)
			guard, err := VirtualOwnershipValidation(VirtualOwnership{Kind: "worker", Name: "one", Owner: owner, Generation: a.applied})
			require.NoError(t, err)
			session := VirtualSession{Owner: owner, FailureTimeout: time.Second}
			command, err := session.Command()
			require.NoError(t, err)
			// 构造已应用视图；本用例只驱动读取确认，不伪造多数派回执。
			a.store.records = map[string]Record{guard.Key: {Value: guard.Value, Revision: guard.ExpectedRevision}, command.Key: {Value: command.Value, Revision: a.applied}}
			a.control(ctx, &RaftControlRequest{Group: a.node.cluster, Node: 1, Operation: RaftControlValidate, Command: guard}, time.Now())
			a.checkReads(ctx)
			require.Empty(t, ctx.responses)
			require.Len(t, a.reads, 1)
			if fence {
				session.Fenced, session.Revision = true, a.applied
				command, err = session.Command()
				require.NoError(t, err)
				a.store.records[command.Key] = Record{Value: command.Value, Revision: a.applied}
			}
			probe, err := DecodeRaftPacket(ctx.system.mailbox.envelopes[0].Message().(*RaftWire).Data)
			require.NoError(t, err)
			out, err := network.nodes[probe.To].Step(probe)
			require.NoError(t, err)
			_, err = a.node.Step(out[0])
			require.NoError(t, err)
			a.checkReads(ctx)
			require.Len(t, ctx.responses, 1)
			require.NoError(t, ctx.responses[0].Err())
			require.Equal(t, !fence, ctx.responses[0].Exists)
			require.True(t, ctx.responses[0].valid())
		})
	}
}
