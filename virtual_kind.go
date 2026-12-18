package vivid

import (
	"fmt"
	"net/url"
	"reflect"
	"unicode/utf8"
)

// VirtualActorKeyCodec 在业务身份与逻辑名称之间转换，不负责业务消息或状态序列化。
// Encode 必须稳定、可逆且无碰撞，只读且不保留传入的 Key；所有节点使用相同版本。
// Decode 每次返回独立拥有的 Key，不复用可变缓冲。回调须并发安全且不阻塞。
type VirtualActorKeyCodec[K any] struct {
	Encode func(K) (string, error)
	Decode func(string) (K, error)
}

// VirtualActorKind 绑定种类和身份编解码规则，零值不可用；不保存业务 Key 或激活状态。
// 同一 kind 的所有宿主与调用方必须共享相同规则，不兼容的身份格式应使用新的 kind。
type VirtualActorKind[K any] struct {
	kind       string
	codec      VirtualActorKeyCodec[K]
	codecError error
}

// NewVirtualActorKind 创建类型化身份描述，不注册或激活 Actor。
// string 键默认直接使用逻辑名称，其余支持的值类型使用有界确定性二进制身份；多份 Codec 以最后一份为准。
// 配置在系统 Start 时统一校验，也可主动调用 Validate；非法业务键在 Ref 时返回错误。
func NewVirtualActorKind[K any](kind string, codecs ...VirtualActorKeyCodec[K]) VirtualActorKind[K] {
	if len(codecs) != 0 {
		return VirtualActorKind[K]{kind: kind, codec: codecs[len(codecs)-1]}
	}
	codec, err := defaultVirtualActorKeyCodec[K](kind)
	return VirtualActorKind[K]{kind: kind, codec: codec, codecError: err}
}

// Validate 检查种类和身份 Codec，不调用用户回调。
func (k VirtualActorKind[K]) Validate() error {
	if !validVirtualIdentityPart(k.kind) || len("virtual:")+len(url.PathEscape(k.kind))+1 >= 1024 {
		return ErrorIllegalArgument.WithMessage("invalid virtual kind")
	}
	if k.codecError != nil {
		return ErrorIllegalArgument.With(k.codecError)
	}
	if k.codec.Encode == nil || k.codec.Decode == nil {
		return ErrorIllegalArgument.WithMessage("virtual key codec requires Encode and Decode")
	}
	return nil
}

// Kind 返回逻辑种类；零值返回空字符串。
func (k VirtualActorKind[K]) Kind() string { return k.kind }

// Ref 将业务身份编码为既有的 (kind, name) 引用，不激活 Actor，也不保留 key。
// 校验名称的规范形式及集群存储键边界；无法通用验证 Codec 的语义可逆性与无碰撞性。
func (k VirtualActorKind[K]) Ref(cluster Cluster, key K) (ActorRef, error) {
	if !k.valid() || virtualNil(cluster) {
		return nil, ErrorIllegalArgument.WithMessage("virtual Ref requires a kind and cluster")
	}
	name, err := callVirtualActorKeyCodec("Encode", func() (string, error) { return k.codec.Encode(key) })
	if err != nil {
		return nil, err
	}
	if _, err = k.decode(name); err != nil {
		return nil, err
	}
	return cluster.VirtualRef(k.kind, name), nil
}

// WithActorSystemVirtualActor 按类型化身份注册工厂，K 与具体 Actor 类型 A 均由参数推断。
// 工厂在首次激活、钝化后激活和监督重启时调用，本节点依赖由闭包注入。
// 工厂须并发安全且不阻塞；构造错误结束本次激活，不自动重试，保留原始错误链。
// 同一 kind 只能注册一次；重复注册在应用选项时 panic，其余配置错误由 Start 返回。
func WithActorSystemVirtualActor[K any, A Actor](kind VirtualActorKind[K], factory func(K) (A, error)) ActorSystemOption {
	return func(options *ActorSystemOptions) {
		if options.VirtualActors == nil {
			options.VirtualActors = make(map[string]VirtualActorRegistration)
		}
		if _, exists := options.VirtualActors[kind.kind]; exists {
			panic("virtual actor kind already registered: " + kind.kind)
		}
		options.VirtualActors[kind.kind] = &virtualActorRegistration[K, A]{kind: kind, factory: factory}
	}
}

