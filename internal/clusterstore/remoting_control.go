package clusterstore

// RemotingControl 隔离共识复制与业务入口；复制仍受自身日志和共识队列的约束。
func (*RaftWire) RemotingControl() bool { return true }
