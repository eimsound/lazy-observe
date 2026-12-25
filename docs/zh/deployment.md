# 部署指南

lazy-observe 提供单机嵌入式（All-in-One）发布包、Linux 容器镜像、[Docker Compose](https://github.com/eimsound/lazy-observe/blob/main/deploy/compose/README.md) 与 [systemd](https://github.com/eimsound/lazy-observe/blob/main/deploy/systemd/README.md) 参考配置，以及支持单副本嵌入式和多副本高可用集群的 Helm Chart。备份、恢复、升级、回滚和密钥轮换见[运维手册](operations.md)；接入外部看板见 [Grafana 与 Perses 对接指南](grafana-perses.md)。

## 安装发布版

从 GitHub Releases 安装最新版本（设置 `PREFIX` 可覆盖默认的 `/usr/local`）：

```sh
curl -fsSL https://raw.githubusercontent.com/eimsound/lazy-observe/main/scripts/install.sh | sh
lazy-observe server
```

执行安装脚本时传入 `VERSION=v1.2.3` 可安装指定版本。当前不计划通过系统包管理器分发。

发布包中只有一个可执行文件，内嵌 Web UI 与四套受管存储可执行文件。首次启动时，网关会校验这些内嵌文件并将其解压到配置的数据目录下。

## 容器运行

```sh
docker run --rm -p 3100:3100 -v lazy-observe-data:/data \
  ghcr.io/eimsound/lazy-observe:latest
```

默认只需对外暴露 HTTP 网关端口 `3100`。可选的原生 OTLP/gRPC 端口 `4317` 默认关闭（`otlp_grpc.enabled: false`）。请持久化挂载 `/data`。官方镜像基于 distroless `nonroot`，以非 root 用户 `65532:65532` 运行，且不含 Shell。非 Kubernetes 环境下需要安全加固时，请参考 [Docker Compose 参考配置](https://github.com/eimsound/lazy-observe/blob/main/deploy/compose/README.md)（含单机嵌入式 All-in-One 与外部存储两种配置）或 [systemd 服务单元](https://github.com/eimsound/lazy-observe/blob/main/deploy/systemd/README.md)。

## 单机嵌入式（All-in-One）

受支持的构建目标为 Linux `amd64` 与 `arm64`，且必须保持 `CGO_ENABLED=0`。

```sh
mise run dist
./bin/lazy-observe server --data-dir ./data
```

`mise run dist` 会按生产形态在本地构建二进制，内嵌当前平台已校验的存储清单与可执行文件。保持 `storage_bin_dir` 为空（默认值），网关会在启动时把这些内嵌文件解压到 `data_dir/bin`。

HTTP 网关监听 `:3100`，可选的 OTLP/gRPC 监听端口 `:4317` 默认关闭（`otlp_grpc.enabled: false`）。受管存储子进程只监听固定本机回环地址，切勿对外暴露：

- VictoriaMetrics：`127.0.0.1:18428`
- VictoriaLogs：`127.0.0.1:19428`
- VictoriaTraces：`127.0.0.1:20428`
- `vmagent`：`127.0.0.1:22428`

首次启动创建 `admin` 账号时，服务端会生成随机密码并写入 `<data_dir>/initial-admin-password`（权限 `0600`），日志只输出该文件的路径。管理员首次登录必须修改该密码，未改密前其他接口均不可访问。同一次启动会打印一次 `default` 项目的上报 API Token。随机密码不会写入日志，初始化完成后这两项凭据都不会再次打印。

每个受管子进程拥有独立的重启循环。杀掉其中一个存储子进程不会改变网关 PID，也不会停止其他信号存储；健康与就绪接口会把该组件标记为重启中，直到其 `/health` 探针恢复成功。重启退避在当前指数退避时长的 50% 到 100% 之间做等幅抖动，上限由 `process.restart_max` 控制。正常关停会先停用这些重启循环，再排空 `vmagent`，最后优雅关闭存储写入进程。

受管的 VictoriaMetrics、VictoriaLogs 和 VictoriaTraces 每 1 秒把内存数据刷盘一次，Trace ID 索引也使用同样的 1 秒间隔。同目录重启门禁会等待这一落盘窗口结束后再终止进程组。

若在本地开发前端且不想重新打包内嵌 UI：

```sh
cd web
mise exec -- pnpm install --frozen-lockfile
mise exec -- pnpm dev
```

Vite 监听 <http://localhost:5173>，并将 `/api` 代理至网关。

## 配置参考

复制[示例配置文件](https://github.com/eimsound/lazy-observe/blob/main/config.example.yaml)并通过 `--config` 启动：

```sh
cp config.example.yaml config.yaml
./bin/lazy-observe server --config config.yaml
```

配置优先级从高到低依次为：命令行参数、`LO_*` 环境变量、YAML 配置文件、内置默认值。服务端会拒绝未知的 YAML 字段。时长字段支持 Go 时长语法（如 `30s`、`4h`）以及整天写法（如 `14d`）。

示例配置文件列出了规范的路径式环境变量名，例如 `LO_STORAGE_METRICS_QUERY_URL` 与 `LO_RETENTION_REPLAY`。服务端不接受简短兼容别名。

### 服务与存储配置

| YAML 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `listen` | `:3100` | 对外 HTTP 网关监听地址 |
| `otlp_grpc.enabled` | `false` | 开启原生 OTLP/gRPC 上报（链路、指标、日志） |
| `otlp_grpc.listen` | `:4317` | 原生 OTLP/gRPC 监听地址（开启后生效） |
| `otlp_grpc.max_recv_bytes` | `54525952` | OTLP/gRPC 单条解码后消息大小上限（字节，默认 52 MiB） |
| `ingest_rate_limit.enabled` | `false` | 为 HTTP 与 OTLP/gRPC 上报开启按项目隔离的令牌桶限流；下列阈值均为单应用副本限额，不访问 Redis（见[版本矩阵](version-matrix.md)） |
| `ingest_rate_limit.requests_per_second` | `500` | 单副本内单项目每秒上报请求数上限 |
| `ingest_rate_limit.burst` | `1000` | 单副本内单项目上报突发请求配额 |
| `ingest_rate_limit.bytes_per_second` | `0` | 可选单项目每秒字节吞吐上限（`0` 表示不限制字节数） |
| `ingest_rate_limit.max_tracked_projects` | `4096` | 内存中同时跟踪的项目限流桶上限 |
| `metrics_endpoint.enabled` | `false` | 暴露网关自身运行指标的 Prometheus 文本端点（`/metrics`） |
| `metrics_endpoint.bearer_token` | 空 | 可选静态 `Authorization: Bearer <token>` 抓取凭据 |
| `metrics_endpoint.allow_unauthenticated` | `false` | 允许在内网免鉴权抓取 `/metrics`；配置 `bearer_token` 时禁止开启 |
| `data_dir` | `./data` | 元数据、本地 Blob、生成文件与内嵌存储二进制根目录 |
| `serve_web_ui` | `true` | 由网关直接提供内嵌 Web UI |
| `external_url` | 空 | 控制台对外访问根地址（`http(s)://host[:port]`，不含路径、查询串或锚点）。配置后告警通知将附带可点击的控制台绝对链接；留空时不附带链接 |
| `topology` | 空 | 显式声明拓扑：`""`、`all-in-one`、`standalone` 或 `ha`。设为 `ha` 时若缺少 PostgreSQL、Redis、S3、共享密钥文件或外部信号端点，启动直接失败 |
| `standalone` | `false` | 使用外部信号存储 |
| `storage_bin_dir` | 空 | 可选开发或离线覆写目录；留空则使用校验后的内嵌 Victoria 二进制 |
| `meta.db_url` | 空 | 留空时使用 `data_dir/meta/lazy-observe.db`；否则填写 `sqlite://...`、`postgres://...` 或 `postgresql://...` |
| `meta.migration_lock_timeout` | `60s` | PostgreSQL 迁移咨询锁等待上限 |
| `storage.metrics.cluster` | `false` | 使用 VictoriaMetrics 集群的 `vmselect`/`vminsert` 路径；需处于 standalone 模式 |
| `storage.metrics.tenant_account_id` | 空 | 平台级无符号 32 位 VictoriaMetrics 账号 ID；开启集群模式时必填 |
| `storage.metrics.query_url` | 空 | standalone 模式必填；VictoriaMetrics 查询根地址或 `vmselect` 根地址 |
| `storage.metrics.ingest_url` | 空 | VictoriaMetrics 写入根地址或 `vminsert` 根地址；非集群 standalone 模式下可选，当 `storage.metrics.cluster` 为 `true` 或 `topology` 为 `ha` 时必填；接收 Prometheus remote-write 1.0（`/api/v1/write`）、OTLP 与 Web Vitals，除非 `scrape.mode` 为 `disabled`，否则配置后启用 `vmagent` |
| `storage.logs.url` | 空 | standalone 模式下 VictoriaLogs 根地址（未同时配置分拆读写地址时必填） |
| `storage.logs.query_url` | 空 | 可选 `vlselect` 查询地址覆写；留空回退至 `storage.logs.url` |
| `storage.logs.ingest_url` | 空 | 可选 `vlinsert` 写入地址覆写；留空回退至 `storage.logs.url` |
| `storage.traces.url` | 空 | standalone 模式下 VictoriaTraces 根地址（未同时配置分拆读写地址时必填） |
| `storage.traces.query_url` | 空 | 可选 `vtselect` 查询地址覆写；留空回退至 `storage.traces.url` |
| `storage.traces.ingest_url` | 空 | 可选 `vtinsert` 写入地址覆写；留空回退至 `storage.traces.url` |
| `redis.enabled` | `false` | 启用基于 Redis 的共享会话以及登录、通知与 AI 限流（遥测摄取限流始终为单副本本地执行） |
| `redis.addr` | `127.0.0.1:6379` | 启用 Redis 时的连接地址 |
| `redis.password` | 空 | 可选 Redis 密码；生产环境应通过 Secret 注入 |
| `redis.db` | `0` | Redis 逻辑库编号 |
| `redis.key_prefix` | `lazy-observe` | 全部网关副本共享的键前缀 |
| `self_monitoring.enabled` | `true` | 通过内置 Go SDK 与自监控项目观测 lazy-observe 自身 |
| `self_monitoring.web` | `true` | 在 `self_monitoring.enabled` 为 `true` 时，为已登录的 Web 控制台会话启用浏览器端自监控（JS/React 错误、Web Vitals 与同源 Fetch 链路追踪） |
| `self_monitoring.web_replay` | `false` | 在 `self_monitoring.enabled` 与 `self_monitoring.web` 均启用时，为 Web 控制台自监控开启仅报错时录制的 Session Replay（`onErrorOnly`） |
| `self_monitoring.profiling` | `false` | 为常驻网关进程开启持续性能剖析 |

> 在多副本 HA 部署（含滚动升级期间）中，共享同一元数据数据库的全部副本必须保持 `self_monitoring.enabled`、`self_monitoring.web` 与 `self_monitoring.web_replay` 配置一致。任意副本若以 `self_monitoring.web: false`（或 `self_monitoring.enabled: false`）启动，都会在启动引导阶段吊销其他在线副本正在下发给已登录浏览器的共享 `self-monitoring-web` Token。

### 保留策略、对象存储、告警与进程配置

| YAML 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `retention.metrics` | `90d` | 内嵌 VictoriaMetrics 保留时长 |
| `retention.logs` | `14d` | 内嵌 VictoriaLogs 保留时长 |
| `retention.traces` | `7d` | 内嵌 VictoriaTraces 保留时长 |
| `retention.replay` | `3d` | 会话回放元数据与 Blob 清理期限 |
| `retention.sourcemaps` | `90d` | Source Map 清理期限 |
| `retention.alert_events` | `30d` | 告警事件清理期限 |
| `retention.profiles` | `7d` | 性能剖析元数据与 Blob 清理期限 |
| `retention.issues_closed` | `true` | 已解决或已忽略的 Issue 静默满 90 天后删除 |
| `replay.cleanup_interval` | `1h` | 历史回放清理间隔配置项；平台保留清理器当前使用自身默认的 1 小时间隔 |
| `blob.backend` | `local` | 会话回放、Source Map 与剖析数据存储后端：`local` 或 `s3` |
| `blob.s3.bucket` | 空 | `blob.backend` 为 `s3` 时必填 |
| `blob.s3.region` | `us-east-1` | AWS 区域 |
| `blob.s3.endpoint` | 空 | 可选 S3 兼容服务根地址；设置后自动启用 path-style 访问 |
| `blob.s3.access_key` | 空 | 可选静态凭据，须与 `blob.s3.secret_key` 成对配置 |
| `blob.s3.secret_key` | 空 | 可选静态凭据，须与 `blob.s3.access_key` 成对配置 |
| `alert.storm_threshold` | `10` | 同一告警分组触发风暴抑制前的告警数量阈值 |
| `alert.group_wait` | `30s` | 原生告警规则的分组首次聚合等待时长；平台告警（`new_issue`、`regression`、`error_rate_spike`）在持久状态跃迁时直接入队，不受其影响 |
| `alert.repeat_interval` | `1h` | 原生告警规则持续触发时再次通知的默认间隔，也是告警风暴汇总的分桶时长；每条原生规则可用自己的 [`repeat_interval`](version-matrix.md) 覆盖（`1m` 至 `7d`）。重复通知在每次评估时判断，实际间隔不会短于规则的评估间隔 |
| `scrape.mode` | `auto` | 内嵌 `vmagent` 抓取模式：`auto`（单节点直接运行，HA 模式通过 PostgreSQL 选主）或 `disabled` |
| `error_inbox.max_items` | `100000` | 持久化错误 Inbox 条目上限，超出后返回 `503` 与 `Retry-After` |
| `error_inbox.max_bytes` | `1073741824` | 持久化错误 Inbox 字节上限（1 GiB），超出后返回 `503` 与 `Retry-After` |
| `error_inbox.readiness_items` | `80000` | 触发就绪探针降级的错误 Inbox 条目阈值 |
| `error_inbox.readiness_bytes` | `838860800` | 触发就绪探针降级的错误 Inbox 字节阈值（800 MiB） |
| `error_inbox.receipt_retention` | 未设置（继承 `retention.logs`） | 已完成错误回执的保留时长，用于对至少一次重投做去重；接受正时长，省略该键或设为 `0`（`0s`）以继承 `retention.logs`（拒绝负值与空字符串）。Standalone/HA 模式下应与外部 VictoriaLogs 保留期一致 |
| `process.startup_timeout` | `20s` | 单个受管子进程启动健康检查超时 |
| `process.shutdown_timeout` | `15s` | 受管子进程关停超时 |
| `process.restart_initial` | `1s` | 受管子进程重启退避初始间隔（抖动前） |
| `process.restart_max` | `1m` | 受管子进程重启退避最大间隔 |
| `process.drain_timeout` | `20s` | 网关在途请求与 Issue 批处理排空超时 |
| `process.component_port_offset` | `0` | 本地多实例隔离测试使用的受管子进程端口偏移；正常部署保持 `0` |
| `security.csrf` | `true` | 为会话鉴权的写操作强制校验双重提交 CSRF Token（`LO_SECURITY_CSRF`、`--security-csrf`） |
| `security.session_secure_cookie` | `false` | 网关前置 TLS 终止时为会话与 CSRF Cookie 添加 `Secure` 属性 |
| `security.audit_retention` | `90d` | 管理审计事件清理期限（`LO_SECURITY_AUDIT_RETENTION`、`--audit-retention`） |
| `security.tls_cert` | 空 | 原生 TLS 1.2+ 证书文件路径，须与 `security.tls_key` 成对配置 |
| `security.tls_key` | 空 | 原生 TLS 1.2+ 私钥文件路径，须与 `security.tls_cert` 成对配置 |
| `security.trusted_proxies` | `[]` | 可信反向代理 IP 或 CIDR 列表，用于读取 `X-Forwarded-For` 计算客户端限流 IP |
| `security.secret_key_file` | 空 | 平台 AES-256-GCM 密钥文件路径；留空使用 `<data_dir>/secret.key` |
| `security.admin_password_file` | 空 | 运维托管的首次 `admin` 密码文件路径 |
| `security.outbound_allowlist` | `[]` | 从出站 SSRF 非公网地址拦截（回环、RFC 1918 / ULA 内网、CGNAT、NAT64、废弃 IPv4 兼容 `::/96`、废弃站点本地 `fec0::/10`、6to4 `2002::/16`、Teredo `2001::/32`、组播与保留网段）中显式豁免的 CIDR、主机名或 `host:port` 列表，作用于抓取目标（保存时校验，并在抓取建连时经进程内受鉴权回环出站代理强制执行）、通知渠道（含项目内 `member` 管理与测试的渠道）和 AI 端点；链路本地地址（`169.254.0.0/16`、`fe80::/10` 以及链路本地组播 `224.0.0.0/24`、`ff02::/16`）与云元数据地址（`169.254.169.254`、Azure WireServer `168.63.129.16`、`100.100.100.200`、`fd00:ec2::254`、GCP IPv6 `fd20:ce::254`、NAT64 `64:ff9b::/96` 或 `::/96` 中嵌入的对应 IPv4 地址以及元数据主机名）始终拦截。含 IPv6 zone 标识的条目（如 `fc00::1%eth0` 或 `[::1%lo]:9100`）会在配置校验阶段被拒绝 |
| `ai.pricing_file` | 空 | 可选静态 LLM Token 定价覆写文件路径 |
| `ai.agent.mode` | `auto` | 网关根据实际拓扑选择执行方式。可显式指定 `embedded` 或 `external` |
| `ai.agent.concurrency` | `1` | 每个 Agent 的并发数，范围 1–64。SQLite 上限为 8 |
| `ai.agent.lease_duration` | `30s` | 平台下发的租约时长，最短 1ms |
| `ai.agent.lease_renew_interval` | `10s` | 正数，实际续租间隔不超过租约时长的三分之一 |

### 首次管理员密码

当元数据数据库中不存在名为 `admin` 的用户时（例如首次连接空库启动），服务端会自动创建 `admin` 账号；若此时缺少 `default` 项目，也会一并创建。如果 `admin` 账号被删除，下次启动会重新创建并生成新的初始密码。

- `security.admin_password_file`（环境变量 `LO_SECURITY_ADMIN_PASSWORD_FILE`）指定存放初始密码的文件路径。服务端会忽略首尾空白与末尾换行，要求密码不少于 8 个字符。以这种方式提供的密码视为运维自行指定，不会强制首次登录改密。
- 未配置该字段时，服务端会生成随机密码，在创建账号前以 `0600` 权限写入 `<data_dir>/initial-admin-password`，日志只打印绝对路径而不输出密码。该密码必须在首次登录时修改：带有 `must_change_password` 标记的账号只能访问 `/api/auth/me`、修改密码或登出，其余接口统一返回 `403 password_change_required`。

多副本部署必须配置 `security.admin_password_file`（或在 Helm 中使用 `adminPassword` Secret）。否则随机密码文件只会出现在抢到初始化锁的那一个副本上，而在 `standalone-ha` 模式下，Pod 的 `data_dir` 卷使用 `emptyDir`。后续启动若发现 `admin` 已存在，不会生成密码文件，原有密码保持不变。

忘记密码时，可直接通过 CLI 连接配置文件与元数据数据库重置任意账号密码，无需知晓原密码：

```bash
lazy-observe admin reset-password --config /etc/lazy-observe/config.yaml
lazy-observe admin reset-password --username operator --password-file /run/secrets/operator-password
```

命令默认重置 `admin`，通过 `--username` 可指定其他账号。只有目标为 `admin` 且未配置 `security.admin_password_file` 时，才允许使用自动生成密码模式。该模式会把新密码以 `0600` 权限写入 `<data_dir>/initial-admin-password`，终端只打印路径，并给账号打上 `must_change_password` 标记。若目标文件已存在，命令会先输出 `replacing existing <path>` 再覆盖，不显示原文件内容。

其他所有账号，以及配置了 `security.admin_password_file` 的部署（涵盖全部 HA 部署），都必须传入 `--password-file`；命令会拒绝生成随机密码，避免改写部署方托管的文件。`--password-file` 遵循与 `security.admin_password_file` 相同的规则：忽略首尾空白、至少 8 个字符、不强制下次登录改密。命令直连元数据数据库，吊销目标账号的全部会话（即使未启用 Redis 也在下一次请求立即生效）；若账号不存在则返回非零退出码。开启 `redis.enabled` 时需传入相同的 `redis.*` 配置，以便同步吊销 Redis 中的会话并广播跨副本认证缓存失效。命令还会写入一条 `actor` 为 `cli` 的 `auth.password_reset` 审计事件。

开启 `redis.enabled` 时，命令会同时清除该账号在 Redis 中的登录失败锁定计数，重置后即可登录。未启用 Redis 的单进程部署把锁定计数保存在网关内存中，CLI 无法触及；若账号正被锁定，请重启网关。

管理员通过 Web UI 或 `POST /api/auth/password` 修改完随机密码后，网关会自动删除 `<data_dir>/initial-admin-password`。只有真正删除失败时才会记录警告日志；文件已不存在时保持静默，且两种情况都不会导致改密失败。网关不会删除 `security.admin_password_file` 指向的文件，HA 部署的共享初始密码文件在改密后保持原样。

### 平台加密密钥

`security.secret_key_file`（环境变量 `LO_SECURITY_SECRET_KEY_FILE`）指定平台 256-bit AES-256-GCM 密钥的文件路径；环境变量只传路径，不传密钥明文。该密钥用于加密元数据中的敏感字段，例如在 **系统 → AI 设置** 配置的 AI Provider API Key（密文存库，绝不返回浏览器）；服务端同时用它派生内置自监控项目的上报 Token，而不以可还原形式存库。

密钥文件内容为 32 字节随机数据的标准 base64 编码（有无等号填充均可）。服务端会忽略首尾空白与换行，可以直接使用 `openssl rand -base64 32` 的输出。密钥必须来自密码学安全随机源，不得使用人工口令或对口令做 KDF 派生：人工口令可被字典攻击还原，一旦命中，既能匹配库中指纹，也能解开全部密文。该字段留空时默认使用 `<data_dir>/secret.key`：首次启动以 `0600` 权限生成新密钥；文件已存在时只读不写，并在进程整个生命周期内常驻内存。

共享同一元数据数据库的全部副本必须读取相同密钥，服务端会在启动阶段强制校验。首次启动时，服务端对固定标签计算密钥的 128-bit HMAC-SHA256 指纹，写入元数据表 `platform_key_fingerprints`（不存密钥本身），并在日志中输出密钥路径与指纹。此后每次启动都会计算本地密钥指纹并与库中记录比对：一致则正常启动；不一致则在网关、存储和初始化执行前直接退出（非零退出码），并打印密钥路径、新旧指纹、可能原因和恢复步骤。多副本首次并发连接空库时，插入操作带条件约束，只会写入一条指纹，其余副本读取该记录并核验，不会互相覆盖。这样就把原先静默损坏 AI 配置、派生冲突自监控 Token 的隐患，变成了启动即拦截。

指纹是截断后的单向摘要，不会泄露密钥明文，可以写入工单和日志。不过拿到数据库备份的人仍可离线拿完整候选密钥去验证指纹，因此密钥本身必须保持 32 字节真随机。

Helm Chart 会将单一 Secret 以只读方式挂载到 `/etc/lazy-observe-key/secret.key`，来源为 `encryptionKey.existingSecret`，或在 `encryptionKey.autoGenerate` 为 `true` 时使用 Chart 托管的 `<fullname>-encryption-key`。`standalone-ha` 模式若两者均未提供，无论副本数为多少（包括 1 副本）都会拒绝渲染模板：它的 `/data` 是 `emptyDir`，元数据数据库在外部，Pod 内生成的密钥随 Pod 重建而丢失，新 Pod 会因指纹失配被拒且无法找回原密钥。请设置 `encryptionKey.existingSecret` 或保持 `encryptionKey.autoGenerate=true`。带 PVC 的 `allinone` 模式把密钥保存在 PVC 内的 `data_dir`；不带 PVC 的 `allinone` 把密钥与元数据数据库放在同一个 `emptyDir` 中，两者同生同灭，不会出现指纹失配。

出现指纹失配说明当前配置的密钥与初始化部署时不同，恢复有两条路径：

1. **恢复原密钥（常规情况）。** 把原来的密钥文件放回原位（GitOps 场景下还原先前的 Secret 内容）并重启。历史密文未被改写，恢复后即可正常读取。
2. **确认主动轮换。** 仅在旧密钥确实永久丢失且接受放弃既有密文时，才显式登记当前密钥。轮换属于全集群操作：服务端只在启动时校验指纹，因此必须先停止全部副本（Kubernetes 中先缩容至 0）。若仍有旧副本在线，它会继续用旧密钥加密写入，导致轮换后的副本无法解密。

   ```sh
   lazy-observe admin reset-key-fingerprint --config /etc/lazy-observe/config.yaml
   ```

   该命令要求密钥文件必须已存在，绝不会自动创建或改写文件，防止写错路径或漏挂 Secret 导致录入无效指纹。执行后会更新库中指纹、输出旧指纹与新指纹，并记录一条 `actor` 为 `cli` 的 `security.key_fingerprint_reset` 审计事件。对同一密钥重复执行会输出 `already recorded` 且不做修改。系统不会自动轮换，只有运维手动执行该命令才会变更记录。完成后再用新密钥启动各副本。

   在 Kubernetes 中，通过 Job 挂载与 Deployment 相同的配置 ConfigMap 和密钥 Secret，并使用与 Deployment 一致的镜像及 tag：

   ```yaml
   apiVersion: batch/v1
   kind: Job
   metadata:
     generateName: lazy-observe-key-rotation-
   spec:
     template:
       spec:
         restartPolicy: Never
         containers:
           - name: rotate
             image: ghcr.io/eimsound/lazy-observe:<same tag as the Deployment>
             args: ["admin", "reset-key-fingerprint", "--config", "/etc/lazy-observe/config.yaml"]
             env:
               - name: LO_META_DB_URL
                 valueFrom:
                   secretKeyRef:
                     # 若使用运维自管 Secret，替换为 secret.existingSecret 指定的名称。
                     name: <release>-lazy-observe
                     key: postgres-url
             volumeMounts:
               - name: config
                 mountPath: /etc/lazy-observe
                 readOnly: true
               - name: encryption-key
                 mountPath: /etc/lazy-observe-key
                 readOnly: true
         volumes:
           - name: config
             configMap:
               name: <release>-lazy-observe
           - name: encryption-key
             secret:
               secretName: <release>-lazy-observe-encryption-key
               # Project the same key name and path as the Deployment. With
               # encryptionKey.existingSecret, use that Secret's name instead;
               # when encryptionKey.key is not the default `secret.key`, add
               #   items: [{key: <encryptionKey.key>, path: secret.key}]
               # so security.secret_key_file in the ConfigMap still resolves.
               items:
                 - key: secret.key
                   path: secret.key
   ```

   使用 `kubectl run` 配合相同的 `--env` 与 `--overrides` 卷挂载同样可行，只要该 Pod 能访问元数据数据库并读取密钥文件。

轮换不是透明重加密，旧密文不会被重新封装，原有加密数据保持不可读。实操中需重新进入 **系统 → AI 设置** 输入并保存 AI Provider API Key，用新密钥重新加密入库。换用新密钥后，下次启动也会派生新的自监控项目 Token（`self-monitoring`，以及启用 `self_monitoring.web` 时的 `self-monitoring-web`），并由启动引导自动吊销旧密钥派生的 `self-monitoring` 与 `self-monitoring-web` Token，旧凭据随即无法再用于上报。

请像备份数据库一样妥善备份该密钥，密钥丢失后旧密文不可找回。`platform_key_fingerprints` 表已并入元数据基线，若元数据数据库（SQLite 文件或 PostgreSQL 库）由较早预览版基线创建，启动会在指纹校验之前先因 `metadata migration 1 checksum mismatch` 失败。公开预览期间请按[运维手册](operations.md)重建该开发库并保留原密钥文件，首次启动即会记下当前密钥指纹。

### 可选 AI 访问层

AI 功能默认关闭，仅管理员可通过 **系统 → AI 设置** 或 `PUT /api/ai/settings` 配置 Provider（`openai`、`anthropic`、`deepseek` 或 `ollama`）、可选 `base_url`、模型与 API Key。Provider 配置和 API Key 存于元数据数据库，API Key 由 `security.secret_key_file` 加密且绝不返回浏览器。服务端 YAML 与 `LO_AI_*` 环境变量不提供 Provider 或 API Key 配置项，可通过 `ai.pricing_file`（`LO_AI_PRICING_FILE`）配置静态 LLM Token 定价覆写。

启用全局 AI 后，管理员可以测试连接，用户可以生成和解释 MetricsQL 与 LogsQL。生成的查询通过按项目隔离的网关执行，受响应大小和耗时限制。项目成员和管理员可以手工发起 Issue 分析。要自动分析未来的新 Issue，管理员还需在对应项目开启 `automatic_issue_analysis_enabled`。分析异步执行，错误摄取与告警分发无需等待模型。

**发送给模型的数据。** 服务器会汇总错误事件、堆栈、关联链路与日志、发布信息和服务指标，将容量裁剪后保留的证据原样发送给配置的 AI 提供商。上下文预算只控制体积和相关性，不提供隐私脱敏。请在 SDK 或客户端配置采集与脱敏规则，决定哪些数据能到达服务器。LLM 可观测性中的提示词和回答原文采集另由 SDK 显式开启。

`issue_analysis_history_retention_days` 可设为 1–365 天，默认值 `null` 继承 `retention.logs`。详见[运行历史清理](operations.md#34-issue-ai)和[接口与设置](version-matrix.md)。

从源码验证时，`mise run e2e-issue-ai` 使用临时实例、真实 Victoria 存储、本地模拟模型和 Webhook，无需外部 API Key。`mise run e2e` 在全局 AI 关闭时验证核心流程。

### HA 与外置 Issue AI Agent

`ai.agent.mode`（`LO_AI_AGENT_MODE` 或 `--ai-agent-mode`）为 `auto` 时，`all-in-one` 和 `standalone` 运行内嵌 Agent，`ha` 使用外置 Agent。升级 HA 部署时请安排独立的 Agent。外置模式下每个网关继续维护任务、清扫过期租约，只有 Agent 执行 Issue 分析的模型请求。没有 Agent 时任务保持 `pending`，超过可领取时间 24 小时会被取消。

管理员通过 `POST /api/ai/agent-tokens` 创建凭据，将仅显示一次的 `value` 写入权限为 `0600` 的文件。`loa_` 持有者能读取任意项目可领取任务的遥测上下文及 Provider API Key。限制文件和 Secret 的读取权限。禁止把明文 Token 放入命令参数或环境变量。文件只能包含一个 Token，可在末尾加一个 LF 或 CRLF。

```sh
lazy-observe agent --platform-url https://observe.example.com \
  --token-file /run/secrets/issue-ai --name worker-east --concurrency 2
```

必填参数也可由 `LO_AI_AGENT_PLATFORM_URL`、`LO_AI_AGENT_TOKEN_FILE` 提供。平台地址不能包含用户信息、查询串或片段，客户端不跟随重定向。除回环地址外默认要求 HTTPS。仅在可信隔离网络上显式传入 `--allow-insecure-http` 才允许明文传输，连接上能看到所有凭据。

`--instance-id` 默认随机生成，运行中的每个进程都必须唯一。`--name` 默认使用实例 ID。默认每 `3s` 轮询一次（`--poll-interval`），每 `30s` 发送心跳（`--heartbeat-interval`）。用 `--concurrency` 和 `--lease-renew-interval` 调整并发度和续租间隔。这些参数及明文开关对应的环境变量使用 `LO_AI_AGENT_` 前缀，参数名大写且连字符改为下划线。通过 `GET /api/ai/agents` 确认 `mode=external` 和 `alive=true`。轮换时替换文件并重启进程，确认上线后吊销旧 Token。SIGTERM 或 SIGINT 会取消在途请求。

`--config` 可读取 YAML 的 `ai.agent.concurrency`、`ai.agent.lease_renew_interval`、`outbound.allowed_hosts` 列表与 `outbound.allow_private_destinations`。命令行优先于环境变量，环境变量优先于文件。外置进程独立控制出站访问。私有 Provider 优先用 `--outbound-allowed-hosts`（`LO_OUTBOUND_ALLOWED_HOSTS`）按主机和端口放行。`--allow-private-outbound`（`LO_OUTBOUND_ALLOW_PRIVATE_DESTINATIONS`）会扩大允许范围。保存设置时还要满足网关白名单。`POST /api/ai/test` 由网关发起，请用一次手工分析验证 Agent 的实际连通性。

### 告警通知中的控制台链接

配置 `external_url`（环境变量 `LO_EXTERNAL_URL`、参数 `--external-url` 或 Helm 值 `externalURL`）为控制台对外访问根地址（例如 `https://observe.example.com`，不含路径、查询串或锚点）后，出站告警通知将自动附带可点击的绝对链接。留空时不附带任何控制台链接。

各通知类型对应的链接目标如下：

- **Issue 告警**（`new_issue`、`regression`、`issue_ai_analysis`）：`<external_url>/issues/<id>?project=<slug>`
- **规则告警**：单条告警指向 `<external_url>/alerts?fingerprint=<fp>&project=<slug>`；聚合多条告警指向 `<external_url>/alerts?project=<slug>&rule=<rule>`
- **告警风暴**：`<external_url>/alerts?project=<slug>&status=firing`
- **错误率突增**（`error_rate_spike`）：`<external_url>/issues?project=<slug>`
- **通知渠道测试**：`<external_url>/alerts/channels?project=<slug>`（缺少项目标识时回退 `<external_url>/alerts/channels`）

各渠道渲染形式：

- **飞书（Feishu）**：卡片底部主按钮（`View in lazy-observe`）。
- **钉钉（DingTalk）与企业微信（WeCom）**：Markdown 链接 `[View in lazy-observe](...)`。
- **Slack**：`mrkdwn` 链接 `<url|View in lazy-observe>`。
- **邮件（`smtp`）**：正文首行显示 `View in lazy-observe: <url>`，随后附 JSON 载荷。`issue_ai_analysis` 邮件仅在链接后附一行摘要。
- **Webhook**：JSON 载荷附带可选字段 `url` 与 `alerts[].url`。

IM 消息（飞书、钉钉、企业微信、Slack）保持精简。聚合通知只展示 1 条代表告警并附 `(+N more)`。代表告警按级别从高到低（`critical`/`fatal`、`error`、`warning`、`info`）、持续时间最久、指纹最小依次选出；其余告警通过控制台链接查看。

- 规则配置了 `annotations.summary` 时，渲染后的摘要直接作为标题，如 `[FIRING][CRITICAL] prod / node-1 磁盘使用率 95% (+11 more)` 或 `[RESOLVED] prod / node-1 磁盘使用率 95%`，正文不再列出标签。
- 未配置摘要时，标题回退为规则名，如 `[FIRING][WARNING] prod / DiskFull (+11 more)`，正文为代表告警的一行 `k=v` 标签；已体现在标题里的标签（`alertname`、`project`、`project_id`、`source`、`kind` 与级别）不再重复。
- Issue 告警标题为 `new_issue: <Issue 标题>` 或 `regression: <Issue 标题>`。`new_issue` 告警立即发送，不等待自动 AI 分析。已有摘要时可附带摘要，回归告警不附带旧分析。
- 在项目 AI 配置中开启 `notify_on_automatic_analysis` 后，自动分析成功时会单独发送 `issue_ai_analysis` 通知。该开关默认关闭，独立于 `new_issue` 开关。完成通知沿用项目已启用的渠道、静默、抑制与限流规则，不参与告警风暴合并。即时消息和邮件正文仅含 `AI analysis: <ai_summary>` 与已配置的控制台链接。Webhook 在 `alerts[].annotations.ai_summary` 中提供摘要。
- 飞书卡片头按状态着色：恢复为绿色，`critical`、`error` 与告警风暴为红色，`warning` 为橙色，`info` 为蓝色。

打开链接时，浏览器标签页会切换到链接所指项目；项目不存在或无权访问时，控制台显示错误页，不会展示其他项目的数据。

链接在通知发送阶段动态生成（而非入队时固化），修改 `external_url` 后对已入队或重试中的通知同样生效。

## 独立部署（Standalone）

Standalone 模式仍运行网关、进程内告警引擎、元数据数据库、Blob 存储以及可选的 `vmagent`。最小配置如下：

```yaml
standalone: true
storage:
  metrics:
    query_url: "http://victoria-metrics:8428"
    ingest_url: "http://victoria-metrics:8428"
  logs:
    url: "http://victoria-logs:9428"
  traces:
    url: "http://victoria-traces:10428"
```

发布包已内嵌经过校验的 `vmagent-prod`，最小 Standalone 配置保持 `storage_bin_dir` 为空即可。如果显式配置了开发或离线 `storage_bin_dir` 覆写目录，在设置 `ingest_url` 时该目录必须包含 `vmagent-prod`。未配置 `ingest_url` 时，指标 OTLP 上报与抓取管理均会关闭。外部信号存储必须为 Victoria 家族（VictoriaMetrics、VictoriaLogs、VictoriaTraces），Loki 与 Tempo 按设计不支持；协议层继续完整支持 Prometheus remote-write 1.0 摄入与 PromQL/MetricsQL 查询。

内置 Supervisor 不会启动、发信号或重启外部指标、日志与链路服务。若 lazy-observe 启动了可选的 `vmagent`，该子进程仍由 Supervisor 托管并自动重启。

由于外部存储不受 Supervisor 管理，查询延迟取决于外部实例自身的启动参数。内嵌存储启动 VictoriaMetrics 与 VictoriaTraces 时默认带 `-search.latencyOffset=0s`，新数据可立即查到。

VictoriaTraces 默认对 Jaeger 和 Tempo 搜索接口隐藏最近 `-search.latencyOffset`（默认 30 秒）内的 Span，v0.12 起 LogsQL 查询同样受此偏移影响。网关在发往 VictoriaTraces 的每一条 LogsQL 请求（用于 LLM 调用统计）上都会附带 `disable_latency_offset=true`。单节点 VictoriaTraces 与 v0.12 及以上的 `vtselect` 支持该参数，外部部署无需额外改参数即可查看实时 LLM 统计；v0.12 之前 LogsQL 本身不设偏移且会忽略未知查询参数（经上游源码核对，未用旧二进制实测）。

Jaeger API 没有单次请求开关。对接外部 VictoriaTraces 时，链路列表会漏掉 `-search.latencyOffset` 窗口内的新 Span，链路详情（含 Issue AI 分析调用）在 Trace ID 索引刷盘前也会返回未找到，刷新间隔由 `-insert.indexFlushInterval` 决定（单节点或 `vtinsert` 默认 20 秒）。若需在页面立即看到新链路，请在外部 VictoriaTraces 上调低这两个参数。内嵌 VictoriaTraces 默认使用 `-search.latencyOffset=0s` 与 `-insert.indexFlushInterval=1s`。

两种运行模式在网关内部共用同一套存储接口。Standalone 模式下各配置项承接的流量如下：

| 配置项 | 网关流量 |
| --- | --- |
| `storage.metrics.query_url` | VictoriaMetrics PromQL/MetricsQL 查询与元数据接口 |
| `storage.metrics.ingest_url` | OTLP 指标、Prometheus remote-write、Web Vitals 导入以及可选的 `vmagent` remote-write |
| `storage.logs.url`（或分拆的 `query_url` / `ingest_url`） | VictoriaLogs OTLP/JSON-line 写入与 LogsQL 读取 |
| `storage.traces.url`（或分拆的 `query_url` / `ingest_url`） | VictoriaTraces OTLP 写入与 Jaeger 兼容读取 |

`/api/v1/write` 接收 Prometheus remote-write 1.0（`prometheus.WriteRequest`），在网关侧重写 protobuf 标签以强制写入鉴权后的 `project_id`，因此不依赖 VictoriaMetrics 专有的 `extra_label` 查询参数。目标 VictoriaMetrics 接收端须暴露标准的 `/api/v1/write` 路径。`/v1/metrics` 依赖 VictoriaMetrics 的 `/opentelemetry/v1/metrics` 端点，Web Vitals 依赖 `/api/v1/import/prometheus` 端点。未配置 `ingest_url` 时，这些写入接口返回 `501`，不会回退到 `query_url`。独立配置的写入端点也会纳入健康与就绪探针。

VictoriaLogs 与 VictoriaTraces 请求沿用官方文档定义的单节点路径，网关会在读写两侧把客户端传入的 `AccountID`/`ProjectID` 请求头替换为鉴权后的项目租户标识。

Standalone 模式下，指标、日志与链路的保留周期由外部存储自行管理，`retention.metrics`、`retention.logs`、`retention.traces` 不会更改外部存储配置。`retention.logs` 仍是 Issue AI 历史的默认保留期。平台保留策略继续负责清理会话回放、Source Map、告警事件、性能剖析与已关闭 Issue。网关还会按 `error_inbox.receipt_retention`（默认继承 `retention.logs`）清理已完成的错误回执，请将其设为与外部 VictoriaLogs `-retentionPeriod` 相同的值，使错误去重窗口与原始错误事件的可查询时长一致。启动日志会以告警形式打印实际生效值。

## 查询 API、MCP 与 Grafana

所有读取请求一律按用户身份鉴权，不按项目身份鉴权。项目 API Token（`lo_...`）仅限遥测上报：任何读取路由收到项目 Token 都会返回 `403` 与 `code: ingest_only_token`，因为 SDK DSN 会直接暴露在公开浏览器页面中（详见[版本兼容矩阵](version-matrix.md)）。`/mcp` 与 `/api/system/info` 同样遵循该规则。Source Map 上传令牌（`los_...`）仅限上传 Source Map。

读取请求支持以下两种用户凭据之一：

- 浏览器会话 Cookie（`lss_...`）；
- 用户 API Token（`lou_...`），通过 `Authorization: Bearer ...` 传递，并配合 `X-LO-Project: <slug>` 指定目标项目。未传该请求头时项目作用域接口默认目标为 `default` 项目。

全局账号角色分为 `admin` 与 `user` 两档。所有项目（包括 `default` 与 `lazy-observe`）对普通 `user` 均采用显式授权，通过项目成员分配 `member` 或 `viewer`（未授权返回 `403 project_forbidden`，项目不存在返回 `404 project_not_found`）；`GET /api/system/info` 在任意已登录账号无项目权限时仍可读。

可在 **账户设置 → 个人 API Token**（右上角用户菜单，`/account`）中创建用户 API Token，明文仅展示一次；对应的 HTTP 接口为 `POST /api/auth/tokens`（需携带会话 Cookie 与 `X-CSRF-Token` 双重提交头）：

- 可选传入 `project_scope: "selected_projects"` 与 `project_ids`，将 Token 限制到当前可访问的项目子集。生效范围始终取用户当前可访问项目与 `project_ids` 的交集，所绑项目全部删除时严格降为 0 个项目（fail-closed）。
- 用户 API Token 继承签发用户的全局角色及目标项目中的有效角色。但 `selected_projects` 作用域的 `lou_` Token 即使由全局 `admin` 签发，在全局管理员端点（`/api/users*`、`/api/audit`、`/api/ai/settings`、`/api/ai/agent-tokens*`、`/api/ai/agents`、`POST /api/ai/test`、`POST /api/projects`、`/api/system/error-inbox` 与 `/metrics`）上也会被拒绝（返回 `403 project_forbidden`）。
- 通知渠道（`/api/channels*`）按项目隔离，允许项目内 `member` 与全局 `admin` 管理及测试。若需允许渠道或测试发送触达非公网地址，仍须由实例级 `security.outbound_allowlist` 显式放行，回环、内网、废弃 IPv4 兼容（`::/96`）、废弃站点本地（`fec0::/10`）、6to4（`2002::/16`）与 Teredo（`2001::/32`）地址默认拦截，链路本地与云元数据地址（含 Azure WireServer `168.63.129.16`、GCP IPv6 `fd20:ce::254` 以及 NAT64 `64:ff9b::/96` / `::/96` 中嵌入的对应 IPv4 地址）以及回环上的平台端口始终拦截。
- 受管 `vmagent` 抓取目标（`/api/scrape-targets*`，在 `scrape.mode` 为 `auto` 时的 `all-in-one`、配置了 `storage.metrics.ingest_url` 的 `standalone` 以及 `ha` 模式下启用）在保存时与建连时双重执行 `security.outbound_allowlist` 策略。尚未可解析的主机名（例如稍后创建的 Kubernetes Service）仍允许保存；实际抓取时，每条任务的 HTTP 与 HTTPS（`CONNECT`）请求都会经由进程内仅监听回环的转发代理（`127.0.0.1:<随机端口>`），使用每次启动随机生成的密码配合按任务生成的归属用户名鉴权（仅写入 `0600` 权限的 `<data_dir>/scrape/scrape.yml`，不进日志）。每条经代理的任务均开启 `disable_keepalive: true`，使每条连接或隧道只服务单次抓取（以每次 HTTPS 抓取一次 TLS 握手换取可控的连接生命周期与及时槽位释放）。代理单次解析 DNS、逐一校验所有解析出的 IP，并在覆盖解析与所有已解析地址的单次超时预算下直连已校验 IP 以防 DNS 重绑定。链路本地地址（`169.254.0.0/16`、`fe80::/10` 以及链路本地组播 `224.0.0.0/24`、`ff02::/16`）与云元数据地址（`169.254.169.254`、Azure WireServer `168.63.129.16`、`100.100.100.200`、`fd00:ec2::254`、GCP IPv6 `fd20:ce::254`、NAT64 `64:ff9b::/96` 或 `::/96` 中嵌入的对应 IPv4 地址以及元数据主机名）在所有出站功能中始终拦截；非公网网段（回环、内网、CGNAT、NAT64、废弃 IPv4 兼容 `::/96`、废弃站点本地 `fec0::/10`、6to4 `2002::/16`、Teredo `2001::/32`）除非显式加入白名单否则一律拦截。回环上的平台端口在**所有出站功能**（抓取目标、通知渠道与 AI 端点）中均始终拦截，即使已放行 `127.0.0.1` 或 `::1` 也不例外，涵盖网关监听端口、已启用的 OTLP/gRPC 端口、内部回环端口、内嵌 Victoria/`vmagent` 端口（含 `process.component_port_offset` 偏移）、抓取代理随机端口以及外部 VictoriaMetrics/VictoriaLogs/VictoriaTraces 存储 URL 的非标准端口（抓取目标保存校验还会跨主机拦截上述平台端口）。而 VictoriaMetrics/VictoriaLogs/VictoriaTraces 存储 URL 的精确 `host:port` 拦截（含标准 `80`/`443` 端口）**仅作用于抓取目标**（不影响共享同一 `80`/`443` 入口的通知渠道或 AI 端点）；外部 PostgreSQL、Redis/Valkey 与 S3 不在该清单内（若位于非公网网段仍默认受 SSRF 策略拦截，除非显式放行），且位于标准 `80`/`443` 端口的信号存储仅按配置主机名匹配，若经由白名单显式放行的其他别名或裸 IP 访问同一入口则不在此匹配范围内。代理强制执行并发上限：全局 `400`、单项目 `100`、单目标 `2`，超限时返回 `503 Service Unavailable`。进入代理处理器的每类拒绝（`unauthorized`、`policy`、`invalid_target`、`capacity_global`、`capacity_project`、`capacity_target`）均按原因分类独立限频记录告警日志并累加 `/metrics` 上的 `lazy_observe_scrape_egress_blocked_total{reason=...}`（在进入代理处理器前即被 HTTP 解析器以 `400` 拒绝的畸形请求既不记录日志也不计入指标）；被策略拦截或触发并发上限的目标在 `GET /api/scrape-targets/:id/health` 上显示为 `down`，并在执行抓取的节点上返回脱敏后的 `last_error`（后续出现任意非策略结果即清除；代理停止服务时返回代理不可用提示）。抓取目标 URL（含原始值及百分号解码后的路径、主机和查询参数键值）与自定义标签在保存时均拒绝 VictoriaMetrics 的 `%{...}` 环境变量占位符语法（返回 `400`），在配置渲染阶段也会跳过或丢弃含该语法的既有记录；同时受管 `vmagent` 子进程仅继承最小环境变量白名单（按需透传 `PATH`、`TZ`、`SSL_CERT_FILE`、`SSL_CERT_DIR`、`TMPDIR`、`GOMAXPROCS` 与 `GOMEMLIMIT`），不继承网关进程中的任何密钥或配置环境变量。由于受管 `vmagent` 不继承 `HTTP_PROXY`、`HTTPS_PROXY` 或 `NO_PROXY`，在 `standalone` 与 `ha` 部署中向外部 `storage.metrics.ingest_url` 执行 remote-write 需具备直连网络可达性，不能依赖宿主机代理环境变量。

### Prometheus 兼容查询

| 端点 | 用途 |
| --- | --- |
| `GET`/`POST /api/v1/query` | 即时 PromQL / MetricsQL 查询 |
| `GET`/`POST /api/v1/query_range` | 区间查询 |
| `GET`/`POST /api/v1/series` | 序列元数据 |
| `GET`/`POST /api/v1/labels` | 标签名列表 |
| `GET`/`POST /api/v1/label/<name>/values` | 标签值列表 |

网关会为每条查询自动注入当前鉴权项目的 `project_id` 过滤条件，并丢弃客户端传入的隔离参数，防止跨项目读取指标。写入留在上报侧：`/api/v1/write` 处理 Prometheus remote-write，继续使用项目 API Token（`lo_...`）。

```sh
curl -fsS -G http://localhost:3100/api/v1/query \
  -H 'Authorization: Bearer lou_...' \
  -H 'X-LO-Project: default' \
  --data-urlencode 'query=up'
```

LogsQL、链路、会话回放、Issue、告警与性能读取路由位于 `/api` 下（如 `/api/v1/logs/query`、`/api/traces/search`、`/api/v1/issues`），使用相同的凭据组合，不属于 Prometheus 数据源支持范围。

### Grafana

添加 Prometheus 数据源时，将 URL 指向网关根地址（如 `http://lazy-observe:3100`），不加路径前缀。Grafana 的 Prometheus 数据源没有单独的 Bearer Token 字段，请通过自定义 HTTP Header 传入两个请求头：

- `Authorization: Bearer lou_...`
- `X-LO-Project: <slug>`

使用文件预置（Provisioning）时，按 [Grafana Provisioning 文档](https://grafana.com/docs/grafana/latest/administration/provisioning/)的约定，把 Header 名称写在 `jsonData.httpHeaderNameN`，对应值写在 `secureJsonData.httpHeaderValueN`，避免 Token 以明文出现在配置文件中。每个数据源固定一个 `X-LO-Project`，因此一个数据源对应一个项目。Grafana 中会调用其他 Prometheus 端点（如 metadata、exemplars、rules）的功能在网关无对应路由，会返回 `404`；网关仅支持上表列出的五个标准 Prometheus 查询端点以及 `GET /api/v1/prettify-query`。

如需覆盖指标、日志与链路的 Grafana / Perses 完整预置示例（含 LogsQL 与 Jaeger 路径重写代理及内置诊断界面与外部看板的职责边界说明），请参见 [Grafana 与 Perses 对接指南](grafana-perses.md)、[`deploy/integrations/grafana/datasources.yaml`](https://github.com/eimsound/lazy-observe/blob/main/deploy/integrations/grafana/datasources.yaml) 以及 [`deploy/integrations/perses/datasources.yaml`](https://github.com/eimsound/lazy-observe/blob/main/deploy/integrations/perses/datasources.yaml)。

### MCP

`lazy-observe mcp` 为 MCP 客户端提供项目作用域的 stdio 代理。推荐通过环境变量 `LO_MCP_DSN` 或 `--dsn-file`（传入 `-` 可从标准输入读取）提供 DSN：

```sh
LO_MCP_DSN='http://localhost:3100/p/default@lou_...' lazy-observe mcp
# 或从文件 / 标准输入读取 DSN：
lazy-observe mcp --dsn-file /run/secrets/lazy-observe-mcp.dsn
```

避免在命令行直接使用 `--dsn`：它会在进程列表中暴露 `lou_...` Token，并向标准错误输出警告。

该 DSN 沿用 SDK 格式（`/p/<slug>@<token>[/]`，允许至多一个可选末尾 `/`），有两处差异：`<token>` 必须为用户 API Token（`lou_...`），CLI 在启动时即做检查，无需等到首次调用工具才报错；`<slug>` 会作为 `X-LO-Project` 请求头发出。启动校验只检查前缀，已吊销的 `lou_...` 仍能启动代理，并在后续调用工具时失败。`/mcp` 端点本身会以 `403 ingest_only_token` 拒绝 `lo_...`。暴露的 MCP 工具均为只读，包含有界的会话回放元数据，不暴露原始回放事件和 URL 查询参数。

## Kubernetes 与 Helm 部署

Helm Chart 位于 `deploy/helm/lazy-observe`。默认 `standalone-ha` 模式运行两个副本，要求外部 PostgreSQL、Redis、S3 兼容对象存储、VictoriaMetrics、VictoriaLogs 与 VictoriaTraces 可达。请将凭据存入 Kubernetes Secret，切勿写入 values 文件提交：

```sh
kubectl create namespace lazy-observe
kubectl -n lazy-observe create secret generic lazy-observe \
  --from-literal=postgres-url='postgres://lazy_observe:password@postgres:5432/lazy_observe?sslmode=require' \
  --from-literal=redis-password='redis-password' \
  --from-literal=s3-access-key='access-key' \
  --from-literal=s3-secret-key='secret-key'

helm upgrade --install lazy-observe deploy/helm/lazy-observe \
  --namespace lazy-observe \
  --set secret.existingSecret=lazy-observe \
  --set external.redis.addr=redis:6379 \
  --set external.s3.bucket=lazy-observe \
  --set external.s3.endpoint=https://s3.example.com \
  --set external.metrics.queryURL=http://victoria-metrics:8428 \
  --set external.metrics.ingestURL=http://victoria-metrics:8428 \
  --set external.logs.url=http://victoria-logs:9428 \
  --set external.traces.url=http://victoria-traces:10428
```

以上示例面向单节点 VictoriaMetrics（`external.metrics.cluster` 默认为 `false`）。若将 `queryURL` 和 `ingestURL` 分别指向集群版 `vmselect` 与 `vminsert`，须同时传入 `--set external.metrics.cluster=true --set external.metrics.tenantAccountID=0`（或直接基于下文集群配置起步）。

生产级三副本集群拓扑可直接基于仓库内置的集群配置起步，覆盖其中的示例地址与 Secret 引用即可：

```sh
helm upgrade --install lazy-observe deploy/helm/lazy-observe \
  --namespace lazy-observe \
  --set secret.existingSecret=lazy-observe \
  -f deploy/helm/lazy-observe/values-standalone-ha-cluster.yaml
```

该配置把指标查询发往 `vmselect`、写入发往 `vminsert`，共享同一个平台账号，由网关提供第二层 `project_id` 边界。其中的 VictoriaLogs 与 VictoriaTraces 地址须为能识别路径的 Service 或 `vmauth` 前端，负责将 `/insert/*` 和 `/select/*` 路由到对应分拆角色，同时透传 `AccountID`/`ProjectID`。分拆角色负责集群路由与分片；外部运维仍需自行配置前端冗余、存储副本（在引擎支持的前提下）与持久卷。

如需带内嵌存储的单 Pod 安装，可切换到 `allinone` 模式。Chart 会强制单副本、采用 `Recreate` 更新策略，并在 `/data` 挂载 PVC：

```sh
helm upgrade --install lazy-observe deploy/helm/lazy-observe \
  --namespace lazy-observe --create-namespace \
  --set mode=allinone \
  --set persistence.size=50Gi
```

### 在 Helm 中启用外置 Agent

默认 `standalone-ha` 下，网关 Pod 不运行内嵌 Agent，Chart 也不会自动创建外置 Agent。首次部署后，按上文创建 Token 并执行以下命令。

```sh
kubectl -n lazy-observe create secret generic issue-ai-agent \
  --from-file=token=/run/secrets/issue-ai
helm upgrade lazy-observe deploy/helm/lazy-observe --namespace lazy-observe \
  --reuse-values --set aiAgent.enabled=true \
  --set aiAgent.token.existingSecret=issue-ai-agent \
  --set aiAgent.platformURL=https://observe.example.com
```

Agent Deployment 复用网关镜像与 digest，只读挂载 `aiAgent.token.key`（默认 `token`）。用 `aiAgent.replicas` 和 `aiAgent.concurrency` 调整容量。若省略平台 URL，Chart 依次使用 `externalURL` 和集群内 HTTP Service。使用 HTTP Service 必须显式设置 `aiAgent.allowInsecureHTTP=true`，否则 Agent 拒绝启动。若模型服务位于内网，可用 `aiAgent.outboundAllowedHosts` 为指定主机或 `host:port` 添加出站例外。

### 按 digest 固定网关镜像

`image.digest` 接收镜像仓库 digest，格式为 `sha256:` 加 64 位小写十六进制字符。设置后，Chart 会渲染为 `<repository>:<tag>@<digest>`；若 `image.tag` 为空，则渲染为 `<repository>@<digest>`。实际拉取的镜像字节由 digest 而非 tag 决定；若 digest 格式非法，模板渲染直接失败，不会静默回退到可变 tag：

```sh
helm upgrade --install lazy-observe deploy/helm/lazy-observe \
  --namespace lazy-observe \
  --set secret.existingSecret=lazy-observe \
  --set image.tag=0.1.0 \
  --set image.digest=sha256:...
```

尽量避免手工复制 digest。每次服务端发版都会先通过 `docker/build-push-action`（`push: false`）按架构构建本地不可变 OCI 归档，再通过 `crane push --index` 合并并推送多架构索引到 `ghcr.io/eimsound/lazy-observe`，完成 Cosign 签名以及 SLSA provenance 与 SPDX SBOM 证明后，按刚推送的多架构索引 digest 生成 `helm-values-lazy-observe-<version>.yaml` 并附到同一 GitHub Release 下：

```sh
gh release download v0.1.0 --pattern 'helm-values-lazy-observe-*.yaml'
helm upgrade --install lazy-observe deploy/helm/lazy-observe \
  --namespace lazy-observe \
  -f deploy/helm/lazy-observe/values-standalone-ha-cluster.yaml \
  -f helm-values-lazy-observe-0.1.0.yaml
```

YAML 中的 `image.tag` 务必加引号（`tag: "0.1"`）。不加引号时，YAML 解析器会把 `0.10` 当作浮点数并抹去末尾的零变成 `0.1`；尽管 Chart 会把数字型 tag 转回字符串避免渲染报错，但版本号已与预期不符。

本 Chart 不打包发布为 `.tgz` 或 OCI 制品，而是直接从仓库 `deploy/helm/lazy-observe` 目录使用。因此发布流程不会把 digest 回写进仓库的 `values.yaml`：签入仓库的 digest 永远落后一个版本，且回填还需要发布流水线向 `main` 提交代码。

`standalone-ha` 模式必须具备平台加密密钥 Secret，可以是 `encryptionKey.existingSecret`，或使用默认 `encryptionKey.autoGenerate=true` 由 Chart 自动生成。由于密钥寿命必须长于 Pod，缺少密钥时 Chart 在任意副本数下都会拒绝渲染 `standalone-ha`；带 PVC 的 `allinone` 模式则把密钥留在 `data_dir` 内。详见上文“平台加密密钥”一节。

`/livez` 仅报告进程存活，不探测外部依赖。`/readyz` 启动初期返回 `503`，仅在初始化、数据库迁移与依赖探针全部通过后转为 `200`，一旦进入关停流程即刻回落为 `503`。`/healthz` 返回便于人工排查的组件聚合报告。`pre-stop` 生命周期钩子通过调用二进制内置的 pre-stop 辅助命令适配 distroless 镜像：先向 PID 1 发信号，再留出短暂的端点摘流窗口。默认 45 秒的 `terminationGracePeriodSeconds` 足以覆盖 20 秒网关排空、15 秒子进程关停超时以及钩子等待窗口。

可选 HPA（`hpa.enabled=true`）仅在 `standalone-ha` 下渲染并基于 CPU 利用率扩缩容，Chart 已默认配置 CPU requests 以确保指标可用。PDB 默认开启且 `minAvailable: 1`。请协同设置 HPA 最小副本数与 PDB，避免主动驱逐同时下线所有就绪副本。Ingress 默认关闭，可通过 `ingress.*` 开启。

lazy-observe 网关内置单主（single-owner）告警引擎。每个应用副本都运行评估候选者，通过一致性哈希分配与 PostgreSQL 租约/纪元栅栏，保证同一条规则的状态提交和 Outbox 通知始终只由唯一主副本执行。调整网关副本数只会转移规则归属，不会产生并发重复告警。该机制要求所有副本共享同一可写 PostgreSQL。

应用变更前，先校验两种模式的模板：

```sh
mise run helm-lint
mise run helm-template-test
```

PR CI 的 `go` 任务会在改动涉及服务端、Chart 或脚本时自动执行这两项 Helm 校验（`.github/workflows/ci.yml` 通过 `scripts/ci-changes.sh` 计算改动范围）。

多副本高可用门禁在独立的 `e2e-ha` 任务中执行，由同一分类脚本的 `ha` 标记触发：

- **触发路径**：覆盖服务端代码（`cmd/**`、`internal/**`、`go.mod`、`go.sum`、`sdk/go/**`）、HA 门禁脚本及其编译辅助程序、`scripts/download-storage-bins.sh`、`bench/performance-gates.json`、Ent 生成链路（`entc.*`、`tools/entgen/**`、`scripts/generate-ent.sh`），以及全量触发路径（`.github/**`、`mise.toml`、`scripts/ci-*`、`Dockerfile*`）。仅修改 `deploy/**` 下的 Chart 文件不会触发 `ha` 标记；如果 Chart 改动涉及多副本行为，请在本地执行 `mise run e2e-ha`。
- **真实组件覆盖**：全部针对真实组件运行，包括带副本的 VictoriaMetrics 集群（并演练单个 `vmstorage` 宕机）、分拆角色的 VictoriaLogs/VictoriaTraces 与双向租户隔离、基于 Apache-2.0 SeaweedFS 的 S3 跨副本会话回放读写、共享 PostgreSQL 告警状态与通知 Outbox、Redis 会话与限流、带栅栏的告警主权切换、就绪探针以及优雅摘流。
- **运行前提**：需要 Docker；缺少 Docker 前置条件会返回 `77`（`SKIP`），CI 视其为失败，不会算作通过。

Chart 核心配置入口包括：`mode`、`replicaCount`、`image.{repository,tag,digest,pullPolicy}`、`meta.*`、`externalURL`、`errorInbox.*`、`external.{postgres,redis,s3,metrics,logs,traces}`、`secret.*`、`security.*`、`resources`、`hpa.*`、`podDisruptionBudget.*`、`persistence.*`、`ingress.*`、`process.*`、`podAntiAffinity`、`topologySpreadConstraints`、`encryptionKey.*`（对应 `security.secret_key_file`）和 `adminPassword.*`（对应 `security.admin_password_file`）。

## PostgreSQL 元数据

在 YAML 或环境变量 `LO_META_DB_URL` 中配置 PostgreSQL 连接串：

```yaml
meta:
  db_url: "postgres://lazy_observe:password@postgres:5432/lazy_observe?sslmode=require"
  migration_lock_timeout: 60s
```

面对空库时，服务端会通过内置的单一 PostgreSQL 基线建表。请为 lazy-observe 分配独立数据库与账号。部署多个应用副本时，还必须配合 Redis 提供共享会话、跨副本认证缓存失效与限流。Redis 故障期间，各副本对正常断连立即感知、对静默 TCP 黑洞在约 5–6 秒内感知（1 秒健康检查周期叠加 Redis 客户端默认 3 秒 `ReadTimeout` / 5 秒 `DialTimeout`），随后清空本地用户认证缓存并绕过缓存：`lou_` 用户 API 令牌与项目访问校验会直查 PostgreSQL，而基于会话认证的请求会返回 HTTP `503`（HA 模式下会话保存在 Redis 中）。若仅写入副本与 Redis 失联而其他副本仍连接正常，15 秒本地缓存 TTL 仅约束存储在 PostgreSQL 中的变更（API 令牌吊销、角色与成员调整、用户或项目删除）在失效通知无法送达时的过期上界；凡必须写 Redis 的操作（登出、单条会话吊销以及修改密码中的会话吊销步骤）会在长时间阻塞后（默认客户端配置下可能超过一分钟）返回 HTTP `503` 失败，会话在其他副本上会持续有效直到自然过期或重试成功——运维人员必须重试，切勿假设 15 秒后会话就会失效。遥测摄取限流（`ingest_rate_limit` 与内置端点反滥用配额）始终在各副本进程内执行、不访问 Redis，单个项目的有效上限随副本数增长；如需严格的全局摄取配额，请在反向代理、Ingress 或负载均衡器上实施。Issue 批次在缓冲期间保留在各进程内存，落库时在 PostgreSQL 中原子合并。

启动路径通过 PostgreSQL 咨询锁、有界等待、加锁后重读与带校验和的基线标记来协调建表。出现锁超时、连接中断、解锁失败、校验和漂移或建表失败时，实例会在就绪前中止启动。这套机制确保多副本首次并发启动安全，但不承担跨版本数据库升级。

迁移协调完成后，第二把 PostgreSQL 咨询锁会串行化首次启动的 `admin`、`default` 项目与自监控初始化。多副本因此可以同时连接空库启动，不会在种子数据或凭据上发生竞态。

首个受支持版本发布前，SQLite 与 PostgreSQL 各只维护一份可变的 `001_baseline.sql`。遇到不兼容 Schema 变更后需重建开发库；较早预览版生成的数据库不属于受支持的升级来源，操作细节详见[运维手册](operations.md)。

## S3 兼容对象存储

```yaml
blob:
  backend: s3
  s3:
    bucket: "lazy-observe"
    region: "us-east-1"
    endpoint: "https://s3.example.com"
    access_key: "..."
    secret_key: "..."
```

静态密钥留空时，服务端走 AWS SDK 默认凭据链。配置自定义 `endpoint` 后自动启用 path-style 请求。配置校验只检查 `bucket` 非空以及静态 `access_key`/`secret_key` 成对填写；存储桶连通性在实际读写时验证。

## 数据保留策略

保留时长按信号全局生效，不按项目区分。单机嵌入式（All-in-One）模式下，三项 Victoria 保留时长会作为启动参数传给对应子进程。平台内置的 1 小时清理任务会删除过期的平台元数据与 Blob。开启 `retention.issues_closed` 时，已关闭 Issue 的保留期固定为 90 天。已完成的错误回执用于对至少一次重投做去重，按 `error_inbox.receipt_retention` 清理；未设置时继承 `retention.logs`，All-in-One 行为保持不变。

调短保留时长会让更早的数据进入引擎或清理器删除范围；若历史数据仍有用，请先备份。

## 预览期版本替换与备份

> 单机嵌入式（All-in-One）与 HA 模式的冷/热备份、`lazy-observe doctor --ha` 恢复自检、升级回滚、密钥轮换（`admin reset-key-fingerprint`）与密码应急重置（`admin reset-password`）完整步骤见[运维手册](operations.md)。

`v0.x` 属于公开预览版本。升级可能需要重建元数据数据库，协议与 SDK 在版本之间也可能出现不兼容调整。在首个受支持版本发布前，数据库基线保持可变；首个受支持版本不是 `v0.1.0`，目前也没有排期。

默认单机嵌入式（All-in-One）部署的替换步骤：

1. 优雅停止服务，等待全部受管子进程退出。
2. 完整拷贝配置好的 `data_dir` 作为一致性备份。
3. 替换单一 `lazy-observe` 可执行文件，该文件已打包 Web UI、存储清单和四套固定版本的平台存储可执行文件。
4. 若新版本变更了数据库基线，重建开发用 `data_dir`；否则直接启动网关。启动时会自动校验并原子更新 `data_dir/bin` 下解压的二进制，同时核对元数据基线。
5. 检查 `/readyz` 与 `/healthz`，登录控制台并验证信号查询正常后，再清理备份。

显式使用开发覆写项 `storage_bin_dir` 的部署，须把目录内四套可执行文件作为配套组合与网关一并更新。

切勿把运行中的 SQLite 和存储目录直接拷贝当作一致性备份。预览期版本间不支持元数据原地升级或降级。旧数据目录只能与创建它的精确二进制版本成对保留。

外部状态需分别备份：外部元数据走 PostgreSQL 原生备份，外部 Blob 依赖 S3 版本控制或快照，外部信号存储按各自支持的备份方案处理。在这些架构下，仅备份 `data_dir` 是不够的。

PostgreSQL 遇到基线变更后需启用全新的开发库。原有数据库备份可用于排查，但不保证能被新版本直接升级。首个受支持版本在开放用户升级前，必须先引入并文档化追加式迁移契约。

Helm Chart 内置的 `startupProbe` 上限为 150 秒（`periodSeconds: 5`、`failureThreshold: 30`）。请确保 `meta.migrationLockTimeout` 与预期建表耗时之和明显低于 150 秒；若初始化需要更长时间，请定制 Chart 模板。等待与初始化期间的实例保持未就绪状态，启动探针可防止存活探针在初始化完成前误杀容器。

## 维护者发布流程

发布与性能门禁入口：

| Mise 任务 | 门禁内容 |
| --- | --- |
| `mise run perf-release` | 构建并校验四套内嵌平台二进制的体积，随后执行原生零配置启动冒烟测试 |
| `mise run perf-ha` | 基于校验接收端验证中等语料查询 P95 与受控容量下的单副本弱扩展预算，并附带真实存储镜像回读校验 |
| `mise run performance-gates` | 按顺序执行全部必跑性能门禁 |

`mise run snapshot` 执行 `goreleaser release --snapshot --clean`（其 `before.hooks` 会先运行 `mise run dist-cross` 与 `mise run gate-release-artifacts`），在本地生成不发布的归档。`mise run release` 在调用 GoReleaser 前还会依次执行 `scripts/check-release-prerequisites.sh`、`mise run ent-generate-check`、`mise run license-check` 以及数据库基线迁移校验，且仅当 `HEAD` 存在精确 `v*` 标签时才会继续。内嵌制品与零配置冒烟检查在两条打包路径中都是硬前置条件。

推送 `v*` 标签会触发 `.github/workflows/release.yml`，在 GitHub Releases 发布 Linux `amd64`/`arm64` 归档与校验和，并通过 `crane push --index` 将多架构容器镜像推至 `ghcr.io/eimsound/lazy-observe`，同时完成 Cosign 签名与 SLSA provenance、SPDX SBOM 证明。镜像推送完成后，工作流会用 `scripts/render-helm-release-values.sh` 按已推送的多架构索引 digest 生成 `helm-values-lazy-observe-<version>.yaml` 并附到同一 Release 下，让 Helm 部署无需手工拷贝 digest。在构建归档之前，工作流要求双架构容器冒烟与容器镜像 Trivy 漏洞扫描、`storage-bin-scan`（对上游内嵌 Victoria 二进制的 CVE 仅输出警告，仅在扫描器或完整性校验失败时阻断）以及全套性能门禁（`bench`、`perf-release`、`perf-ha`、`perf-results-check`）全部通过。维护者也可手动触发该工作流（`workflow_dispatch`），在重跑门禁后构建并上传 `release-snapshot` 归档而不发布。PR CI 不跑性能门禁（共享 Runner 抖动大），性能门禁只在手动触发 `bench.yml`、其每周定时运行与正式发版前执行。

PR CI 采用增量执行：`changes` 任务按 diff 分类，只跑受影响的任务。`ci-ok` 汇总所有任务（跳过计为通过），是 `main` 分支规则集里唯一的必过检查。在 Markdown 文件中，`docs/**` 会触发 Zensical `docs` 任务，`DESIGN.md` 会触发 `design-lint`，`web/THIRD_PARTY_LICENSES.md` 会触发 `web`；其他 Markdown 文件与仓库元数据改动不触发业务任务。服务端改动会加跑 `e2e-ha`，`internal/**` 或 `cmd/**` 改动会触发单副本 `e2e` 与 `e2e-restart`。分类器的全量回退规则由 `mise run ci-changes-test` 验证。

全部工作流运行在 GitHub 托管 Runner（`ubuntu-24.04` 与原生 `ubuntu-24.04-arm`）上。仓库刻意不注册自托管 Runner，防止 Fork PR 在维护者硬件上执行代码。发布流程使用工作流内置的 `GITHUB_TOKEN`（权限含 `contents: write`、`packages: write`、`id-token: write`、`attestations: write` 与 `artifact-metadata: write`），不需要个人访问令牌。四端 SDK 在同一仓库内以带前缀的标签发版：`sdk/go/vX.Y.Z`（Go 嵌套模块约定）、`sdk-node-vX.Y.Z`、`sdk-browser-vX.Y.Z` 和 `sdk-python-vX.Y.Z`。

## 网络与安全说明

- 默认只对外暴露 HTTP 网关端口（`:3100`，同时提供内嵌 Web UI）。可选的原生 OTLP/gRPC 端口（`:4317`）默认关闭（`otlp_grpc.enabled: false`）。严禁对外暴露内嵌子进程的本机回环端口（`18428`、`19428`、`20428`、`22428`）。
- 配置成对的 `security.tls_cert` 与 `security.tls_key`（或 `--tls-cert` 与 `--tls-key`）可开启原生 TLS 1.2+ 终止。在 Kubernetes 环境中，建议在可信反向代理处终止 TLS，并启用 `security.session_secure_cookie: true`（对应 Helm 值 `security.sessionSecureCookie`）。如需按 `X-Forwarded-For` 计算客户端限流 IP，可通过网关 YAML 或环境变量 `LO_SECURITY_TRUSTED_PROXIES` 配置 `security.trusted_proxies`（对应 Helm 值 `security.trustedProxies`）。
- 将所有凭据视作机密：项目上报令牌（`lo_...`）、Source Map 上传令牌（`los_...`）、用户 API 令牌（`lou_...`）与会话 Cookie（`lss_...`）。含项目 Token 的 DSN 属于敏感配置，不得打印到日志或提交到仓库。
- 互不信任的安全租户应部署各自独立的 lazy-observe 实例。
- 多副本 Kubernetes 部署请使用 `standalone-ha` 并接入共享的 PostgreSQL、Redis、S3 与外部信号存储。
