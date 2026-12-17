package messages

// RemotingControl 将框架探测与业务拥塞隔离，不表示对端业务处理完成。
func (*PingMessage) RemotingControl() bool { return true }
func (*PongMessage) RemotingControl() bool { return true }
