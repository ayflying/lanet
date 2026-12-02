# 种子表与地址治理（0.5.52）

本文档说明「群内公网设备免好友共享」「全域种子表」两个能力的**接口、步骤、限制与验收方法**。

---

## 1. 要解决的问题

原状：

1. 想用某个公网设备当入口，必须先加好友（走连接审批），否则拿不到它的地址；
2. 容器里的节点会把 **docker 内网地址**（如 `192.168.64.2:4001`）当成自己的可用地址公告出去，
   外部节点照着拨必然失败（VPS 实测症状：`建连失败: failed to dial … 192.168.64.2:4001`）；
3. 没有跨网络密钥的入口，两个互不相同的网络密钥之间完全没有打通路径。

现在：

- **群内种子表**（`group_seeds`）：同一网络密钥内被**实测拨通过**的公网设备，
  无需加好友即可作为路由入口。
- **全域种子表**（`global_seeds`）：跨网络密钥的入口，**默认关闭**，由用户显式开启。
- **地址治理**：容器内网地址**直接剔除**（不是降级），可用 `LANET_ADVERTISE` 主动声明真实可达地址。

---

## 2. 两张表必须物理隔离

隔离在**三层**同时成立，任何一层单独生效都不算达标：

| 层 | 机制 |
|---|---|
| 存储层 | `group_seeds` / `global_seeds` 是两张独立表；未知 `scope` **报错不回退**到某张默认表 |
| 协议层 | 群内通道协议 ID 按群密钥派生（`GroupProtoID(BaseSeeds, groupKey)`）；全域走固定 ID `/lanet/seeds-global/1.0.0` |
| 消息层 | `seedPayload.Scope` 与当前通道不符 → **整批丢弃**（不在群内通道里接受自称 global 的记录） |

所以：关掉全域开关时，本机既不会分享全域种子，也不会从 DHT 路由表拉全域交换对象，
群内种子的流动完全不受影响。

---

## 3. 开关与设置

存放位置：地址簿（`lanet.db`）的 `app_settings` 表。

| 键 | 默认值 | 说明 |
|---|---|---|
| `group_seeds_enabled` | `1`（开） | 群内种子共享 |
| `global_seeds_enabled` | `0`（关） | 全域种子共享。开启后本机会在私有 DHT 的**全局 rendezvous key** 上广播自己的存在 |
| `global_seeds_limit` | `1000` | 全域种子表容量上限（硬天花板 20000） |

**为什么群内默认开、全域默认关**：同一网络密钥内的公网设备本来就是本群的合法入口，
共享它不增加新的可见性；而全域会让**不同网络密钥**的节点看到你的 PeerID 与地址，必须显式同意。

### 3.1 控制台接口

```http
GET  /api/seed-settings
→ { "settings": {...}, "db_path": "...", "scopes": [ {scope, enabled, limit, total, verified, public_reachable}, ... ] }

PUT  /api/seed-settings
   body 局部更新，字段都可省略：{ "group_enabled": true, "global_enabled": false, "global_limit": 1000 }
→ { "ok": true, "settings": {...} }

GET  /api/seeds?scope=group|global
→ { "scope": "group", "seeds": [ {...} ] }

POST /api/seeds
   body: { "scope": "group", "peer_id": "12D3Koo…" }   # 手动删掉一条误入的脏记录
→ { "ok": true }
```

设置**改完立即生效**（`PUT` 内部会重新装配回调），不需要重启进程。

### 3.2 控制台界面

控制台新增「公网入口」页（`sdk/go/lanet/console/index.html`，`go:embed` 打进二进制，**改 UI 必须升 VERSION**）：

- 两个开关（群内 / 全域）+ 全域上限输入框 + 保存 —— 立即生效，无需重启；
- 全域开启时显示红色风险提示（会与任意网络密钥的节点互换入口）；
- 种子表浏览：群内表 / 全域表切换，统计行 `共 N 条 · 已验证 N · 实测公网可达 N · 上限 N`，
  每条显示短节点 ID、地址数、来源、是否已验证 / 公网可达、最后联通（相对时间），可逐条删除。

