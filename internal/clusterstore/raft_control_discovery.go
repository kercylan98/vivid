package clusterstore

// RaftControlRegistration 核对原组锚点并返回独立的已应用联络表，不证明多数派或持续健康。
func RaftControlRegistration(initial RaftConfig, response *RaftControlResponse) ([]RegisteredMember, error) {
	group, err := RaftControlGroup(initial)
	if err != nil || len(initial.Registration) == 0 || response == nil || !response.valid() || response.Operation != RaftControlDiscover || response.Err() != nil || response.Group != group || checkInitialRegistration(initial, response.Value) != nil {
		return nil, ErrInvalidRaftControl
	}
	return decodeRegisteredMembers(response.Value)
}
