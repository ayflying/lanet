# Lanet 节点与客户端

本目录包含两条运行路径：

| 入口 | 模式 | 用途 |
|---|---|---|
| `cmd/pvn-node` | Standalone | 官方发行版入口；无需 `ctl`/独立 `relay`，带 TUN、控制台、托盘和 P2P 更新 |
| `cmd/pvn-agent` | 托管模式 | 通过 `ctl` 建群或凭邀请码入群，使用独立 `relay` 兜底 |

新部署优先使用 `pvn-node`。`pvn-agent` 主要用于托管模式兼容和端到端验证。

## pvn-node

```bash
go run ./app/agent/cmd/pvn-node -name node-a -key 'private-network'
```

相同网络密钥的节点才能互相查找到地址（查找仅限同密钥内）。连接采用**按节点
ID 互连 + 连接审批**模型：把对方节点 ID 填进控制台并点连接，对方同意一次即
永久信任；未审批的陌生节点完全隔离。节点默认启用 TUN 与 `allow-all` 防火墙，
获得 `10.7.x.x` 虚拟 IP；Windows 需要管理员权限，Linux 需要 `/dev/net/tun` 与
`CAP_NET_ADMIN`。TUN 初始化失败只会降级为应用层模式。

常用参数和对应环境变量：

| 参数 | 环境变量 | 说明 |
|---|---|---|
| `-config` | `LANET_CONFIG` | 配置路径；默认可执行文件同目录 `lanet.json` |
| `-name` | `LANET_NAME` | 节点名称 |
| `-key` | `LANET_NETWORK_KEY` | 网络密钥；留空 = 按本机身份派生的专属默认网络 |
| `-bootstrap` | `LANET_BOOTSTRAP` | 留空 = 使用内置入口种子；填入逗号分隔的成员 multiaddr = 完全覆盖内置入口（历史 `none`/`public` 字面量会被忽略） |
| `-no-default-seed` | `LANET_NO_DEFAULT_SEED` | 关闭内置入口种子（默认 `false`）；开启且留空 `-bootstrap` 时只走私有 DHT + mDNS |
| `-listen` | `LANET_LISTEN` | 逗号分隔的 libp2p 监听地址 |
| `-advertise` | `LANET_ADVERTISE` | 自定义对外通告地址（`IP:端口` 或 multiaddr，替换系统自动枚举） |
| `-console` | `LANET_CONSOLE` | 控制台地址；默认 `127.0.0.1:8900`，`-` 为关闭 |
| `-console-password` | `LANET_CONSOLE_PASSWORD` | 控制台密码 |
| `-fw` | `LANET_FW` | `deny-all`、`allow-list`、`allow-all` |
| `-require-approval` | `LANET_REQUIRE_APPROVAL` | 是否要求连接审批（默认 `true`）；`false` = 同密钥节点可直接互连 |
| `-auto-accept` | `LANET_AUTO_ACCEPT` | 自动同意所有连接申请（默认 `false`）；无人值守中央服务器/种子节点用 |
| `-db` | `LANET_DB` | 地址簿数据库路径（默认 exe 同目录 `lanet.db`；`-` = 仅内存） |
| `-public-dht` | `LANET_PUBLIC_DHT` | 启用公共 DHT 临时引导（v0.5.16 起默认关闭以省流量） |
| `-public-dht-minutes` | `LANET_PUBLIC_DHT_MINUTES` | 公共 DHT 最长运行分钟数（默认 10；连上同网络成员或超时即自动退出） |
| `-tun` | `LANET_TUN` | 虚拟网卡 TUN（`true`/`false`，默认 `true`）；容器/无权限环境自动降级 |
| `-probe` | `LANET_PROBE` | 成员探测间隔（Go duration，如 `5s`/`20s`；默认 5s） |
| `-max-conns` | `LANET_MAX_CONNS` | 全机总连接数上限（默认 `256`，低水位自动裁剪空闲陌生连接，好友受保护） |
| `-relay-rate-mb` | `LANET_RELAY_RATE_MB` | 全机中继总带宽上限（MB/s，默认 `2`；`0` = 禁止中继转发） |
| `-relay-hourly-mb` | `LANET_RELAY_HOURLY_MB` | 全机每小时中继总流量硬闸（MB/小时，默认 `1024`） |
| `-relay-circuit-mb` | `LANET_RELAY_CIRCUIT_MB` | 本群单条中继电路单向流量上限（MB，默认 `32`） |