type virtualActorRegistration[K any, A Actor] struct {
	kind    VirtualActorKind[K]
	factory func(K) (A, error)
}

func (r *virtualActorRegistration[K, A]) Kind() string { return r.kind.kind }

func (r *virtualActorRegistration[K, A]) Validate() error {
	if err := r.kind.Validate(); err != nil {
		return err
	}
	if r.factory == nil {
		return ErrorIllegalArgument.WithMessage("virtual actor factory must not be nil")
	}
	return nil
}

func (r *virtualActorRegistration[K, A]) Provide(name string) (Actor, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	key, err := r.kind.decode(name)
	if err != nil {
		return nil, err
	}
	return r.factory(key)
}

// Key 从当前虚拟激活解析业务身份；普通 Actor、错误种类或无效名称返回错误。
// 每次调用独立解码；不校验归属、健康或执行授权，不增加消息处理热路径成本。
func (k VirtualActorKind[K]) Key(ctx ActorContext) (K, error) {
	if virtualNil(ctx) {
		var zero K
		return zero, ErrorIllegalArgument.WithMessage("virtual Key requires an actor context")
	}
	activation, ok := ctx.VirtualActivation()
	if !ok {
		var zero K
		return zero, ErrorIllegalArgument.WithMessage("actor is not a virtual activation")
	}
	return activation.Key(k)
}

// Key 从激活快照解析指定种类的业务身份，K 可由 kind 自动推断。
// 快照可独立保存，解析成功不代表仍持有其归属或代次。
func (a VirtualActorActivation) Key[K any](kind VirtualActorKind[K]) (K, error) {
	if !kind.valid() || a.Kind != kind.kind {
		var zero K
		return zero, ErrorIllegalArgument.WithMessage("virtual kind mismatch or undefined kind")
	}
	return kind.decode(a.Name)
}

func (k VirtualActorKind[K]) valid() bool {
	return k.Validate() == nil
}

func (k VirtualActorKind[K]) decode(name string) (K, error) {
	var zero K
	if !validVirtualIdentityPart(name) || len("virtual:")+len(url.PathEscape(k.kind))+1+len(url.PathEscape(name)) > 1024 {
		return zero, ErrorIllegalArgument.WithMessage("invalid virtual identity")
	}
	key, err := callVirtualActorKeyCodec("Decode", func() (K, error) { return k.codec.Decode(name) })
	if err != nil {
		return zero, err
	}
	canonical, err := callVirtualActorKeyCodec("Encode", func() (string, error) { return k.codec.Encode(key) })
	if err != nil {
		return zero, err
	}
	if canonical != name {
		return zero, ErrorIllegalArgument.WithMessage("non-canonical virtual identity")
	}
	return key, nil
}

func validVirtualIdentityPart(value string) bool {
	return value != "" && len(value) <= 1024 && utf8.ValidString(value)
}

// virtualNil 仅在显式配置与身份读取入口检查接口内的 nil，不进入消息投递路径。
func virtualNil(value any) bool {
	if value == nil {
		return true
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	}
	return false
}

func callVirtualActorKeyCodec[T any](operation string, callback func() (T, error)) (result T, err error) {
	defer func() {
		if failure := recover(); failure != nil {
			var zero T
			result = zero
			if cause, ok := failure.(error); ok {
				err = ErrorIllegalArgument.With(cause).WithMessage(fmt.Sprintf("virtual key %s panicked", operation))
			} else {
				err = ErrorIllegalArgument.WithMessage(fmt.Sprintf("virtual key %s panicked (%T)", operation, failure))
			}
		}
	}()
	result, err = callback()
	if err != nil {
		var zero T
		return zero, ErrorIllegalArgument.With(err)
	}
	return result, nil
}
