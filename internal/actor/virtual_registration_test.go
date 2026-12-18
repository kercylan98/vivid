package actor

import "github.com/kercylan98/vivid"

// 身份原语夹具保留 kind/name 回调；注册仍经过公开的类型化入口，不在生产提供旧适配器。
type virtualTestFactory func(kind, name string) (vivid.Actor, error)

func virtualActorTestFactory(factory func(kind, name string) vivid.Actor) virtualTestFactory {
	return func(kind, name string) (vivid.Actor, error) { return factory(kind, name), nil }
}

func withVirtualActorForTest(kind string, factory virtualTestFactory) vivid.ActorSystemOption {
	return vivid.WithActorSystemVirtualActor(vivid.NewVirtualActorKind[string](kind), func(name string) (vivid.Actor, error) {
		return factory(kind, name)
	})
}

func virtualRegistrationForTest(kind string, factory virtualTestFactory) vivid.VirtualActorRegistration {
	options := vivid.NewActorSystemOptions(withVirtualActorForTest(kind, factory))
	return options.VirtualActors[kind]
}
