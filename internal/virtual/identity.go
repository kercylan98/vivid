package virtual

import "github.com/kercylan98/vivid"

// Identity 是运行时读取逻辑身份的内部视图；具体引用由 Kind.Ref 创建。
type Identity interface {
	vivid.ActorRef
	Kind() string
	Name() string
}
