package vivid_test

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/virtual"
	"github.com/stretchr/testify/require"
)

type keyTestCluster struct {
	vivid.Cluster
	calls int
}

func (c *keyTestCluster) VirtualRef(kind, name string) vivid.ActorRef {
	c.calls++
	return virtual.NewIdentity(kind, name)
}

type keyTestContext struct {
	vivid.ActorContext
	activation vivid.VirtualActorActivation
	virtual    bool
}

func (c *keyTestContext) VirtualActivation() (vivid.VirtualActorActivation, bool) {
	return c.activation, c.virtual
}

func stringKeyCodec() vivid.VirtualActorKeyCodec[string] {
	return vivid.VirtualActorKeyCodec[string]{
		Encode: func(key string) (string, error) { return key, nil },
		Decode: func(name string) (string, error) { return name, nil },
	}
}

type keyTestActor struct{ name string }

func (*keyTestActor) OnReceive(vivid.ActorContext) {}

func TestVirtualActorRegistration_DefaultStringAndConcreteFactory(t *testing.T) {
	kind := vivid.NewVirtualActorKind[string]("worker")
	require.NoError(t, kind.Validate())
	var calls int
	options := vivid.NewActorSystemOptions(vivid.WithActorSystemVirtualActor(kind, func(name string) (*keyTestActor, error) {
		calls++
		return &keyTestActor{name: name}, nil
	}))
	require.Zero(t, calls, "应用配置不创建业务实例")
	registration := options.VirtualActors[kind.Kind()]
	require.Equal(t, kind.Kind(), registration.Kind())
	require.NoError(t, registration.Validate())
	actor, err := registration.Provide("租户/a%:1")
	require.NoError(t, err)
	require.Equal(t, "租户/a%:1", actor.(*keyTestActor).name)
	require.Equal(t, 1, calls)
	unsupported := vivid.NewVirtualActorKind[float64]("number")
	require.ErrorIs(t, unsupported.Validate(), vivid.ErrorIllegalArgument, "浮点身份须显式指定规范化规则")
	require.Panics(t, func() {
		vivid.NewActorSystemOptions(
			vivid.WithActorSystemVirtualActor(kind, func(string) (*keyTestActor, error) { return nil, nil }),
			vivid.WithActorSystemVirtualActor(kind, func(string) (*keyTestActor, error) { return nil, nil }),
		)
	})
}

func TestVirtualKind_IdentityAndContext(t *testing.T) {
	codec := stringKeyCodec()
	kind := vivid.NewVirtualActorKind("worker", codec)
	require.NoError(t, kind.Validate())
	require.Equal(t, "worker", kind.Kind())
	codec.Encode = func(string) (string, error) { panic("descriptor must own function values") }
	cluster := new(keyTestCluster)
	key := "租户/a%:1"
	ref, err := kind.Ref(cluster, key)
	require.NoError(t, err)
	require.True(t, ref.Equals(virtual.NewIdentity("worker", key)))
	other, err := kind.Ref(cluster, key)
	require.NoError(t, err)
	require.True(t, ref.Equals(other))
	require.Equal(t, 2, cluster.calls)
	activation := vivid.VirtualActorActivation{Kind: kind.Kind(), Name: key, Generation: 19}
	decoded, err := activation.Key(kind)
	require.NoError(t, err)
	require.Equal(t, key, decoded)
	decoded, err = kind.Key(&keyTestContext{activation: activation, virtual: true})
	require.NoError(t, err)
	require.Equal(t, key, decoded)
	// 解析只依赖身份；快照的归属元数据不被改写或解释为授权。
	require.EqualValues(t, 19, activation.Generation)
}

