package vivid_test

import (
	"bytes"
	"testing"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func TestClusterGossipUDPOptions_Addresses(t *testing.T) {
	for _, test := range []struct {
		name, bind, advertise string
		valid                 bool
	}{
		{"inherited", "", "", true},
		{"ipv4 wildcard bind", "0.0.0.0:9100", "192.0.2.1:9100", true},
		{"ipv6 wildcard bind", "[::]:9100", "[2001:db8::1]:9100", true},
		{"ipv4 loopback", "127.0.0.1:9100", "127.0.0.1:9100", true},
		{"ipv6 loopback", "[::1]:9100", "[::1]:9100", true},
		{"inherited advertisement", "0.0.0.0:9100", "", true},
		{"zero bind port", "0.0.0.0:0", "192.0.2.1:9100", false},
		{"zero advertised port", "", "192.0.2.1:0", false},
		{"ipv4 unspecified advertisement", "", "0.0.0.0:9100", false},
		{"ipv6 unspecified advertisement", "", "[::]:9100", false},
		{"mapped unspecified advertisement", "", "[::ffff:0.0.0.0]:9100", false},
		{"multicast bind", "224.0.0.1:9100", "", false},
		{"multicast advertisement", "", "[ff02::1]:9100", false},
		{"mapped multicast bind", "[::ffff:224.0.0.1]:9100", "", false},
		{"bind hostname", "localhost:9100", "", false},
		{"advertised hostname", "", "node.example:9100", false},
		{"missing port", "127.0.0.1", "", false},
		{"unbracketed ipv6", "::1:9100", "", false},
		{"oversized port", "", "127.0.0.1:65536", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			options := vivid.NewActorSystemClusterOptions(vivid.WithActorSystemClusterName("udp-test"),
				vivid.WithActorSystemClusterGossipUDP(&vivid.ClusterGossipUDPOptions{
					Key: bytes.Repeat([]byte{1}, 32), BindAddress: test.bind, AdvertiseAddress: test.advertise,
				}))
			if test.valid {
				require.NoError(t, options.Validate())
			} else {
				require.ErrorIs(t, options.Validate(), vivid.ErrorIllegalArgument)
			}
		})
	}
}

func TestClusterGossipUDPOptions_KeyAndCloneIsolation(t *testing.T) {
	for _, size := range []int{0, 16, 31, 33} {
		options := vivid.NewActorSystemClusterOptions(vivid.WithActorSystemClusterName("udp-test"),
			vivid.WithActorSystemClusterGossipUDP(&vivid.ClusterGossipUDPOptions{Key: make([]byte, size)}))
		require.ErrorIs(t, options.Validate(), vivid.ErrorIllegalArgument)
	}
	key := bytes.Repeat([]byte{7}, 32)
	input := &vivid.ClusterGossipUDPOptions{Key: key, BindAddress: "0.0.0.0:9100"}
	first := vivid.NewActorSystemClusterOptions(vivid.WithActorSystemClusterName("udp-test"), vivid.WithActorSystemClusterGossipUDP(input))
	key[0] = 9
	input.BindAddress = "0.0.0.0:9200"
	require.Equal(t, byte(7), first.GossipUDP.Key[0])
	require.Equal(t, "0.0.0.0:9100", first.GossipUDP.BindAddress)
	second := vivid.NewActorSystemOptions(vivid.WithActorSystemClusterOptions(func(options *vivid.ActorSystemClusterOptions) { *options = *first }))
	first.GossipUDP.Key[1] = 8
	first.GossipUDP.BindAddress = "0.0.0.0:9300"
	require.Equal(t, byte(7), second.ClusterOptions.GossipUDP.Key[1])
	require.Equal(t, "0.0.0.0:9100", second.ClusterOptions.GossipUDP.BindAddress)
	second.ClusterOptions.GossipUDP.Key[2] = 6
	require.Equal(t, byte(7), first.GossipUDP.Key[2])
	options := vivid.NewActorSystemClusterOptions(vivid.WithActorSystemClusterName("udp-test"), vivid.WithActorSystemClusterGossipUDP(nil))
	require.NoError(t, options.Validate())
}
