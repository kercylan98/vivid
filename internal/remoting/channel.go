package remoting

import (
	"strconv"
	"strings"

	"github.com/kercylan98/vivid"
)

const (
	maxBusinessChannels = 16
	controlChannel      = uint8(maxBusinessChannels)
)

func businessChannels(value int) int {
	if value <= 0 {
		return 4
	}
	return min(value, maxBusinessChannels)
}

// controlEnvelop 仅提供资源隔离，不构成权限校验。业务请求不因目标是内部 Actor 而升级。
func controlEnvelop(envelop vivid.Envelop) bool {
	if pending, ok := envelop.(*outboundEnvelop); ok {
		return pending.control
	}
	if envelop.System() {
		return true
	}
	if _, ok := envelop.Message().(*vivid.Heartbeat); ok {
		return true
	}
	control, ok := envelop.Message().(interface{ RemotingControl() bool })
	return ok && control.RemotingControl()
}

func stableFlowPath(ref vivid.ActorRef) string {
	if ref == nil {
		return ""
	}
	path := ref.GetPath()
	if index := strings.Index(path, "/@future@"); index >= 0 {
		return path[:index]
	}
	return path
}

// envelopChannel 使用路径对而非瞬时请求编号；单个流不跨通道，哈希碰撞只减少并行度。
func envelopChannel(envelop vivid.Envelop, count int) uint8 {
	if controlEnvelop(envelop) {
		return controlChannel
	}
	if count <= 1 {
		return 0
	}
	hash := uint64(14695981039346656037)
	for _, path := range []string{stableFlowPath(envelop.Sender()), "\x00", stableFlowPath(envelop.Receiver())} {
		for i := range len(path) {
			hash = (hash ^ uint64(path[i])) * 1099511628211
		}
	}
	// 混合高低位，避免相同数字后缀的路径对在二次幂通道数下只使用部分通道。
	hash ^= hash >> 33
	hash *= 0xff51afd7ed558ccd
	hash ^= hash >> 33
	hash *= 0xc4ceb9fe1a85ec53
	hash ^= hash >> 33
	return uint8(hash % uint64(count))
}

func channelKey(address string, channel uint8) string {
	if channel == 0 {
		return address
	}
	return address + "\x00" + strconv.Itoa(int(channel))
}

func splitChannelKey(key string) (string, uint8) {
	address, suffix, ok := strings.Cut(key, "\x00")
	if !ok {
		return address, 0
	}
	channel, _ := strconv.ParseUint(suffix, 10, 8)
	return address, uint8(channel)
}