func TestVirtualKind_InvalidDefinitionsAndContexts(t *testing.T) {
	for _, name := range []string{"", string([]byte{0xff}), strings.Repeat("a", 1015), strings.Repeat("中", 113)} {
		kind := vivid.NewVirtualActorKind(name, stringKeyCodec())
		require.ErrorIs(t, kind.Validate(), vivid.ErrorIllegalArgument)
	}
	for _, codec := range []vivid.VirtualActorKeyCodec[string]{{}, {Encode: stringKeyCodec().Encode}, {Decode: stringKeyCodec().Decode}} {
		kind := vivid.NewVirtualActorKind("worker", codec)
		require.ErrorIs(t, kind.Validate(), vivid.ErrorIllegalArgument)
	}
	kind := vivid.NewVirtualActorKind("worker", stringKeyCodec())
	require.NoError(t, kind.Validate())
	var zero vivid.VirtualActorKind[string]
	require.Empty(t, zero.Kind())
	_, err := zero.Ref(new(keyTestCluster), "one")
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	zeroOption := vivid.WithActorSystemVirtualActor(zero, func(string) (vivid.Actor, error) { return nil, nil })
	require.ErrorIs(t, vivid.NewActorSystemOptions(zeroOption).VirtualActors[""].Validate(), vivid.ErrorIllegalArgument)
	nilFactory := vivid.WithActorSystemVirtualActor[string, vivid.Actor](kind, nil)
	require.ErrorIs(t, vivid.NewActorSystemOptions(nilFactory).VirtualActors[kind.Kind()].Validate(), vivid.ErrorIllegalArgument)
	for _, cluster := range []vivid.Cluster{nil, (*keyTestCluster)(nil)} {
		ref, err := kind.Ref(cluster, "one")
		require.Nil(t, ref)
		require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	}
	for _, ctx := range []vivid.ActorContext{nil, (*keyTestContext)(nil), &keyTestContext{}, &keyTestContext{virtual: true, activation: vivid.VirtualActorActivation{Kind: "other", Name: "one"}}} {
		key, err := kind.Key(ctx)
		require.Empty(t, key)
		require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	}
	key, err := (vivid.VirtualActorActivation{Kind: "worker", Name: "one"}).Key(zero)
	require.Empty(t, key)
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
}

func TestVirtualKind_CanonicalAndStorageBoundaries(t *testing.T) {
	kind := vivid.NewVirtualActorKind("worker", stringKeyCodec())
	require.NoError(t, kind.Validate())
	cluster := new(keyTestCluster)
	for _, name := range []string{"", string([]byte{0xff}), strings.Repeat("a", 1010), strings.Repeat("中", 113), strings.Repeat("%", 337)} {
		_, storageErr := clusterstore.VirtualOwnershipKey("worker", name)
		_, refErr := kind.Ref(cluster, name)
		key, keyErr := (vivid.VirtualActorActivation{Kind: "worker", Name: name}).Key(kind)
		require.Error(t, storageErr)
		require.ErrorIs(t, refErr, vivid.ErrorIllegalArgument)
		require.ErrorIs(t, keyErr, vivid.ErrorIllegalArgument)
		require.Empty(t, key)
	}
	for _, name := range []string{strings.Repeat("a", 1009), strings.Repeat("中", 112), strings.Repeat("%", 336)} {
		_, storageErr := clusterstore.VirtualOwnershipKey("worker", name)
		ref, refErr := kind.Ref(cluster, name)
		require.NoError(t, storageErr)
		require.NoError(t, refErr)
		require.True(t, ref.Equals(virtual.NewIdentity("worker", name)))
	}
	number := vivid.NewVirtualActorKind("number", vivid.VirtualActorKeyCodec[uint64]{
		Encode: func(key uint64) (string, error) { return strconv.FormatUint(key, 10), nil },
		Decode: func(name string) (uint64, error) { return strconv.ParseUint(name, 10, 64) },
	})
	require.NoError(t, number.Validate())
	for _, name := range []string{"01", "+1", "-1", "18446744073709551616"} {
		key, err := (vivid.VirtualActorActivation{Kind: "number", Name: name}).Key(number)
		require.Zero(t, key)
		require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	}
	ref, err := number.Ref(cluster, 42)
	require.NoError(t, err)
	require.True(t, ref.Equals(virtual.NewIdentity("number", "42")))
}

func TestVirtualKind_CodecFailuresPreserveCauseAndZeroKey(t *testing.T) {
	cause := errors.New("key codec sentinel")
	for _, phase := range []string{"encode", "decode", "canonical encode"} {
		for _, failure := range []string{"error", "panic error", "panic value", "panic nil"} {
			t.Run(phase+"/"+failure, func(t *testing.T) {
				fail := func() error {
					switch failure {
					case "panic error":
						panic(cause)
					case "panic value":
						panic(struct{}{})
					case "panic nil":
						panic(nil)
					}
					return cause
				}
				encodes := 0
				codec := vivid.VirtualActorKeyCodec[int]{
					Encode: func(int) (string, error) {
						encodes++
						if phase == "encode" || phase == "canonical encode" && encodes == 2 {
							return "partial", fail()
						}
						return "42", nil
					},
					Decode: func(string) (int, error) {
						if phase == "decode" {
							return 99, fail()
						}
						return 42, nil
					},
				}
				kind := vivid.NewVirtualActorKind("worker", codec)
				require.NoError(t, kind.Validate())
				cluster := new(keyTestCluster)
				ref, err := kind.Ref(cluster, 42)
				require.Nil(t, ref)
				require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
				if failure == "error" || failure == "panic error" {
					require.ErrorIs(t, err, cause)
				}
				require.Zero(t, cluster.calls)
				// 单独解析也应清空部分解码结果。
				if phase != "canonical encode" {
					key, err := (vivid.VirtualActorActivation{Kind: "worker", Name: "42"}).Key(kind)
					require.Zero(t, key)
					require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
				}
			})
		}
	}
}

