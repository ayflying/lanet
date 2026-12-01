package lanet

import (
	"sync/atomic"

	"github.com/ayflying/pvn/pkg/p2pkit"
	"github.com/ayflying/pvn/pkg/serverless"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
)

// relayGroupACL 在 host 创建前安装，Discovery 发布前拒绝所有预约/转发。
//
// 分层准入语义（配合 p2pkit.RelayGuard 与双池准入）：
//   - 本群（同网络密钥且同渠道挑战验组通过）：放行至本群主池（RelayTierGroup）；
//   - 全域共享开启（globalAssist=true）：允许跨密钥/跨渠道节点走独立极小池
//     （RelayTierGlobalAssist，单条硬封顶 1 MiB / 30s），仅用于 DCUtR 打洞跳板，
//     绝不挤占本群额度，也不授予好友或任何虚拟网业务权限；
//   - 全域共享关闭：非本群节点一律拒绝（RelayTierDeny）。
type relayGroupACL struct {
	discovery    atomic.Pointer[serverless.Discovery]
	globalAssist atomic.Bool
}

var _ p2pkit.RelayTierACL = (*relayGroupACL)(nil)

// SetGlobalAssist 运行期热切换是否允许全域跨密钥/跨渠道打洞跳板协助。
func (a *relayGroupACL) SetGlobalAssist(enabled bool) {
	if a == nil {
		return
	}
	a.globalAssist.Store(enabled)
}

// GlobalAssist 返回当前是否开启全域打洞协助。
func (a *relayGroupACL) GlobalAssist() bool {
	if a == nil {
		return false
	}
	return a.globalAssist.Load()
}

func (a *relayGroupACL) RelayReserveTier(id peer.ID, _ ma.Multiaddr) p2pkit.RelayTier {
	d := a.discovery.Load()
	if d == nil {
		return p2pkit.RelayTierDeny
	}
	if d.CanRelayPeer(id) {
		return p2pkit.RelayTierGroup
	}
	if a.globalAssist.Load() {
		return p2pkit.RelayTierGlobalAssist
	}
	return p2pkit.RelayTierDeny
}

func (a *relayGroupACL) RelayConnectTier(src peer.ID, _ ma.Multiaddr, dst peer.ID) p2pkit.RelayTier {
	d := a.discovery.Load()
	if d == nil {
		return p2pkit.RelayTierDeny
	}
	if d.CanRelayPeer(src) && d.CanRelayPeer(dst) {
		return p2pkit.RelayTierGroup
	}
	if a.globalAssist.Load() {
		return p2pkit.RelayTierGlobalAssist
	}
	return p2pkit.RelayTierDeny
}

func (a *relayGroupACL) AllowReserve(id peer.ID, addr ma.Multiaddr) bool {
	return a.RelayReserveTier(id, addr) != p2pkit.RelayTierDeny
}

func (a *relayGroupACL) AllowConnect(src peer.ID, addr ma.Multiaddr, dst peer.ID) bool {
	return a.RelayConnectTier(src, addr, dst) != p2pkit.RelayTierDeny
}