优先级是“显式命令行 > 环境变量 > `lanet.json` > 内置默认值”。节点配置保存后
重启生效，防火墙和端口转发在控制台中热更新。

默认配置结构：

```json
{
  "name": "node-a",
  "network_key": "private-network",
  "bootstrap": "",
  "disable_default_seed": false,
  "console": "127.0.0.1:8900",
  "console_password": "",
  "firewall": "allow-all",
  "listen": "",
  "advertise": "",
  "enable_public_dht": false,
  "public_dht_minutes": 10,
  "probe_seconds": 5,
  "tun": true,
  "tun_compression": true,
  "max_conns": 256,
  "relay_rate_mb": 2,
  "relay_hourly_mb": 1024,
  "relay_circuit_mb": 32,
  "require_approval": true,
  "auto_accept": false,
  "github_token": ""
}
```

Windows 的 `node.key` 与程序目录一起迁移；其他平台身份路径固定为
`/data/node.key`。`lanet.db`（地址簿）、`state.json` 和 `lanet.log` 位于配置文件目录；
`lanet.log` 单文件超 10MB 自动轮转，保留 `.1`–`.3`（0.5.38 起）。

TUN 数据面具备读循环容错（0.5.37 起）：单包级瞬时读错误（如容器内 GSO 分段超限）
只丢弃该包并继续转发，不会因一个坏包停掉整条数据面；设备被关闭才正常退出读循环。

Windows 裸机版可在 Web 控制台“节点配置”开启“Windows 服务自启”。启用后注册
LocalSystem 自动启动服务，机器启动后无需登录账号即可运行；服务模式不创建托盘、
不打开浏览器，控制台仍按 `console` 配置监听。关闭开关会卸载服务，启用时会自动清理
v0.5.23 及以前使用的当前用户 Run 注册表项，避免登录后重复启动。

## pvn-agent

先启动 [`../ctl`](../ctl/README.MD) 和 [`../relay`](../relay/README.MD)，再创建群组：

```bash
go run ./app/agent/cmd/pvn-agent \
  -ctl http://127.0.0.1:8000 \
  -mode create -name alpha -group demo -real-tun -fw allow-all
```

日志会打印邀请码。其他节点凭码加入：

```bash
go run ./app/agent/cmd/pvn-agent \
  -ctl http://127.0.0.1:8000 \
  -mode join -invite '<邀请码>' -name beta -real-tun -fw allow-all
```

`pvn-agent` 默认使用内存 TUN，只适合协议联调。要操作真实系统网卡必须传
`-real-tun` 并授予对应系统权限。默认防火墙是 `deny-all`；验证 `ping` 或端口
访问时需明确改为 `allow-all`。

## 验证工具

| 入口 | 覆盖内容 |
|---|---|
| `cmd/pvn-e2e-check` | 本地启动 ctl、relay 和双 agent，验证托管模式 |
| `cmd/pvn-serverless-check` | Standalone 双节点发现和隧道往返 |
| `cmd/pvn-firewall-check` | 入向防火墙与端口规则 |
| `cmd/pvn-identity-check` | 身份持久化与虚拟地址 |
| `cmd/pvn-web-echo` | Web SDK 与 Go 节点互通 |

```bash
go run ./app/agent/cmd/pvn-e2e-check
go run ./app/agent/cmd/pvn-serverless-check
go run ./app/agent/cmd/pvn-firewall-check
go run ./app/agent/cmd/pvn-identity-check
```

### 发行前覆盖性回归

当前官方节点版本的完整回归建议在 Linux 构建机上执行：

```bash
go test ./...
go test -race ./...
go vet ./...
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build ./app/agent/cmd/pvn-node
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./app/agent/cmd/pvn-node
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build ./app/agent/cmd/pvn-node
```

`pvn-e2e-check` 覆盖托管模式的控制面建群、邀请码入组、NetMap、Relay 中继和双向
流回显；`pvn-serverless-check` 覆盖 Standalone 的私有 DHT/mDNS 发现和双向直连；
`pvn-firewall-check` 覆盖 deny/allow-list/allow-all、TUN/PortFWD/应用流统一防火墙、
局域网转发和控制台热更新；`pvn-identity-check` 覆盖身份文件、稳定虚拟 IP、名称拨号
和未知名称错误。

重启属于进程级重建，API 恢复后 P2P 链路需数秒收敛；升级、重启和再次启动不会自动打开
新的控制台页签，只有首次生成配置文件时会打开。
