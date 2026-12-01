package lanet

import (
	"context"
	"testing"
	"time"

	"github.com/ayflying/pvn/pkg/p2pkit"
	"github.com/ayflying/pvn/pkg/serverless"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
)

func TestRelayGroupACLGlobalAssistToggle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	h, err := p2pkit.NewHost(ctx, p2pkit.HostSpec{
		ListenAddrs: []string{"/ip4/127.0.0.1/tcp/0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	disc, err := serverless.New(ctx, h, serverless.Config{
		NetworkKey: "test-acl-toggle",
		Name:       "self",
		Quiet:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer disc.Close()

	acl := &relayGroupACL{}
	// Discovery 发布前一律拒绝。
	if acl.RelayReserveTier("stranger", ma.StringCast("/ip4/127.0.0.1/tcp/1")) != p2pkit.RelayTierDeny {
		t.Fatal("Discovery 发布前应拒绝预约")
	}
	acl.discovery.Store(disc)

	addr := ma.StringCast("/ip4/198.51.100.1/tcp/4001")
	strangerA := peer.ID("stranger-a")
	strangerB := peer.ID("stranger-b")

	// 默认关闭全域共享：非本群节点一律拒绝。
	if acl.RelayReserveTier(strangerA, addr) != p2pkit.RelayTierDeny ||
		acl.RelayConnectTier(strangerA, addr, strangerB) != p2pkit.RelayTierDeny {
		t.Fatal("全域共享关闭时应拒绝非本群中继")
	}

	// 热开启全域共享：跨密钥/跨渠道节点落入全域打洞协助小池（而非本群主池）。
	acl.SetGlobalAssist(true)
	if acl.RelayReserveTier(strangerA, addr) != p2pkit.RelayTierGlobalAssist {
		t.Fatal("全域共享开启后非本群预约应进入全域协助小池")
	}
	if acl.RelayConnectTier(strangerA, addr, strangerB) != p2pkit.RelayTierGlobalAssist {
		t.Fatal("全域共享开启后非本群连接应进入全域协助小池")
	}

	// 热关闭全域共享：立刻恢复 0 放行。
	acl.SetGlobalAssist(false)
	if acl.AllowReserve(strangerA, addr) || acl.AllowConnect(strangerA, addr, strangerB) {
		t.Fatal("热关闭全域共享后仍放行非本群节点")
	}
}

func TestFriendConnProtectionLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	h, err := p2pkit.NewHost(ctx, p2pkit.HostSpec{
		ListenAddrs: []string{"/ip4/127.0.0.1/tcp/0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	other, err := p2pkit.NewHost(ctx, p2pkit.HostSpec{
		ListenAddrs: []string{"/ip4/127.0.0.1/tcp/0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	c := &Client{node: h}
	c.protectFriendPeer(other.ID().String())
	if !h.ConnManager().IsProtected(other.ID(), friendConnProtectTag) {
		t.Fatal("加好友后未写入连接保护标签")
	}
	c.unprotectFriendPeer(other.ID().String())
	if h.ConnManager().IsProtected(other.ID(), friendConnProtectTag) {
		t.Fatal("删好友后未解除连接保护标签")
	}
}
