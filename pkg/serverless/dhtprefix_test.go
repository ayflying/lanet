package serverless

import "testing"

// TestPrivateDHTPrefixSharedByDefault 私有 DHT 固定落在全网共享前缀上，且与公共 /ipfs 隔离。
func TestPrivateDHTPrefixSharedByDefault(t *testing.T) {
	if PrivateDHTPrefix != "/lanet" {
		t.Fatalf("私有 DHT 前缀应为 /lanet，实际 %q", PrivateDHTPrefix)
	}
	if len(PrivateDHTPrefix) == 0 || PrivateDHTPrefix[0] != '/' {
		t.Fatalf("前缀必须落在合法多链接命名空间（以 / 开头）: %q", PrivateDHTPrefix)
	}
	if PrivateDHTPrefix == "/ipfs" || (len(PrivateDHTPrefix) >= 5 && PrivateDHTPrefix[:5] == "/ipfs") {
		t.Fatalf("私有 DHT 前缀不得落在公共 /ipfs 上: %q", PrivateDHTPrefix)
	}
}
