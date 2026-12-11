package clusterstore

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/kercylan98/vivid/internal/serialization"
	"github.com/stretchr/testify/require"
)

func TestRaftControlDiscovery_AppliedAndCodec(t *testing.T) {
	a, _, ctx, _ := confirmationFixture(t)
	request := &RaftControlRequest{Group: a.node.cluster, Operation: RaftControlDiscover}
	before := a.node.hard
	a.control(ctx, request, time.Now())
	response := operationReply(t, ctx).(*RaftControlResponse)
	require.NoError(t, response.Err())
	require.Equal(t, a.applied, response.Index)
	members, err := RaftControlRegistration(a.node.config, response)
	require.NoError(t, err)
	require.Len(t, members, 2)
	require.Equal(t, before, a.node.hard)
	for _, message := range []any{request, response} {
		w := serialization.NewWriter()
		if r, ok := message.(*RaftControlRequest); ok {
			require.NoError(t, r.Encode(w, r))
			var decoded RaftControlRequest
			require.NoError(t, decoded.Decode(serialization.NewReader(w.Bytes()), &decoded))
			require.Equal(t, *r, decoded)
		} else {
			require.NoError(t, response.Encode(w, response))
			var decoded RaftControlResponse
			require.NoError(t, decoded.Decode(serialization.NewReader(w.Bytes()), &decoded))
			require.Equal(t, *response, decoded)
			for length := range len(w.Bytes()) {
				require.Error(t, decoded.Decode(serialization.NewReader(w.Bytes()[:length]), &decoded))
			}
		}
	}
	members[0].Address = "changed:9101"
	record := a.store.records[memberRegistrationKey]
	response.Value[0] ^= 1
	require.Equal(t, record.Value, a.store.records[memberRegistrationKey].Value)
	require.False(t, bytes.Equal(response.Value, record.Value))
	wrong := *request
	wrong.Group[0] ^= 1
	a.control(ctx, &wrong, time.Now())
	rejected := operationReply(t, ctx).(*RaftControlResponse)
	require.Error(t, rejected.Err())
	require.Empty(t, rejected.Value)
}

func TestRaftControlDiscovery_RejectsInvalid(t *testing.T) {
	a, _, ctx, _ := confirmationFixture(t)
	a.control(ctx, &RaftControlRequest{Group: a.node.cluster, Operation: RaftControlDiscover}, time.Now())
	r := operationReply(t, ctx).(*RaftControlResponse)
	for _, change := range []func(*RaftControlResponse){
		func(r *RaftControlResponse) { r.Group[0] ^= 1 },
		func(r *RaftControlResponse) { r.Revision = 0 },
		func(r *RaftControlResponse) { r.Index = r.Revision - 1 },
		func(r *RaftControlResponse) { r.Value = r.Value[:len(r.Value)-1] },
		func(r *RaftControlResponse) { r.Operation = RaftControlLocate },
		func(r *RaftControlResponse) { r.Applied = true },
	} {
		invalid := *r
		change(&invalid)
		_, err := RaftControlRegistration(a.node.config, &invalid)
		require.ErrorIs(t, err, ErrInvalidRaftControl)
	}
	wrong := a.node.config
	wrong.Registration = append([]RegisteredMember(nil), wrong.Registration...)
	wrong.Registration[0].Address = "different:9101"
	_, err := RaftControlRegistration(wrong, r)
	require.Error(t, err)
	wrong.Registration = nil
	_, err = RaftControlRegistration(wrong, r)
	require.Error(t, err)
	require.False(t, (&RaftControlRequest{Group: a.node.cluster, Operation: RaftControlExecute, Command: Command{Operation: Put, Key: "key"}}).valid())
}

func TestRaftControlDiscovery_MaximumRegistration(t *testing.T) {
	initial := RaftConfig{GroupID: "discover", NodeID: 1, Voters: []uint64{1}, Registration: []RegisteredMember{{ID: 1, Address: "node-a:9101"}}}
	group, err := RaftControlGroup(initial)
	require.NoError(t, err)
	members := append([]RegisteredMember(nil), initial.Registration...)
	for id := 2; id <= maxRaftMembers; id++ {
		members = append(members, RegisteredMember{ID: uint64(id), Address: fmt.Sprintf("node-%d:9101", id)})
	}
	command, err := RegisterMembersCommand(1, members)
	require.NoError(t, err)
	response := &RaftControlResponse{Group: group, Node: 1, Operation: RaftControlDiscover, Revision: 2, Index: 2, Value: command.Value}
	w := serialization.NewWriter()
	require.NoError(t, response.Encode(w, response))
	var decoded RaftControlResponse
	require.NoError(t, decoded.Decode(serialization.NewReader(w.Bytes()), &decoded))
	actual, err := RaftControlRegistration(initial, &decoded)
	require.NoError(t, err)
	require.Equal(t, members, actual)
	decoded.Value[0] ^= 1
	require.Equal(t, members, actual, "返回成员不借用网络负载")
}
