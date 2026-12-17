package vivid

import "net/netip"

// ClusterGossipUDPOptions 为轻量成员探测配置共享密钥。加入、实例核实和完整修复仍使用 Remoting。
// 同一集群使用独立的 32 字节随机密钥；持有密钥的节点属于同一信任边界。
type ClusterGossipUDPOptions struct {
	Key              []byte // AES-256-GCM 密钥，不得从集群名称或密码派生
	BindAddress      string // IP 字面量及非零端口，可用通配 IP；留空使用 Remoting 绑定地址，手工 Gossip Actor 使用广告端口的通配地址
	AdvertiseAddress string // 单播 IP 字面量及非零端口；留空使用本节点 Remoting 广告地址，须可从其他节点访问
}

func (o *ClusterGossipUDPOptions) validate() error {
	if o == nil {
		return nil
	}
	if len(o.Key) != 32 {
		return ErrorIllegalArgument.WithMessage("gossip UDP requires a 32-byte random shared key")
	}
	for index, address := range []string{o.BindAddress, o.AdvertiseAddress} {
		if address != "" {
			parsed, err := netip.ParseAddrPort(address)
			if err != nil || parsed.Port() == 0 || parsed.Addr().Unmap().IsMulticast() || index == 1 && parsed.Addr().Unmap().IsUnspecified() {
				return ErrorIllegalArgument.WithMessage("invalid gossip UDP address")
			}
		}
	}
	return nil
}

// WithActorSystemClusterGossipUDP 启用有界认证 UDP 探测。禁用时传 nil；UDP 不可达时保留可靠探测。
// 此密钥仅保护 UDP，不配置或降低 Remoting 的 TLS 安全策略。
func WithActorSystemClusterGossipUDP(options *ClusterGossipUDPOptions) ActorSystemClusterOption {
	return func(o *ActorSystemClusterOptions) { o.GossipUDP = options }
}
