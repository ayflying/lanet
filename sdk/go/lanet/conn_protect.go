package lanet

import (
	"context"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

const friendConnProtectTag = "lanet-member"

// protectFriendPeer 为已加好友的节点打上 ConnManager 永久保护标签，
// 确保总连接数冲高触发裁剪时，优先淘汰陌生/全域空闲连接，绝不挤掉好友。
func (c *Client) protectFriendPeer(peerID string) {
	if c == nil || c.node == nil || peerID == "" {
		return
	}
	id, err := peer.Decode(peerID)
	if err != nil || id == c.node.ID() {
		return
	}
	if cm := c.node.ConnManager(); cm != nil {
		cm.Protect(id, friendConnProtectTag)
	}
}

// unprotectFriendPeer 在删除或拒绝好友后解除连接保护标签。
func (c *Client) unprotectFriendPeer(peerID string) {
	if c == nil || c.node == nil || peerID == "" {
		return
	}
	id, err := peer.Decode(peerID)
	if err != nil {
		return
	}
	if cm := c.node.ConnManager(); cm != nil {
		cm.Unprotect(id, friendConnProtectTag)
	}
}

// protectTrustedPeersFromDB 在节点启动时为地址簿内所有既有好友补齐连接保护。
func (c *Client) protectTrustedPeersFromDB(ctx context.Context) {
	if c == nil || c.peers == nil {
		return
	}
	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	list, err := c.peers.ListPeers(qctx, true)
	if err != nil {
		return
	}
	for _, p := range list {
		c.protectFriendPeer(p.PeerID)
	}
}
