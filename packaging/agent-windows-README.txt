Lanet Windows 版
================

Lanet 是无中心服务器的 P2P 虚拟局域网。相同网络密钥的设备自动建立底层协作连接，
只有双方同意加为好友（连接审批通过）的设备才会出现在成员表并互通；优先打洞直连，
失败时经网络内可达成员中继。

【文件】
  lanet.exe      主程序（客户端、DHT 节点、中继服务与 Web 控制台一体）
  wintun.dll     Wintun 驱动，必须与 lanet.exe 同目录
  VERSION        当前版本
  manifest.json  P2P 更新签名清单（签名版发行包提供）
  README.txt     本文件

【系统要求】
  - Windows 10 1809+ 或 Windows Server 2019+，x64
  - 接受启动时的 UAC 管理员授权（创建和配置 TUN 虚拟网卡需要）

【首次使用】
  1. 完整解压发行包，直接双击 lanet.exe，在 UAC 提示中选择“是”。程序已
     内置管理员清单，不需要右键“以管理员身份运行”。
  2. 首次启动会自动打开 http://127.0.0.1:8900。
  3. 在“节点配置”填写节点名称和网络密钥，保存后重启。
  4. 其他机器使用相同网络密钥启动；在“成员与链路”页互发节点 ID 或连接码并
     点同意加为好友，连通后即可按 10.7.x.x 或 <节点名>.lanet 互相访问。

只有首次生成配置时自动打开浏览器。以后从系统托盘菜单打开控制台或退出。

【程序生成的文件】
  lanet.json  节点配置（大部分项重启生效；中继速率与小时流量保存即热生效）
  node.key    Ed25519 身份，决定 PeerID 和稳定虚拟 IP，务必保留
  lanet.db    SQLite 本地地址簿、好友审批记录与公网入口种子表
  state.json  防火墙与局域网端口转发配置，保存后立即生效
  lanet.log   运行日志（自动按大小轮转）

默认情况下这些文件与 lanet.exe 位于同一目录，可随整个目录迁移。不要把同一份
node.key 同时复制给多个在线节点。

【Web 控制台】
  - 成员与链路：好友列表、<节点名>.lanet、IPv4/IPv6、版本、直连/中继状态与待审批；
  - 公网入口：群内公网入口自动共享；可选开启「全域共享」（跨网络密钥/渠道以独立
    极小池 ≤1 MB / 30 秒协助打洞直连，不挤占本群额度）；
  - 防火墙：deny-all、allow-list、allow-all 及来源/协议/端口规则；
  - 局域网转发：把本机或同一物理局域网内的服务暴露给同网络好友；
  - 节点配置：网络密钥、引导方式、对外地址、TUN/智能压缩、防吸血限额与 Windows 服务自启；
  - 运行日志：按需加载最新快照，支持手动刷新与清空缓存。

控制台默认仅监听 127.0.0.1:8900。如改为 0.0.0.0:8900，必须同时设置强密码，
并在 Windows 防火墙中限制访问来源。登录会话有效期为 7 天，内置防爆破限流。

【常用命令行参数】
  -config             配置文件路径，默认程序目录 lanet.json
  -name               节点名称
  -key                网络密钥；留空 = 本机专属默认网络（不与他人互通）
  -bootstrap          逗号分隔的连接种子 multiaddr；留空 = 使用内置入口种子
  -no-default-seed    true / false，默认 false；置 true 关闭内置入口，仅走私有 DHT + mDNS
  -public-dht         启用公共 DHT 临时引导（默认关闭以省流量）
  -public-dht-minutes 公共 DHT 最长运行分钟数，默认 10
  -auto-accept        true / false，默认 false（无人值守服务器可开，普通客户端不建议）
  -listen             逗号分隔的 libp2p 监听地址
  -advertise          自定义对外地址（逗号分隔 IP:端口 或 multiaddr）
  -console            控制台地址，传 - 关闭
  -console-password   控制台密码
  -fw                 deny-all / allow-list / allow-all（官方程序默认 allow-all）
  -tun                true / false，默认 true（TUN 智能压缩默认开启，可在控制台开关）
  -probe              成员链路探测间隔，如 20s
  -max-conns          防吸血：最大 P2P 总连接数（默认 256，范围 32~1024）
  -relay-rate-mb      防吸血：中继总带宽上限 MB/s（默认 2，0 = 禁止帮他人中继）
  -relay-hourly-mb    防吸血：滑动 1 小时中继总流量上限 MB（默认 1024）
  -relay-circuit-mb   防吸血：本群单条中继连接单向流量上限 MB（默认 32）

示例：
  .\lanet.exe -name pc1 -key "our-network-key"
  .\lanet.exe -name pc2 -key "our-network-key"

【发现、路由和防火墙】
  - 连接种子留空时使用程序内置官方入口做首次接触，跨网零配置入网；入网后走私有
    DHT + mDNS。自定义 -bootstrap 会完全覆盖内置入口。
  - Windows 会自动维护 /32 on-link 路由、邻居项及 *.lanet NRPT 域名解析规则；
    日志出现“TUN 网卡 lanet 已就绪”后虚拟 IP 即可被系统应用直接使用。
  - TUN 初始化失败会自动降级；应用协议和端口转发仍可用，原因写入 lanet.log。
  - ICMP 没有端口。deny-all 或未放行相应协议的 allow-list 会导致 ping 不通。

【更新】
  官方裸机程序自动参与签名 P2P 更新：只接受内置 Ed25519 公钥验证通过、且
  SHA-256 一致的新版本。下载完成后会随机延迟 1 到 8 分钟重启。容器和 dev
  构建不启用此机制。

完整文档：https://github.com/ayflying/lanet
