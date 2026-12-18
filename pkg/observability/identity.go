package observability

import "strings"

// MaxIdentityBytes 是观测身份和可查询路径的独立字节上限，不受显示文本长度影响。
// 超长身份使本条观测被丢弃，不能截断后登记到另一个 Actor 或请求的索引。
const MaxIdentityBytes = 1024

func validIdentity(identity string) bool { return len(identity) <= MaxIdentityBytes }

func validEventIdentity(e Event) bool {
	if !validIdentity(e.RequestID) || !validIdentity(e.MessageID) || !validIdentity(e.ActorID) || !validIdentity(e.ActorPath) || !validIdentity(e.AttemptID) || int(e.LinkCount) > MaxEventLinks {
		return false
	}
	for i := 0; i < int(e.LinkCount); i++ {
		if !e.Links[i].IsValid() || e.Links[i].Flags & ^byte(1) != 0 {
			return false
		}
	}
	return true
}

func validActorIdentity(a ActorSnapshot) bool {
	if !validIdentity(a.InstanceID) || !validIdentity(a.Path) || !validIdentity(a.CurrentRequestID) || int(a.ErrorCount) > MaxActorErrors {
		return false
	}
	for i := 0; i < int(a.ErrorCount); i++ {
		if !validIdentity(a.RecentErrors[i].RequestID) || !validIdentity(a.RecentErrors[i].MessageID) {
			return false
		}
	}
	return true
}

func validQueryIdentity(q Query) bool {
	return validIdentity(q.RequestID) && validIdentity(q.ActorID) && validIdentity(q.ActorPath)
}

// 调用前先验证长度；完整复制身份，避免保存调用方大字符串的底层存储。
func copyIdentity(identity string) string { return strings.Clone(identity) }
