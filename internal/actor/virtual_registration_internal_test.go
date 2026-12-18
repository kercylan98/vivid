package actor

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/stretchr/testify/require"
)

type virtualRegistrationProbe struct {
	kind     string
	validate func() error
	provided *atomic.Int32
}

func (r *virtualRegistrationProbe) Kind() string { return r.kind }
func (r *virtualRegistrationProbe) Validate() error {
	if r.validate != nil {
		return r.validate()
	}
	return nil
}
func (r *virtualRegistrationProbe) Provide(string) (vivid.Actor, error) {
	r.provided.Add(1)
	return vivid.ActorFN(virtualReply), nil
}

func TestVirtualRegistration_StartRejectsInvalidConfiguration(t *testing.T) {
	constructor := func(string) (*typedProviderActor, error) { return new(typedProviderActor), nil }
	failure := errors.New("registration validation failed")
	registration := &virtualRegistrationProbe{kind: "worker", validate: func() error { return failure }}
	var absent *virtualRegistrationProbe
	for _, test := range []struct {
		name   string
		option vivid.ActorSystemOption
		cause  error
	}{
		{"empty kind", vivid.WithActorSystemVirtualActor(vivid.NewVirtualActorKind[string](""), constructor), vivid.ErrorIllegalArgument},
		{"invalid kind", vivid.WithActorSystemVirtualActor(vivid.NewVirtualActorKind[string](string([]byte{0xff})), constructor), vivid.ErrorIllegalArgument},
		{"unsupported channel key", vivid.WithActorSystemVirtualActor(vivid.NewVirtualActorKind[chan int]("worker"), func(chan int) (*typedProviderActor, error) { return new(typedProviderActor), nil }), vivid.ErrorIllegalArgument},
		{"unsupported interface key", vivid.WithActorSystemVirtualActor(vivid.NewVirtualActorKind[any]("worker"), func(any) (*typedProviderActor, error) { return new(typedProviderActor), nil }), vivid.ErrorIllegalArgument},
		{"incomplete codec", vivid.WithActorSystemVirtualActor(vivid.NewVirtualActorKind("worker", vivid.VirtualActorKeyCodec[string]{Encode: func(key string) (string, error) { return key, nil }}), constructor), vivid.ErrorIllegalArgument},
		{"nil factory", vivid.WithActorSystemVirtualActor(vivid.NewVirtualActorKind[string]("worker"), (func(string) (*typedProviderActor, error))(nil)), vivid.ErrorIllegalArgument},
		{"mismatched map key", func(options *vivid.ActorSystemOptions) {
			options.VirtualActors = map[string]vivid.VirtualActorRegistration{"another": registration}
		}, vivid.ErrorIllegalArgument},
		{"nil registration", func(options *vivid.ActorSystemOptions) {
			options.VirtualActors = map[string]vivid.VirtualActorRegistration{"worker": nil}
		}, vivid.ErrorIllegalArgument},
		{"typed nil registration", func(options *vivid.ActorSystemOptions) {
			options.VirtualActors = map[string]vivid.VirtualActorRegistration{"worker": absent}
		}, vivid.ErrorIllegalArgument},
		{"registration error", func(options *vivid.ActorSystemOptions) {
			options.VirtualActors = map[string]vivid.VirtualActorRegistration{"worker": registration}
		}, failure},
		{"registration panic", func(options *vivid.ActorSystemOptions) {
			options.VirtualActors = map[string]vivid.VirtualActorRegistration{"worker": &virtualRegistrationProbe{kind: "worker", validate: func() error { panic(failure) }}}
		}, failure},
	} {
		t.Run(test.name, func(t *testing.T) {
			system := NewSystem(test.option, vivid.WithActorSystemLogger(log.NewSilentLogger()))
			t.Cleanup(func() {
				if !system.requestsStopped() {
					require.NoError(t, system.Stop(time.Second))
				}
			})
			err := system.Start()
			require.ErrorIs(t, err, vivid.ErrorActorSystemStartFailed)
			require.ErrorIs(t, err, test.cause)
			contexts := 0
			system.actorContexts.Range(func(any, any) bool { contexts++; return true })
			require.Zero(t, contexts, "配置失败不能启动组件或业务 Actor")
			select {
			case <-system.stopCompleted:
			default:
				t.Fatal("无效注册启动失败后必须完成回滚")
			}
		})
	}
}

func TestVirtualRegistration_StartValidatesAllWithoutConstructing(t *testing.T) {
	var validated, provided, codecCalls atomic.Int32
	kind := vivid.NewVirtualActorKind("typed", vivid.VirtualActorKeyCodec[string]{
		Encode: func(key string) (string, error) { codecCalls.Add(1); return key, nil },
		Decode: func(name string) (string, error) { codecCalls.Add(1); return name, nil },
	})
	s := NewSystem(vivid.WithActorSystemLogger(log.NewSilentLogger()),
		vivid.WithActorSystemVirtualActor(kind, func(string) (*typedProviderActor, error) { provided.Add(1); return new(typedProviderActor), nil }),
		func(options *vivid.ActorSystemOptions) {
			for _, name := range []string{"one", "two"} {
				options.VirtualActors[name] = &virtualRegistrationProbe{kind: name, provided: &provided, validate: func() error { validated.Add(1); return nil }}
			}
		})
	require.NoError(t, s.Start())
	t.Cleanup(func() { require.NoError(t, s.Stop(time.Second)) })
	require.EqualValues(t, 2, validated.Load(), "启动必须逐项校验全部登记")
	require.Zero(t, provided.Load(), "注册与启动不实例化业务 Actor")
	require.Zero(t, codecCalls.Load(), "配置校验不执行业务 Codec")
}