func TestVirtualKind_ProviderValidationAndFactoryErrors(t *testing.T) {
	var decodes, factories int
	cause := errors.New("factory sentinel")
	kind := vivid.NewVirtualActorKind("number", vivid.VirtualActorKeyCodec[int]{
		Encode: func(key int) (string, error) { return strconv.Itoa(key), nil },
		Decode: func(name string) (int, error) { decodes++; return strconv.Atoi(name) },
	})
	require.NoError(t, kind.Validate())
	option := vivid.WithActorSystemVirtualActor(kind, func(key int) (vivid.Actor, error) {
		factories++
		require.Equal(t, 42, key)
		return nil, cause
	})
	require.Zero(t, factories, "配置不创建 Actor")
	provider := vivid.NewActorSystemOptions(option).VirtualActors[kind.Kind()]
	for _, name := range []string{"", string([]byte{0xff}), strings.Repeat("a", 1025)} {
		actor, err := provider.Provide(name)
		require.Nil(t, actor)
		require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	}
	require.Equal(t, kind.Kind(), provider.Kind())
	require.Zero(t, decodes, "身份边界失败不能调用用户解码器")
	_, err := provider.Provide("042")
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	require.Zero(t, factories)
	_, err = provider.Provide("42")
	require.ErrorIs(t, err, cause)
	require.Equal(t, 1, factories)
}

func TestVirtualKind_MutableKeysHaveNoFrameworkCache(t *testing.T) {
	kind := vivid.NewVirtualActorKind("bytes", vivid.VirtualActorKeyCodec[[]byte]{
		Encode: func(key []byte) (string, error) { return string(key), nil },
		Decode: func(name string) ([]byte, error) { return []byte(name), nil },
	})
	require.NoError(t, kind.Validate())
	input := []byte("one")
	ref, err := kind.Ref(new(keyTestCluster), input)
	require.NoError(t, err)
	input[0] = 'x'
	require.Equal(t, "one", ref.GetPath())
	activation := vivid.VirtualActorActivation{Kind: "bytes", Name: "one"}
	first, err := activation.Key(kind)
	require.NoError(t, err)
	first[0] = 'x'
	second, err := activation.Key(kind)
	require.NoError(t, err)
	require.Equal(t, []byte("one"), second)
	option := vivid.WithActorSystemVirtualActor(kind, func(key []byte) (vivid.Actor, error) {
		require.Equal(t, []byte("one"), key)
		key[0] = 'z'
		return vivid.ActorFN(func(vivid.ActorContext) {}), nil
	})
	provider := vivid.NewActorSystemOptions(option).VirtualActors[kind.Kind()]
	for range 2 {
		_, err := provider.Provide("one")
		require.NoError(t, err)
	}
}

var virtualKeyBenchmarkRef vivid.ActorRef
var virtualKeyBenchmarkString string

func BenchmarkVirtualKind(b *testing.B) {
	kind := vivid.NewVirtualActorKind[string]("worker")
	if err := kind.Validate(); err != nil {
		b.Fatal(err)
	}
	cluster := new(keyTestCluster)
	activation := vivid.VirtualActorActivation{Kind: "worker", Name: "tenant:42"}
	b.Run("RawRef", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			virtualKeyBenchmarkRef = cluster.VirtualRef("worker", "tenant:42")
		}
	})
	b.Run("TypedRef", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			ref, err := kind.Ref(cluster, "tenant:42")
			if err != nil {
				b.Fatal(err)
			}
			virtualKeyBenchmarkRef = ref
		}
	})
	b.Run("Key", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			key, err := activation.Key(kind)
			if err != nil {
				b.Fatal(err)
			}
			virtualKeyBenchmarkString = key
		}
	})
}
