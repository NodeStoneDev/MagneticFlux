# MagneticFlux

A Compass Provider —— 基于 [NodeStone Compass Protocol (NCP)](https://github.com/NodeStoneDev/Compass) 规范开发的 Go 语言 Provider 服务端实现。

## 核心特性

1. **Mojang 官方源定时轮询与多维版本白名单**：
   * 轮询 `version_manifest_v2.json`，支持按版本类型（`allow_types`）、大版本前缀（`major_versions`，自动归并为 `minecraft-<major>-full`）、精确小版本（`exact_versions`）以及每个大版本最多打包数量（`max_versions_per_major`）控制打包规模。
   * 仅当白名单内有尚未合包的新版本时才触发下载与重新合包。
2. **本地文件池永久留存与跨版本复用**：
   * 所有从 Mojang 下载的 `<version>.json`、`<asset_index>.json`、`client.jar`、`libraries` 与 `assets/objects` 均按 RFC 3986 Section 6.2.2 规范化后的 `<cache_dir>/files/<host>/<unescaped_path>` 目录层级保存在本地磁盘。
   * 同一大版本下不同小版本共享的 95% 以上库和资源文件无需重复下载，且在 `state.json` 中缓存每个本地文件的 BEP-52 Merkle 哈希结果，增量重打大版本种子仅需数秒。
3. **BitTorrent v2 (BEP-52) 标准种子打包 (`internal/packer`)**：
   * 支持通过配置项 `packer.piece_length` 自定义分块大小（2 的幂次且 `>= 16384`，如 `16384`、`65536`、`262144`）。
   * 严格按字节序生成 Bencode，自动在 `info` 字典内注入 `ns-schemes` 与 `ns-mirrors`（如 BMCLAPI 镜像源 WebSeed 映射），顶层生成 `piece layers`。
4. **多 NCP 协议版本模块化架构 (`internal/protocol`)**：
   * 通过 `VersionBuilder` 接口抽象不同协议版本，内置 `/v011`（`nscl/v0.11`，默认启用）与 `/v010`（`nscl/v0.10`，兼容保留），可在配置 `protocols.enabled` 中启用。
   * **v0.11 的核心变化**：`nsci` 从内联对象变为 `"sha256:<64hex>"` 指针，入口索引文档（`{"raw_kv":{...}}`）作为独立对象外置，**以自身内容的 SHA-256 作为文件名**写入 `assets/nsci/<sha256>.json`，并在 `assets.direct_file` 中以同一 SHA-256 为 Key 登记其 `delivery.url`。清单体积因此稳定在几 KB 级别，不再随版本数量线性膨胀。
   * 独立单文件同样外置：`version_manifest_v2.json` 不再 base64 内嵌进 `latest.json`，而是以整文件 SHA-256 命名写入 `assets/files/<sha256>`，`assets.direct_file` 条目通过 `delivery.url` 指向它。（规范允许 `integrated` 与 `url` 两种投递方式；这里选 `url`，因为内嵌会让每次 revision 都重传同一份正文，而对象名即内容哈希，天然可缓存。）
   * 上述两类外置对象都是**内容寻址**的：内容不变则文件名不变，发布时若桶内已存在就直接跳过上传。
   * **只有 `latest.json` 与 `latest.json.minisig` 是「按协议版本 × 命名空间」的**（`v011/<namespace>/latest.json`）。`.torrent`、`nsci` 索引文档与独立单文件全部**跨命名空间、跨协议版本共享**，统一放在桶根的 `assets/` 下：`assets/torrents/<infohash>.torrent`、`assets/nsci/<sha256>.json`、`assets/files/<sha256>`。名字本来就是内容哈希，两个命名空间或两个协议版本指向同一个 InfoHash/SHA-256 时指向的是同一份字节，因此重复发布同一个种子不会在桶里留下第二份。新增命名空间或启用第二个协议版本都不会让存储翻倍。
   * v0.11 同时新增 `assets.direct_file` 容器（整文件 SHA-256 → 投递信息，不支持 magnetic；同一 Hash 不得同时出现在 `assets.torrents` 与 `assets.direct_file`），并移除了 `delivery.integrated` 的 `type` 字段——容器本身决定载荷类型。
5. **多存储桶（Multi-Bucket）差异化 NSCL 生成、Minisign 签名与分发 (`internal/publisher`)**：
   * 支持 `local`（本地输出文件夹 HTTP Delivery，配套内置可选 HTTP 静态服务器或对接外部 Nginx/Caddy）与 `s3`（AWS Signature V4，兼容 Cloudflare R2、AWS S3、阿里云 OSS、腾讯云 COS、MinIO）。
   * **每个桶拥有独立的 `public_base_url`**：服务端为每个桶分别渲染包含该桶专属 `delivery.url` 的 `latest.json`，并分别执行 Ed25519 Minisign 签名生成对应的 `latest.json.minisig`。
   * 严格遵循「先输出/上传 `.torrent` 与内容寻址 side object（`assets/nsci/<sha256>.json`），后写入 `latest.json`，最后写入 `latest.json.minisig`」的发布顺序（签名上传失败会重试三次并回读确认可读）。`.torrent` 是桶级共享的，无论启用几个协议版本都只上传一次；side object 因文件名即内容哈希，桶内已存在则跳过上传，因此两个协议版本算出同一份索引时写的是同一个对象。
   * **已知且被接受的取舍**：`latest.json` 与 `latest.json.minisig` 是两次独立的写入，不是原子操作，因此在写入这对文件之间存在毫秒级窗口，客户端可能读到「新清单 + 旧签名」而被验签拒绝。这个窗口无法用对象存储的两次 PUT 消除；客户端有冷却重试，重试即可恢复，故本项目明确接受该现状，不做内容寻址或多版本指针。若要彻底消除，需要在 CDN 层做原子切换（例如 `latest-<revision>.json` + 单对象指针），属于部署侧决定。
  * 发布成功后会清理桶内 `assets/torrents/` 下**清单已不再引用**的旧 `.torrent`（NCP 要求服务端退役旧种子）；清理是尽力而为，失败只记 WARNING，不会把已成功的发布判为失败。**内容寻址的外置对象（`assets/nsci/`、`assets/files/`）不参与清理**：它们的名字就是内容哈希，旧对象不可能是「错的对象」，而删掉一个仍被某份旧 `latest.json` 引用的哈希，会让缓存了那个 revision 的客户端取不到索引——代价是几百 KB 存储，换来每一版都可回溯。清理的存活集合是桶内所有 `latest.json` 引用种子的并集：多个命名空间/协议共享同一存储桶时，各命名空间刚发布的种子不会被其它命名空间的清理误删；清单列举、读取或解析失败时按 fail-closed 跳过该桶清理。同一桶存在多份清单时，最近 1 小时内新上传的 `.torrent` 保留宽限期，避免并发发布时清掉尚未把指针写入的另一方种子。存活集合只包含仍在线上的清单所引用的种子，因此退役某个命名空间或协议版本（删除其清单）后，它独占的种子会在下一次发布被回收，共享的种子会被保留。
  * 发布是「未完成即重试」语义：每轮开始前先把 `publish_pending` 落盘，只有全部桶都上传成功才清除；因此某个桶失败后，后续轮次会持续重试，而不是永远停在旧清单上。
  * 启动时会回读各桶已经在线上的 `latest.json`：若其 `revision` 大于本地 `state.json` 记录（例如状态文件丢失或从旧备份恢复），会自动采用线上更大的 revision 并安排下一次发布，避免发布比客户端已缓存版本更小的 revision 而被整份拒收；若线上清单属于其它 `namespace`，则直接报错退出。
6. **Worker 控制平面模式 (`control_plane`)**：
   * 可选模式。Provider 不再持有签名私钥，也不直接写 `latest.json` / `.minisig`；它只上传内容寻址的不可变对象（`.torrent`、`assets/nsci/*`、`assets/files/*`），清单渲染后交给 Cloudflare Worker 批量签名，最终指针由 Worker 原子写入 R2。
   * Worker 分配 revision、维护构建锁与心跳（默认 900s 租约），并记录已签名/已发布 revision 与 trigger digest；同一 Mojang 状态已发布时其它节点得到 `already_published`，构建失败或心跳丢失时租约到期后可被接手。
   * Provider 启动时用 Worker `/v1/status` 对账 revision（只能向上），本地验签 Worker 返回的 Minisign 后调用 `complete`；Worker 确认发布前，provider 的 `publish_pending` 保持为真，`/healthz` 返回 503。
   * v0.10 / v0.11 仍使用 `latest.json.minisig`；NCP v0.12 草案将签名文件名改为 `latest.json.<revision>.minisig`，由 Worker 按协议版本选择写法。
   * **两种凭证来源**：本地配置模式继续从 `config.json` + 环境变量读取 S3 凭据（兼容保留）；**token-only 托管模式**只需 `MAGNETICFLUX_TOKEN`，Provider 通过 Worker `/v1/provider/bootstrap` 获取完整配置和 S3 凭据，凭据只保存在内存，每天刷新；token 被撤销或刷新失败时清除内存配置/凭据并停止，不会用旧凭据继续打包。
7. **Mod-loader 命名空间（Fabric / Forge / NeoForge）**：
   * 通过 `server.namespace` 选择 `modloader_fabric`、`modloader_forge` 或 `modloader_neoforge`，按热门版本集合为每个 `(Minecraft 版本, loader 版本)` 打一颗独立种子，命名分别为 `fabric-<mc>-<loader>`、`forge-<mc>-<version>`、`neoforge-<mc>-<version>`。
   * 仅支持 NCP v0.12（`protocols.enabled` 必须为 `["v012"]`）与固定 `packer.piece_length: 65536`；不需要 Mojang `whitelist`，也不会请求 Mojang 版本清单。
   * 热门集合随上游元数据更新：只重打发生变化或失效的种子，保留未变化的种子状态与缓存；发布沿用 `v012/<namespace>/latest.json`、`nsci` 与内容寻址 torrent 对象。镜像挂载表使用 `packer.web_seed_mirrors`，写入各命名空间的 NSCL 而不写入种子。

---

## 目录结构

```text

├── cmd/provider/main.go            # CLI 入口、定时轮询守护进程与内置 HTTP Delivery 服务
├── configs/config.example.json     # 完整配置文件模板
├── configs/config.controlplane.example.json # 控制平面配置模板（仅 S3/R2 桶；也作为托管模式写入 Worker 的机器配置种子）
├── configs/config.modloader-fabric.example.json   # modloader_fabric 配置模板
├── configs/config.modloader-forge.example.json    # modloader_forge 配置模板
├── configs/config.modloader-neoforge.example.json # modloader_neoforge 配置模板
├── internal/
│   ├── config/                     # 配置结构体加载与校验
│   ├── controlplane/               # Worker HTTP 客户端（bootstrap/锁/心跳/签名/完成/状态）
│   ├── modloader/                  # Fabric/Forge/NeoForge 种子解析、热门版本选择与确定性描述
│   ├── mojang/                     # Mojang 轮询、白名单过滤、依赖解析与并发缓存下载引擎
│   ├── norm/                       # RFC 3986 URL 规范化与 NSFID (url:<Base64> / sha256:<Hex>) 编码
│   ├── packer/                     # BitTorrent v2 (BEP-52) Merkle 树、Bencode 与种子构建器
│   ├── protocol/                   # 多协议版本模块化接口 (/v011, /v010 ...)
│   │   ├── protocol.go             # VersionBuilder 接口、BuildContext、SideObject
│   │   ├── objects.go              # v010/v011 共享的对象路径、URL 与磁力链接构造
│   │   ├── v011/                   # NCP v0.11.0 实现（nsci 外置 + assets.direct_file）
│   │   ├── v010/                   # NCP v0.10.0 实现（内联 raw_kv，兼容保留）
│   │   ├── v012/                   # NCP v0.12.0 实现（web_seed_mirrors + 确定性打包）
│   ├── publisher/                  # 多存储桶差异化发布驱动 (Local Directory + S3 V4)
│   ├── service/                    # 轮询-下载-打包-签名-多桶分发全链路编排服务
│   ├── signer/                     # 纯 Go Minisign 密钥生成、签名与验签实现
│   └── state/                      # 本地持久化状态与文件 Merkle 缓存管理
├── Dockerfile                      # 多阶段构建 Docker 镜像
├── docker-compose.yml              # 本地签名模式部署编排
├── docker-compose.controlplane.yml # 本地配置的 Worker 控制平面模式编排（仅 /healthz）
└── docker-compose.managed.yml      # token-only 托管模式编排（无 configs 卷、无 S3 环境变量）
```

---

## Mod-loader 命名空间

MagneticFlux 可以为 Fabric、Forge 与 NeoForge 各运行一个独立 Provider；每个 Provider
只维护自己的命名空间、revision 与上游镜像表：

| `server.namespace` | 热门集合 | 种子名 |
| :--- | :--- | :--- |
| `modloader_fabric` | 每个 stable Minecraft 版本当前最新的 stable Fabric loader | `fabric-<mc>-<loader>` |
| `modloader_forge` | 每条有 installer 的版本线当前推荐版本（`recommended` 优先，缺失取 `latest`） | `forge-<mc>-<version>` |
| `modloader_neoforge` | 每条有 installer 的版本线按 Minecraft 版本取最大版本（stable/beta，排除无法映射的快照） | `neoforge-<mc>-<version>` |

要点：

* 只支持 `protocols.enabled: ["v012"]`，`packer.piece_length` 固定为 `65536`；配置校验会拒绝其它组合。
* 不需要也不会使用 `mojang.whitelist`；mod-loader Provider 从不读取 `version_manifest_v2.json`，
  种子完全由上游 loader 元数据与 installer/profile 决定。
* `modloader.*` 的六个上游地址均可覆写（默认官方源）；示例配置已包含默认值。
* `packer.web_seed_mirrors` 采用挂载表语义：`from` 是子路径前缀，`to` 是镜像基地址列表，
  `to: []` 明确屏蔽该前缀；同一 host 内 `from` 不可重复。该表既写入 NSCL，也作为 Provider
  自身取数时的回退镜像表（见「Provider 取数镜像回退」）。种子和发布的 URL 始终是官方源，
  修改镜像不会改变任何 InfoHash；发布 NSCL 时若未配置该表，仍会回退到旧 `packer.ns_mirrors`
  的整路径挂载映射，但 Provider 取数回退只使用 `web_seed_mirrors`，未配置时 HTTP 行为不变。
  推荐按示例显式配置 `web_seed_mirrors`。
* 种子内有 3 类文件：installer/profile/library；Fabric 的 `intermediary` 与 `fabric-loader`
  jar 在 profile 中没有哈希，旧版 Forge/NeoForge 的部分 library 也缺少 SHA-256 或长度
  （或只给出 Maven 坐标）。Provider 会在打包前按 URL 去重下载这些文件，计算
  SHA-1/SHA-256/长度后再纳入种子描述；任一文件解析失败都会中止发布，不生成半成品。
* v012 种子的 `created_by`、tracker 与创建时间由确定性打包规范固定，`packer.created_by`、
  `packer.trackers` 不会影响生成的 InfoHash；全局默认 tracker 与示例配置均为规范值
  `https://tracker.nodest.one/announce`。
* 热门版本变化时旧种子被撤销（对应 torrent 对象由发布器按 NSCL 引用清理），旧版本转入长尾。
  状态保存在 `modloader_seeds`，缓存 torrent 的缺失、被改动或配置摘要变化都会触发重打。

命令行示例（单次同步便于验证；去掉 `-once` 即为常驻轮询）：

```bash
go build -o magneticflux ./cmd/provider

./magneticflux -config ./configs/config.modloader-fabric.example.json -once
./magneticflux -config ./configs/config.modloader-forge.example.json -once
./magneticflux -config ./configs/config.modloader-neoforge.example.json -once
```

使用 Docker 时，可把 `docker-compose.yml` 中的 `./configs/config.json` 换成对应的
`configs/config.modloader-*.example.json`（或复制为 `configs/config.json`），并保留
`./data` 与只读 `./keys` 挂载。一个 `data` 目录只服务一个命名空间；多个 mod-loader
Provider 应使用各自的 `storage.cache_dir`、`storage.state_file` 与输出目录（示例配置已按
命名空间分开）。

---

## Docker 部署指南

### 1. 准备配置文件

```bash
cp configs/config.example.json configs/config.json
cp .env.example .env          # 填 R2_/S3_ 凭据与 MF_UID/MF_GID；.env 已在 .gitignore 里
# 按需修改 configs/config.json 中的 whitelist、piece_length 以及 buckets 的 public_base_url
```

`.env` 不会被提交（`.gitignore` 里已有该行），仓库只提供 `.env.example`。`docker compose` 会自动读取同目录的 `.env`；直接 `docker run` 时用 `-e` 或 `--env-file` 传同样的变量。buckets 的 `access_key_env`/`secret_key_env` 指的是**环境变量名**，不是密钥本身——配置文件里不会出现明文凭据。

> 配置文件缺失时服务会直接退出，不再回落到内置默认配置——默认配置对应全量 Mojang 目录（约 900 个版本、上百 GiB），静默回落在容器里表现为「启动成功但疯狂下载」。

配置校验是**严格**的：拼错的键名、写错的时长、错的类型都会让进程带着明确错误退出，而不是被静默忽略后按默认值继续跑。几条容易踩的：

* `whitelist` 的 `allow_types`、`major_versions`、`exact_versions` 不能全空——全空等于「所有类型」，也就是当前 926 个版本、约 126 GiB 下载量（`modloader_*` 命名空间除外，它们不需要白名单）。
* `max_versions_per_major` 默认 `0`（该大版本下所有小版本）。协议要求一个大版本种子覆盖其全部小版本；设成 `2` 只会让客户端请求 `1.21.1` 时查不到而回退直连。
* `major_versions` 的条目数不能超过 `max_major_groups`（`0` = 不限），超出会报错而不是静默丢弃。
* 每个桶的 `name` 必须唯一；`local` 桶的 `local_dir` 必须唯一；`http_listen` 非空时 `http_serve_dir` 必须是某个本地桶的 `local_dir`，否则内置 HTTP 服务会对所有已发布文件回 404。`control_plane.enabled=true` 时允许 `http_serve_dir` 为空，此时内置 HTTP 服务只提供 `/healthz`。
* `namespace` 只允许 `[a-z0-9._-]`，且不能含 `..`（它会成为每个桶下的目录名）。
* `piece_length` 必须是 2 的幂、不小于 16384、不大于 16777216。
* `ns_mirrors` 是**合并**语义：写 `{}` 不会清空内置镜像列表，要清空请显式写 `null`（`trackers: []` 则会真正清空，但见下一条）。
* `packer.trackers` 必须至少有一个 tracker：magnet 链接必须带 `&tr=`，而没有任何 announce 的种子对「还没有 peer」的客户端毫无用处。支持 `http://`、`https://` 和 `udp://`；`udp://` 必须写显式端口（`udp://tracker.opentrackr.org:1337/announce`），没有默认端口可猜。桶级 `trackers` 不再支持——种子只构建一次，桶里若声明另一份 tracker 列表，就会和它自己分发的种子里的 announce 互相矛盾。
* 桶的 `prefix` 会自动出现在 `delivery.url` 里（清单是 `https://cdn.example.com/<prefix>/v011/<namespace>/latest.json`，共享对象是 `https://cdn.example.com/<prefix>/assets/torrents/...`），与对象真正写入的键保持一致；`delivery.url` 指向 404 时客户端会静默回退直连 HTTPS，所以这条一旦不一致，P2P 分发看起来是开着的却从未生效。
* NCP-URL 重编码（`internal/norm`）按 v0.11 §3.4 使用保留集 `A-Za-z0-9 - _ . ~ ! * ( )`，`%HH` 一律大写。相比 v0.10 只多了 `! * ( )` 三个字符，而「只含旧保留集的路径在新旧规则下产物相同」（规范规则 9），所以历史种子不需要因为这次升级而重打包。
* 清单签名使用 Minisign 的**预哈希**算法（`ED`，对 BLAKE2b-512 摘要签名），与官方 CLI 默认一致；验签同时接受旧的 `Ed`，因此已发布的旧清单不会失效。
* `mojang.assets_base_url` 默认 `https://resources.download.minecraft.net`，只有自建镜像或本地联调才需要改它。
* 内置 HTTP 服务只用于本地验证；生产请把 `http_listen` 改到 `127.0.0.1:8080` 或用反代挡在前面——它没有任何鉴权。
* `mojang.max_attempts`（默认 `5`，`1..20`）与 `mojang.stall_timeout`（默认 `60s`，`5s..10m`）见下一节；`mojang.request_timeout`（默认 `60s`）现在只作用于**文档类**请求（版本清单、单个版本的 JSON），不再限制大文件下载的总时长。

### 下载重试与超时

`0.1.1` 及更早版本的下载器有一个会在大文件上必然触发的缺陷：`http.Client` 设了 60 秒**总额**超时，而它覆盖整个 body 读取。`client.jar` 动辄 30 MB 以上，于是每次都在第 60 秒被砍掉，重试三次后整轮失败——日志表现为 `failed after 3 attempts: context deadline exceeded`，看起来像网络问题，实际上是超时模型错了。

现在的模型把「慢」和「死」分开处理：

* **不设总额**。慢但仍在传输的连接可以一直下完，只要它持续有进展。
* **停滞看门狗**。`stall_timeout` 内一个字节都没收到就判定连接已死：取消本次尝试、换一个连接重试，而不是继续等。
* **重试有预算**。`max_attempts` 控制尝试次数，退避带抖动（约 0.5s 起、每次翻倍、封顶 30s），避免所有 worker 同时重连同一个 CDN 节点。
* **永久性错误不重试**。`400/401/403/404/405/410/451` 直接失败并标记 `not retrying`——一个已经不存在的对象重试五次只是浪费 5 倍时间，还会在日志里把自己伪装成网络抖动。
* **`request_timeout` 只用于文档**。清单和版本 JSON 有明确的「总时长」语义，大文件没有。

判据是「有没有进展」，不是「花了多久」：这正是 30 MB 的 jar 与 3 KB 的清单需要的不同规则。

### Provider 取数镜像回退

`packer.web_seed_mirrors` 除了发布进 NSCL 供客户端使用，也用于 Provider 自己向上游取数：

* **官方优先**。配置了镜像的 URL 先请求官方源；官方成功时不会访问镜像。只有传输错误、超时、
  可重试的 `408/429/5xx`、响应体错误或下载校验失败才会按挂载表顺序尝试镜像候选。官方明确的
  永久性状态（如 `400/401/403/404/405/410/451`）保持权威，不会因为镜像存在而改写结果。
* **候选按 NCP §3.5 挂载规则构造**。对规范化后的官方 URL 取 host 与子路径，在同一 host 的挂载项中
  选择与子路径匹配且 `from` 最长的一项（`from == ""` 匹配全部，否则要求相等或以 `from/` 为前缀）；
  `to: []` 不产生候选。基地址只展开 `$$`→`$`；仍含 `${PROVIDER_URL}`、`${MANIFEST_URL}` 等
  模板变量的基地址会被跳过，因为 Provider 侧没有客户端变量上下文。镜像 URL 为「基地址 + 子路径
  去掉 `from` 后的剩余部分」，并按 `to` 顺序去重。
* **官方失败快速降级**。URL 有镜像候选时，官方尝试只对「等待响应头」设一个很短的预算
  （默认 `3s`；一旦收到响应头即停止计时，不会截断正在接收的大文件正文）。失败后该 host 进入
  短期降级（默认 `5m`），期间同一 host 的后续请求优先走镜像；冷却结束后重新尝试官方源。
  镜像全部失败时仍会做一次最后一次官方尝试，避免慢但可用的官方源被永久绕过。
* **下载仍逐候选校验**。`EnsureDownloaded` / `DownloadBatch` 对每个候选返回的正文都按
  `ExpectedSize` / `ExpectedSHA1` 校验并在失败时清理临时文件；缓存路径、种子文件中的 URL、
  发布内容与 InfoHash 都由官方 URL 决定，从官方或镜像取回同一份字节得到的结果完全一致。
* **调用范围**。回退接入 `modloader.Client` 的文档/installer/缺失 facts 取数与 installer 探测，
  以及 Download Engine 的文档、manifest、批量下载与 mod-loader 种子文件下载；错误信息会列出
  尝试过的候选，便于排查。引擎与 mod-loader 客户端共享同一份 host 降级状态。

### 2. 启动容器

```bash
docker compose up -d --build
```

`Dockerfile` 用两个 build arg 标识镜像：

```bash
# GO_VERSION 是构建用的工具链，必须 >= go.mod 的 go 指令（语言下限，当前 1.22）；
# 默认取当前稳定版（见 Dockerfile）。标准库会被静态链进二进制，用旧小版本构建等于
# 把那个小版本的 net/http、crypto/x509 公告一起发布出去。
docker build --build-arg GO_VERSION=1.27 \
             --build-arg VERSION="$(git describe --tags --always --dirty)" \
             -t magneticflux:local .
```

镜像自带的 `HEALTHCHECK` 会请求 `/healthz`：发布未完成或上一次发布失败时容器直接进入 `unhealthy`，避免「容器是绿的但 CDN 上还是旧清单」。要可复现构建，请把基础镜像按 digest 固定（`golang:1.22-alpine@sha256:...`）。

* 密钥的生成与存放见下面的「私钥放在数据卷之外」：私钥不在数据卷里，且以只读方式挂进来。
* 本地输出文件夹默认挂载在 `./data/output/local-http`，内置 HTTP 服务默认监听 `:8080`：
  * 清单地址：`http://<your-host>:8080/v011/minecraft/latest.json`
  * 签名地址：`http://<your-host>:8080/v011/minecraft/latest.json.minisig`
  * 种子目录（跨命名空间与新老协议版本共享，只存一份）：`http://<your-host>:8080/assets/torrents/<torrenthash>.torrent`
  * 入口索引文档（v0.11 外置，文件名即其自身内容的 SHA-256，同样共享）：`http://<your-host>:8080/assets/nsci/<sha256>.json`——具体哈希由 `latest.json` 的 `nsci` 字段给出，不需要手工拼接。
  * 独立单文件（同样按 SHA-256 命名，无扩展名）：`http://<your-host>:8080/assets/files/<sha256>`——哈希取自 `assets.direct_file` 的 Key。

### 3. 私钥放在数据卷之外

示例配置把私钥放在 `/app/keys/minisign.key`，`docker-compose.yml` 用 `./keys:/app/keys:ro` 把它**只读**挂进来，并设 `"auto_generate": false`。三条理由：

1. **密钥不是数据**。`./data` 里是缓存和状态，删掉只是重下重算；私钥删掉就是换了一个身份，而客户端认的是公钥。把两者放在同一个卷里，等于让「清缓存」和「换签名身份」变成同一个操作。
2. **只读**。provider 只需要读私钥，写权限只会扩大攻击面：拿到 shell 的人如果能改写私钥，就能签出任何清单。
3. **缺钥时大声失败**。`auto_generate: true` 在卷丢失后会静默生成一把新钥，服务看起来完全正常，但所有客户端都会拒收——这种故障没有任何告警信号。设为 `false` 后，缺钥等于启动失败。

首次生成，两种等价做法，任选其一：

```bash
# A. 用本地编译好的二进制（最可控，普通用户即可完成）
go build -o magneticflux ./cmd/provider
./magneticflux -keygen ./keys/minisign.key

# B. 用容器跑一次。注意要临时把 ./keys 从只读改成可写，否则 -keygen 会失败
mkdir -p keys
docker compose run --rm -v ./keys:/app/keys magneticflux -keygen /app/keys/minisign.key
```

B 方案生成的文件属主是容器内的 uid（默认 `100`）。宿主机上不需要读它；若确实要读（例如备份），用 `sudo` 或 `sudo chown -R "$(id -u):$(id -g)" keys`。

把 `keys/minisign.key.pub` 里那一行 `RW...` 发给客户端配置 `provider.minisign_keys`。之后任何时候都可以核对身份是否被换过：

```bash
docker compose run --rm magneticflux -keycheck
```

**从旧部署迁移**（密钥原本在 `./data/keys/`）：

```bash
mkdir -p keys
mv data/keys/minisign.key data/keys/minisign.key.pub keys/
sudo chown -R 100:101 keys
# 然后把 config.json 的 minisign 改成：
#   "private_key_path": "/app/keys/minisign.key",
#   "auto_generate": false
docker compose up -d
```

现有 `state.json` 里固定了公钥，所以换路径不影响身份；`-keycheck` 会告诉你 `state: matches the pinned key`。如果它报 `signing key changed`，说明你将用一把与已发布清单不同的密钥签名——先停下，把原来的私钥找回来。

### 4. 目录权限（bind mount 必读）

容器里的进程不是 root：镜像内固定 `uid 100 / gid 101`。而 `./data:/app/data` 这样的 bind mount 会让容器看到**宿主目录的属主**，于是在宿主机上 `data/` 属于 `ubuntu`(1000) 时，容器写不进去——表现就是启动即退出：

```
Failed to create HTTP serve dir data/output/local-http: mkdir data/output: permission denied
```

这条错误只在很深的地方出现，且不说「挂载」「属主」半个字，所以做了两层处理：

1. **entrypoint 自动对齐**（默认生效）。镜像入口脚本以 root 起、只做一件事：把 `/app/data` 的属主改成 `MF_UID:MF_GID`，然后用 `su-exec` 降权到该 uid 执行 `magneticflux`。业务进程始终是非 root。默认 `MF_UID=100 / MF_GID=101`，想让数据文件在宿主机上属于你自己，改成宿主 uid 即可：

   ```bash
   MF_UID=$(id -u) MF_GID=$(id -g) docker compose up -d
   # 或写进同目录的 .env（git 已忽略）
   ```

   已经是 root 属主的命名卷不需要任何操作——Docker 会用镜像里的属主初始化它，脚本里那次 `chown -R` 直接跳过（大缓存目录不会每次启动都重排属主）。

2. **启动前自检**（`internal/preflight`）。进程在创建任何子目录之前，先对每个必须可写的目录各做一次真实写入探针（不是查权限位——只读 bind mount 的权限位看起来是可写的）：`storage.cache_dir`、`storage.state_file` 所在目录、`minisign.private_key_path` 所在目录、`server.http_serve_dir`，以及每个启用的 `local` 桶的 `local_dir`。任何一个失败，会把**全部失败的目录一次列完**，并给出可直接执行的修复命令：

   ```
   [Main] insufficient filesystem permissions:
   the provider cannot write to 4 required directories (running as uid 100, gid 101):
     - asset cache ./data/cache: mkdir ./data: permission denied
     - state file directory ./data: ...
   hint: these paths usually live on a volume whose owner is not the process user.
         Either give the host directory to this user:
           sudo chown -R 100:101 <host path>
         ... or let the entrypoint do it at startup (the default in docker-compose.yml):
           MF_UID=100 MF_GID=101 docker compose up -d
         A named volume avoids the question entirely: Docker seeds it with the image's ownership.
   ```

   `./data` 一处挂载同时承载缓存、状态、密钥和本地投递目录，所以一次报四条是正常的——这正是要让运维一次看完的原因。

`./configs` 在 compose 里是 **`:ro` 只读挂载**：配置只读不写，做成只读能把「误写配置目录」变成挂载层的显式错误，也避免 entrypoint 去改宿主机上的配置文件。注意源文件不存在时 Docker 会建一个**空目录**顶替，程序会以 `Config file ... is not readable` 退出，而不是静默用默认配置。

自定义 `user:`（Kubernetes `securityContext`、`docker run --user`）会跳过 entrypoint 的对齐逻辑——那是刻意的：既然你指定了身份，就不该再替你做 chown。此时请自行保证 `/app/data` 对该 uid 可写，否则会命中上面那条自检错误。

---

## Worker 控制平面模式

`control_plane.enabled=true` 时，Provider 与 Worker 的分工是：

| 组件 | 负责 |
|---|---|
| Provider | 轮询 Mojang、下载/缓存、打包 torrent 与 side objects、上传不可变对象到桶、请求签名、本地复核签名、心跳、完成后汇报 |
| Worker（Cloudflare Workers + D1 + R2） | 校验机器 token、分配 revision、构建租约/心跳/过期回收、按 key 签发 NSCL 的 Minisign、以原子 claim 写最终 `latest.json` 与 `.minisig`、记录审计日志 |

Provider **不需要也不应该持有 Minisign 私钥**；私钥只存在 Worker secret 中。Provider 配置 `control_plane.public_key` 用于本地复核 Worker 返回的签名，并固定写入 `state.json`（与本地签名模式相同的防换钥检查）。

### Token-only 托管模式（推荐，`docker-compose.managed.yml`）

这是“只需要一个 token 就能完整部署”的模式：Provider 不挂载 `config.json`，也不需要 `S3_*` 环境变量，只配置 `MAGNETICFLUX_TOKEN`（`MAGNETICFLUX_CONTROL_PLANE_URL` 可选，默认 `https://flux.nodest.one`）。

* **启动**：Provider 请求 `GET /v1/provider/bootstrap`（Bearer token）。Worker 校验 token/机器状态后返回 `name`、`generatedBy`、`namespace`、`bucket` 列表、`configVersion`、`stateVersion`、`refreshAfterSeconds`、完整 `config`，以及每个 bucket 的 S3 `credentials`（endpoint/region/bucket/prefix/force_path_style/access_key/secret_key）。
* **配置与凭据合并**：Provider 严格解析完整 `config`，用 Worker 返回的机器身份覆盖 `server.worker_id` / `server.namespace`，用 `credentials` 覆盖 enabled bucket 的 S3 连接参数和密钥，并清空 `access_key_env` / `secret_key_env`；`buckets`、`credentials` 与机器 bucket 集合必须完全一致。合并后的配置通过正常的 `Validate` 后才启动。凭据只存在于进程内存，**不会写入 `config.json`、`state.json`、日志或磁盘**。
* **Worker 侧准备**（具体命令以 Worker 仓库 README 为准）：应用 `0002` 迁移；设置 Worker secret `CREDENTIAL_ENCRYPTION_KEY`（base64 编码的 32 字节密钥，用于加密 D1 中的 S3 凭据）；用 `scripts/config.mjs set` 写入完整机器配置；用 `scripts/credentials.mjs set` 写入/轮换 S3 凭据；用 `scripts/machine.mjs create` 创建机器 token；`BOOTSTRAP_REFRESH_SECONDS` 控制刷新间隔（默认 86400 秒）。
* **每日刷新与故障语义**：Provider 按 Worker 返回的间隔（默认 24h）在同步边界重新 bootstrap。`stateVersion` / `configVersion` 变化时重建内部 `ProviderService` 并切换到新凭据；`generatedBy` / `namespace` / bucket 集合或 `http_listen` / `http_serve_dir` 变化被视为需要重启（清空内存配置与凭据并退出，容器重启后按新配置启动）。**任何 bootstrap/refresh 失败**（token 被撤销返回 401/403，或 Worker/控制面不可用）都会清空内存配置和 S3 凭据并退出，不会用旧配置或旧凭据继续打包。运行中 acquire/sign/complete 遇到 401/403 会立即触发一次刷新，刷新失败同样清空并停止。
* **部署**（在仓库根目录）：
  ```bash
  cat > .env <<'EOF'
  MF_UID=...
  MF_GID=...
  MF_HOST_DATA_DIR=/home/admin/apps_data/MagneticFlux/data
  MAGNETICFLUX_TOKEN=...
  # 可选：MAGNETICFLUX_CONTROL_PLANE_URL=https://flux.nodest.one
  EOF
  chmod 600 .env
  docker compose -f docker-compose.managed.yml up -d --build
  ```
  `docker-compose.managed.yml` 通过 `command: ["-managed"]` 强制托管模式（镜像内仍带默认 `config.example.json`，但不会读取）；也支持在**没有 config 文件且未显式传 `-config`** 时，只要设置了 `MAGNETICFLUX_TOKEN` 就自动进入托管模式。不需要 `configs/` 卷，也不需要 `S3_ACCESS_KEY` / `S3_SECRET_KEY`。
* **检查/调试**：`docker compose -f docker-compose.managed.yml run --rm magneticflux -managed -keycheck` 会通过 bootstrap 获取公钥并与 `state.json` 中固定的公钥核对；`/healthz` 仍在容器内 8080 端口提供。单次同步可加 `-once`（与 `-force-publish` 组合使用需谨慎）。
* **兼容性**：下方“本地配置模式”完整保留。`docker-compose.controlplane.yml`（挂载 `config.json` 并从 `.env` 读取 `S3_*`）和本地签名模式的 `docker-compose.yml` 都不受影响；只有显式 `-managed` / `MAGNETICFLUX_MANAGED=1`，或默认配置路径缺失且设置了 `MAGNETICFLUX_TOKEN` 时才会进入托管模式。

### 本地配置模式（兼容，保留）

从 `configs/config.controlplane.example.json` 复制 `configs/config.json`，关键差异：

* `control_plane.enabled`: `true`，`url` 为 Worker 源站（例如 `https://flux.nodest.one`；只允许 origin，不带路径），`token_env` 指定保存机器 token 的环境变量名，`public_key` 为客户端信任的 Minisign 公钥（`RW...`），`request_timeout` 为单次 Worker API 超时（默认 `2m`，示例 `30s`）。
* `server.worker_id` 必须与 Worker 中该 token 绑定的 `generatedBy` 完全一致；`server.namespace` 与 `protocols.enabled` 也必须与 Worker 配置一致（Worker 默认允许 `v010,v011`，因此示例同时启用两个协议）。`worker_id` 会写入公开 NSCL 的 `generatedBy`，请使用固定的公开别名，不要包含主机名、机房或服务器编号等内部信息。
* 只能启用 `s3` 桶；`local` 桶需删除或设 `enabled: false`。`http_serve_dir` 留空时内置 HTTP 服务只提供 `/healthz`，不再提供静态投递。
* `minisign` 块保留 `auto_generate: false` 即可，不需要 `private_key_path`；`-keycheck` 在控制平面模式下打印并核对 `control_plane.public_key` 与 state 中固定的公钥。

### 本地配置模式部署（ali121 示例）

```bash
mkdir -p /home/admin/apps/MagneticFlux /home/admin/apps_data/MagneticFlux/data
# 把仓库放到 /home/admin/apps/MagneticFlux，将 config.controlplane.example.json 复制为 configs/config.json
mkdir -p configs
cp configs/config.controlplane.example.json configs/config.json
cat > .env <<'EOF'
MF_UID=$(id -u)
MF_GID=$(id -g)
MF_HOST_CONFIG_DIR=/home/admin/apps/MagneticFlux/configs
MF_HOST_DATA_DIR=/home/admin/apps_data/MagneticFlux/data
S3_ACCESS_KEY=...
S3_SECRET_KEY=...
MAGNETICFLUX_TOKEN=...
EOF
chmod 600 .env
# 首次接管或强制修复时使用；正常运行不加 -force-publish
docker compose -f docker-compose.controlplane.yml run --rm magneticflux -once -force-publish
docker compose -f docker-compose.controlplane.yml up -d --build
```

* 数据目录默认 `./data` 挂载到 `/app/data`；生产部署按 `MF_HOST_DATA_DIR` 指向 `/home/admin/apps_data/MagneticFlux/data`（配置目录同理可用 `MF_HOST_CONFIG_DIR`）。首次全量构建会下载全部白名单版本；在 2 vCPU / 1.6 GiB 主机上示例把 `mojang.concurrency` 降到 8，若出现内存压力可进一步降到 4。**不要**为了省资源缩小 whitelist：清单只描述白名单内的版本，缩小会让已有版本从新清单中消失。
* `docker-compose.controlplane.yml` 不发布 8080 端口；容器健康检查请求 `http://127.0.0.1:8080/healthz`。需要查看状态时在容器内执行 `wget -qO- http://127.0.0.1:8080/healthz`。
* `.env` 与 `configs/config.json` 不要提交进 Git；本模式中 `S3_*` 仍用于 Provider 直接上传不可变对象，`MAGNETICFLUX_TOKEN` 只用于 Worker API。托管模式见上一节。
* 首次启动前必须让 Worker D1 的 revision 不低于线上现有 `latest.json` 的 revision（见 Worker 仓库的 `scripts/bootstrap.mjs`）；不允许把 D1 重置为 0。Worker 已发布某 revision 后不能回退，局部上传失败时保持 pending，由后续更高 revision 修复。
* 迁移用的 `can_force` token 只在首次接管/修复时需要；接管完成后应换成普通 token 或关闭该机器的 force 权限。

### Worker 端约定

Worker 仓库（`NodeStoneDev/MagneticFluxWorker`）提供 D1 迁移、机器 token 管理（`scripts/machine.mjs`，明文 token 只显示一次）与 `bootstrap` 脚本。API 为 `/v1/locks/{acquire,heartbeat,release,complete}`、`/v1/sign`、`/v1/status` 与 `/healthz`；错误码包括 `lock_held`、`already_published`、`stale_revision`、`lease_lost`、`publish_in_progress`、`publish_commit_failed`、`r2_write_failed` 等。Provider 对 `lock_held` / `already_published` 视为正常等待，对 `lease_lost` / `revision_mismatch` 立即取消当前租约上下文，对 5xx 的签名/完成请求做有限重试；`r2_write_failed` 与 `publish_commit_failed` 不会盲目重试完成请求（可能已写入部分指针），需按 Worker 运维说明处理后重试。

---

## 本地编译与命令行参数

`go.mod` 里的 `go 1.22` 是**语言下限**，不是要发货的工具链：标准库会被静态链进二进制，用旧的小版本构建等于把那个小版本的 `net/http`、`crypto/x509` 公告一起发出去。CI 因此分两路——`1.22.x` 只验证下限仍可编译，其余 job（测试、fuzz、lint、govulncheck）跑 `stable`；Docker 镜像的 `GO_VERSION` 默认取当前版本（见 Dockerfile 注释）。

```bash
# 运行全部单元测试与端到端测试
go test -v ./...

# 一条命令跑 CI 同款门禁（gofmt 检查 + go vet + go test）
make verify

# 其他常用目标：make build / make race / make cover / make lint / make vuln / make keys / make docker

# 编译二进制文件
go build -o magneticflux ./cmd/provider

# 手动生成一对新的 Minisign 密钥
./magneticflux -keygen ./keys/minisign.key
# 目标路径已存在时会被拒绝；确实要覆盖旧密钥再加 -keygen-force（旧私钥会被销毁，
# 客户端在拿到新公钥之前会拒收所有新签名）

# 打印当前签名密钥的 key id 与指纹，并核对它是否与 state.json 里固定的公钥一致（不一致退出码为 1）
./magneticflux -config ./configs/config.json -keycheck

# 单次执行一轮轮询、打包、签名与发布后退出（适合 Cron 或 CI 调试）
./magneticflux -config ./configs/config.example.json -once

# 常驻守护进程运行
./magneticflux -config ./configs/config.json

# token-only 托管模式（不读本地 config；从 Worker 获取完整配置与 S3 凭据）
MAGNETICFLUX_TOKEN=... ./magneticflux -managed

# 托管模式单次同步 / 密钥核对（也可在 docker-compose.managed.yml 中加 -once / -keycheck）
MAGNETICFLUX_TOKEN=... ./magneticflux -managed -once
MAGNETICFLUX_TOKEN=... ./magneticflux -managed -keycheck

# 打印构建版本（发布产物由 -ldflags "-X main.version=..." 注入，未注入时为 dev）
./magneticflux -version
```

`/healthz` 不再恒返回 200：当存在未完成的发布（`publish_pending`）或上一次发布会话记录到错误时，返回 503 并输出 `status=degraded`、当前 `revision`、`published_revision` 与 `last_publish_error`，便于监控直接告警。

---

## 构建、测试与发布

| 命令 | 作用 |
| --- | --- |
| `make verify` | CI 同款门禁：gofmt 检查 + `go vet` + `go test` |
| `make race` | `go test -race`，并发路径改动后必跑 |
| `make cover` | 生成 `coverage.out` 并打印总覆盖率 |
| `make lint` | `golangci-lint`（需自行安装） |
| `make vuln` | `govulncheck`（需自行安装） |
| `make docker` | 带 `VERSION` 构建镜像 |

CI（`.github/workflows/ci.yml`）在每次 push 与 PR 上跑四组任务：`test`（格式、vet、`-race` 测试、覆盖率）、`fuzz`（`FuzzEncodeBencodeRoundTrip` 与 `FuzzNormalizeURLDoesNotPanic` 各 20 秒）、`lint`（golangci-lint + govulncheck）、`docker`（真实构建镜像）。推送 `v*` 标签时 `.github/workflows/release.yml` 会先在**打标签的那棵树**上跑一遍完整测试，再用 `gh release create --generate-notes --verify-tag` 创建 release。工作流本身不上传任何附件：GitHub 给每个 release 自动附加 `Source code (zip)` 与 `Source code (tar.gz)`，那正是 `git archive` 会打出的同一棵树，自己再传一份只会得到同一份内容的重复文件。本项目是服务端，二进制由使用方自行 `go build` 或 `docker build` 产生，发布页因此不提供平台归档——这样也就不必替别人构建的二进制承担标准库版本与签名的责任。

本地 fuzz 时若 `%TEMP%` 不可写，把 `TMP`/`TEMP`/`GOFUZZCACHE` 指到工作区内即可，例如：

```bash
TMP=./.gotmp TEMP=./.gotmp GOFUZZCACHE=./.gotmp/fuzzcache \
  go test -run '^$' -fuzz FuzzNormalizeURLDoesNotPanic -fuzztime 30s ./internal/norm/
```