⚠️ **术语区分**：控制台里原有的「连接种子」是 bootstrap —— 用户手动粘贴的一条 multiaddr；
这里的「种子表」是节点之间**自动交换**的入口清单。两者不是一回事，页面上已显式写明。
「连接种子」只接受地址或留空（0.5.85 起）：`none` / `public` 这类字面量不再是合法值，
公共引导只由「公共 DHT 临时引导」开关决定，填在种子字段里会被拒绝（按未填写处理）。
留空不再是「没有入口」：0.5.87 起留空会使用程序内置的官方入口种子
（`pkg/p2pkit.DefaultEntrySeed`）做首次接触，填了自定义种子则完全覆盖内置入口；
要彻底关掉内置入口用 `-no-default-seed true` / `LANET_NO_DEFAULT_SEED=true` /
配置项 `disable_default_seed`（此时只走私有 DHT + mDNS）。

刷新策略：进页面加载一次；之后仅在「公网入口」页处于激活状态时才随 10 秒轮询刷新，切走即停。

`Seed` 的 JSON 字段（`GET /api/seeds` 返回）：
`peer_id` / `name` / `addrs` / `public_reachable` / `ok_count` / `last_ok` /
`first_seen` / `last_seen` / `source`（`self` / `direct` / `exchange`）/ `updated_at`。

### 3.3 SDK 接口

```go
c, _ := lanet.New(ctx, lanet.Config{ /* … */ })

s, err := c.SeedSettings(ctx)             // 读取
s.GlobalEnabled = true
s.GlobalLimit = 500
saved, err := c.SetSeedSettings(ctx, s)   // 保存并立即生效
```

---

## 4. 验证门（谁能被当成种子）

一条记录只有在**本机实测拨通过**（`ok_count > 0`）之后才有资格被分发出去。规则：

1. **好友永不入种子表**：已信任节点在成员表里本来就能直接拨，再存一份只会占名额。
2. **不采信对端自报**：交换来的记录一律按未验证入库，「你能拨通它」不等于「我也能拨通它」。
3. **不主动探测**：本机不做周期性拨号去"验证"种子。验证完全靠本地核对
   `Network().Connectedness()` —— 只要某条种子正好被连上（bootstrap、DHT 发现、中继预约……），
   立刻升级为已验证，并把**真正生效的地址**回写。
   这是"流量不爆炸"的关键：1000 条种子若做主动探测，等于 1000 条常驻连接。

### 4.1 自举采集：表怎么从空变满

**交换协议只能互相转发「已有的」条目，它自己不产生新条目。** 没有自举路径，两张表会永远是空的
—— 0.5.51 首次上线时实测 `/api/seeds` 两张表都是 `total: 0`，功能等于没做。
所以每轮核对开头先做一次**自举采集**（`harvestSeedCandidates`），把「当前确实连上的公网对端」
收进表里并直接过验证门。

判据刻意收紧，宁可少收也不污染：

| 条件 | 说明 |
|---|---|
| 当前已连上 | `Connectedness() == Connected` —— 不是猜、也不是别人自报的 |
| 带公网地址 | 含 `/ip4/` 或 `/ip6/` 且非内网段；NAT 后的私网地址对别人没用，收进来只占名额 |
| 群内只收成员表 | `disc.Peers()` = 同网络密钥，天然满足群隔离；全域范围才允许任意已连对端 |
| 已连上即过验证门 | 本机实测连通过，直接 `NoteSeedDialResult(ok=true)` |

**零额外流量**：`Connectedness()`、`Peerstore().Addrs()`、成员表全是本地状态，一个网络请求都不发。
单轮最多收 `seedHarvestBatch = 16` 条（有界，避免一次写爆），周期同核对周期 2 分钟。

判据日志：`种子自举：从当前已连对端收进 N 个公网入口`（N = 0 时不打印）。

---

## 5. 流量天花板（硬约束）

> 用户明确要求「不要让流量爆炸」。以下每个上限都有单测钉死（`TestSeedTrafficCeiling`），
> 后续改代码若把它们放大，测试会直接变红。

| 项 | 上限 |
|---|---|
| 单条消息记录数 | 64 |
| 单条记录地址数 | 4 |
| 单条消息字节数 | 64 KB（硬闸，读超即断） |
| 同一对端交换冷却 | 5 分钟 |
| 全局并发交换数 | 2 |
| 每轮每范围对端数 | 3 |
| 一轮周期 | 10 分钟 |
| 首轮延迟 | 45 秒 |
| 对端不支持时退避 | 1 小时 |
| 单次流超时 | 20 秒 |

**空载流量为 0**：没有成员、没有种子时 `seedPeerTargets` 返回空，整轮直接结束。

### 5.1 陈旧清理（自动剔除长期不上线）

