Lanet
=====

Lanet 是无中心服务器的 P2P 虚拟局域网。相同网络密钥的设备经 mDNS 与私有 DHT
自动建立底层协作连接，但只有双方同意加为好友（连接审批通过）的设备才会在成员表
可见并互通；通信优先打洞直连，失败时经网络内可达成员的 Circuit Relay v2 中继。

【发行包内容】
  lanet / lanet.exe  单一主程序（客户端、DHT 节点、中继服务与 Web 控制台一体）
  VERSION            当前版本
  manifest.json      P2P 更新签名清单（签名版发行包提供）
  README.txt         本文件
  wintun.dll         仅 Windows 包附带，必须与 lanet.exe 同目录

【Windows】
  1. 支持 Windows 10 1809+ / Windows Server 2019+ x64。
  2. 双击 lanet.exe 并接受 UAC 提示。程序内置管理员清单，不需要右键提权。
  3. 首次启动自动打开 http://127.0.0.1:8900，在“节点配置”填写名称和网络
     密钥，保存后重启。
  4. 以后通过系统托盘打开控制台或退出。只有首次生成配置时自动打开浏览器。

【Linux】
  1. TUN 需要 root，或 /dev/net/tun + CAP_NET_ADMIN：
       sudo ./lanet -name server-1 -key 'our-network-key'
  2. 默认在配置文件目录读写 lanet.json、lanet.db、state.json 和 lanet.log；
     Linux 身份文件默认是 /data/node.key，请保证路径可写并持久化。
  3. Linux 没有托盘和自动打开浏览器，控制台默认仍为 127.0.0.1:8900。

【网络、审批与防吸血安全】
  - 网络密钥留空 = 按本机身份派生的专属默认网络（不与他人互通）；需互通的设备
    应填写相同非空网络密钥，并在控制台互相添加节点 ID / 连接码并同意审批。
  - 默认启用 TUN、TUN 智能压缩与 allow-all 防火墙，好友可按 10.7.x.x 或
    <节点名>.lanet 访问本机。生产环境请按需配置 deny-all / allow-list。
  - 控制台远程开放为 0.0.0.0:8900 时，必须设置强密码并限制防火墙来源（内置
    按来源 IP 的登录防爆破限流）。
  - 防吸血保护默认开启：最大总连接 256（好友连接永久受保护）、中继总速率 2 MB/s、
    滑动 1 小时总流量 1024 MB、单条中继流量 32 MB，均可在节点配置或参数中调整。
  - 「公网入口 → 全域共享」默认关闭；开启后以独立极小池（单条 ≤1 MB / 30 秒）
    协助跨网络密钥/跨渠道设备完成打洞直连，绝不挤占本群额度。
  - node.key 决定 PeerID 与稳定虚拟 IP，应备份，但不能由多个在线节点共用。
  - TUN 创建失败时自动降级，应用流和端口转发仍能继续工作；查看 lanet.log。

【常用参数】
  -config             配置文件路径
  -name               节点名称
  -key                网络密钥（留空 = 本机专属默认网络）
  -bootstrap          逗号分隔的连接种子 multiaddr；留空 = 使用内置入口种子
  -no-default-seed    true / false，默认 false；置 true 彻底关闭内置入口
  -public-dht         启用公共 DHT 临时引导（默认关闭以省流量）
  -public-dht-minutes 公共 DHT 最长运行分钟数（默认 10，连上同群成员或超时自动退出）
  -auto-accept        true / false，默认 false（仅无人值守中央服务器/种子节点建议开启）
  -listen             逗号分隔的 libp2p 监听地址
  -advertise          自定义对外通告地址（逗号分隔 IP:端口 或 multiaddr）
  -console            控制台地址，传 - 关闭
  -console-password   控制台密码
  -fw                 deny-all / allow-list / allow-all
  -tun                true / false（默认 true；TUN 智能压缩默认开启）
  -probe              成员链路探测间隔，如 5s / 20s（默认 5s）
  -max-conns          最大 P2P 总连接数（默认 256，范围 32~1024）
  -relay-rate-mb      中继总带宽上限 MB/s（默认 2，0 = 禁止帮他人中继）
  -relay-hourly-mb    滑动 1 小时中继总流量上限 MB（默认 1024）
  -relay-circuit-mb   本群单条中继连接单向流量上限 MB（默认 32）

【更新】
  官方裸机程序会从同网络、同平台成员获取 Ed25519 签名的新版本清单，验签并
  校验 SHA-256 后自动暂存并在重启时原子切换；官方容器镜像由内置常驻监督器
  执行签名自更新与崩溃自动回滚（不依赖 docker.sock）。dev 构建自动禁用。

完整文档：https://github.com/ayflying/lanet
