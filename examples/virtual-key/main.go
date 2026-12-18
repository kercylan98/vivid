package main

import (
	"errors"
	"fmt"
	"log"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/bootstrap"
)

type Key struct {
	TenantID string
	PlayerID uint64
}

type Config struct{ Greeting string }
type Rename struct{ Name string }
type GetProfile struct{}
type Profile struct {
	Key         Key
	DisplayName string
	Greeting    string
}

type player struct {
	key         Key
	config      Config
	displayName string
}

func (p *player) OnReceive(ctx vivid.ActorContext) {
	switch message := ctx.Message().(type) {
	case Rename:
		p.displayName = message.Name
		ctx.Reply(Profile{Key: p.key, DisplayName: p.displayName, Greeting: p.config.Greeting})
	case GetProfile:
		ctx.Reply(Profile{Key: p.key, DisplayName: p.displayName, Greeting: p.config.Greeting})
	}
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() (err error) {
	players := vivid.NewVirtualActorKind[Key]("player.v1")
	config := Config{Greeting: "hello"}
	system := bootstrap.NewActorSystem(
		vivid.WithActorSystemVirtualActor(players, func(key Key) (*player, error) {
			// 仅在激活时调用；依赖由托管节点本地闭包注入，不随逻辑引用发送。
			return &player{key: key, config: config}, nil
		}),
	)
	if err = system.Start(); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, system.Stop()) }()

	ref, err := players.Ref(system.Cluster(), Key{TenantID: "tenant:亚洲", PlayerID: 42})
	if err != nil {
		return err
	}
	// 初始业务值和后续变更通过消息送达，不加入 Ref 的参数或身份。
	if _, err = system.Ask(ref, Rename{Name: "Alice"}).Result(); err != nil {
		return err
	}
	result, err := system.Ask(ref, GetProfile{}).Result()
	if err != nil {
		return err
	}
	profile, ok := result.(Profile)
	if !ok {
		return fmt.Errorf("unexpected profile response %T", result)
	}
	fmt.Printf("%s/%d: %s (%s)\n", profile.Key.TenantID, profile.Key.PlayerID, profile.DisplayName, profile.Greeting)
	return nil
}