| 档 | 容忍期 | 理由 |
|---|---|---|
| 未验证（`ok_count = 0`） | 7 天 | 从没拨通过，只是别人转发来的一条地址，别长期占名额 |
| 已验证（`ok_count > 0`） | 30 天 | 曾确认可用，容忍对方关机/出差 |

清理周期：每 15 轮核对（≈30 分钟）一次。容量溢出时另外按「未验证优先、其次最久没动的」淘汰。

---

## 6. 地址治理

`pkg/p2pkit/container.go`：

- `InContainer()`：判定顺序 `LANET_CONTAINER` 显式覆盖 → `/.dockerenv` → cgroup 关键字（含 `libpod`）。
- `AdvertiseAddrs()`：自定义对外地址，形如 `1.2.3.4:4001`，
  自动展开 `tcp` + `quic-v1` 两条，上限 8 条。**0.5.66 起为替换语义**：
  声明后连接码 / 连接种子 / identify/DHT 对外通告**只使用**这批地址，
  自动枚举的网卡地址不再对外出现（此前仅置顶）。优先级：
  节点配置 `advertise` 字段（或 SDK `Config.Advertise`，经 `SetAdvertiseSpec`
  运行期设置）> `LANET_ADVERTISE` 环境变量。端口须与实际监听一致。

容器内网地址的处置是**剔除而非降级**。原因：容器内网卡名是 `eth0`，
不命中「宿主虚拟网卡」判定（按网卡名匹配 WSL/Hyper-V/docker 桥），
于是 docker 私网地址会落进高优先级档被学走 —— 外部节点照拨必失败。

### 6.1 容器节点如何对外可拨

容器映射了端口之后，声明宿主的公网地址（两种等价方式，替换语义）：

```yaml
environment:
  LANET_ADVERTISE: "203.0.113.10:4001"
```

或写入 lanet.json（控制台「节点配置 → 对外地址」，保存后重启生效，
输入框默认填系统自动获取的地址、可一键还原）：

```json
{ "advertise": "203.0.113.10:4001" }
```

---

## 7. 中继候选去幽灵（同批修复）

- 候选来源：已验证种子（tier 0）→ 成员表（tier 1），剔掉 link-local / 回环 / 未指定 /
  `p2p-circuit` 地址，以及超过 `memberTTL` 未通讯的「幽灵成员」。
- `standalone` 形态（也就是发行版 `lanet`）**必须**走 `startRelayReservation`：
  它以前不预约中继，而 NODE 从 circuitv2 中继拿地址的前提是有预约，
  否则一律 `NO_RESERVATION(204)`。

---

## 8. 验收步骤

```powershell
# 1. 单元 / 集成测试（Windows 自动处理 syso 暂移与 Linux vet）
powershell -NoProfile -ExecutionPolicy Bypass -File tools\run-node-tests.ps1 -LinuxVet -TestArgs "-count=1,./..."
go run ./app/agent/cmd/pvn-e2e-check      # 期望输出 e2e-ok

# 2. 运行时（本机节点）
curl --noproxy '*' http://127.0.0.1:8900/api/seed-settings   # 看开关与两张表的统计
curl --noproxy '*' "http://127.0.0.1:8900/api/seeds?scope=group"

# 3. 日志判据
#    种子交换：种子表（group）入向：合并 N 条新种子（来自 …）
#    种子自举：从当前已连对端收进 N 个公网入口
#    种子核对：N 条种子由「已连接」升级为已验证
#    种子表（global）已满，淘汰 N 条最差记录
#    种子表（group）清理了 N 条长期不上线的记录
#    种子交换已启用：仅群内 / 群内 + 全域（全域上限 N）
```

**流量断言（人工核对，10 分钟量级）**：空载状态下 `lanet.log` 里每分钟不应出现
持续成串的种子交换记录；有对端时一轮最多 3 条出向、且同一对端 5 分钟内不重复。

---

## 9. 已知限制

1. **换私有 DHT 前缀后新老版本互不可见**（0.5.48 起），升级要成批做。
2. 种子交换**不要求同群、不要求好友**，所以它也是一条信息通路；
   隐私边界靠「只分享本机实测拨通过的公网入口」+「协议 ID 派生」+「全域开关默认关」三重约束。
3. 无 C 编译器的机器上 `go test -race` 不可用（`-race requires cgo`），
   并发正确性靠锁纪律与重复跑测试保证。
