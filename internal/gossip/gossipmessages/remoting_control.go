package gossipmessages

// RemotingControl 让成员协议使用独立传输，不与业务信封共享 TCP 写入队列。
func (*Ping) RemotingControl() bool               { return true }
func (*Pong) RemotingControl() bool               { return true }
func (*PongAck) RemotingControl() bool            { return true }
func (*JoinRejected) RemotingControl() bool       { return true }
func (*MembershipRequest) RemotingControl() bool  { return true }
func (*MembershipResponse) RemotingControl() bool { return true }
