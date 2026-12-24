# Decision Principles

从历次设计与 `$grill-with-docs` 访谈中提炼的 lazy-observe 项目级决策启发式。

## Active Principles

### P01: 核心正确性与高频热路径不依赖共享缓存
- **Status**: validated (evidence: 3)
- **Domain**: architecture, reliability, performance
- **When**: 设计写入限流、状态协调、告警评估或异步投递队列的存储与失效策略时
- **Rule**: 将关系型元数据数据库作为权威状态与耐久工作唯一底座，共享缓存只作可选加速、会话或低频非热路径限流；高频摄取与状态收敛必须在无缓存或缓存抖动时维持本地可降级正确性。
- **Trade-off**: 接受单副本本地限流按实例线性放大及数据库行锁/轮询开销，换取热路径零同步网络抖动与零额外单点故障模式。
- **Unless**: 仅当需要跨多应用副本的全局强共享状态（如多副本共享登录防爆破计数）且可容忍显式不可用错误时，才要求外部协调组件。
- **Evidence**:
  - `2026-11-30`: [ADR 0001](adr/0001-nightingale-style-alert-engine.md) — 告警规则状态、租约与发件箱全部持久化在元数据数据库，不因缓存丢失失效
  - `2026-11-30`: [ADR 0005](adr/0005-centralize-current-user-access-behavior.md) — 会话与限流端口独立抽象，单机零外部缓存可用，多副本再显式注入共享适配器
  - `2026-11-30`: [ADR 0017](adr/0017-per-replica-local-ingest-rate-limiting.md) — 全量遥测摄取限流迁回单副本进程内执行，剥离热路径共享缓存 `503` 风险

### P02: 优先固定单一选型与复用外部生态，避免重造或维护多套适配器
- **Status**: validated (evidence: 3)
- **Domain**: product, architecture, scope
- **When**: 评估是否支持多套异构存储后端、自建复杂编辑器或引入通用防膨胀框架代码时
- **Rule**: 只支持单一既定后端家族与协议兼容层，不维护多后端语义翻译适配器；产品内仅提供观点明确、开箱即用的固定诊断工作流，重编排与通用周边生态交给专业外部工具或由源头保持简洁。
- **Trade-off**: 拒绝习惯异构后端或重度自定义大盘的用户群，换取极低单人维护成本与零语义折损。
- **Unless**: 协议输入层（如标准遥测采集与行业兼容查询语法）为了低门槛接入必须保持开放兼容。
- **Evidence**:
  - `2026-11-30`: [ADR 0012](adr/0012-signal-storage-is-victoria-only.md) — 固定单一信号存储家族并拍板移除另一查询方言双轨适配代码
  - `2026-11-30`: [ADR 0015](adr/0015-no-built-in-dashboards.md) — 不自建可编辑仪表盘与中间件模板，外部看板交 Grafana / Perses
  - `2026-11-30`: [ADR 0014](adr/0014-renovate-and-embedded-victoria-cve-policy.md) & 历史拍板 — 依赖升级交给托管平台而非自研脚本；IM 告警通知由源头精简，不额外建长度裁剪器

### P03: 发布前预览期不背兼容债，废弃路径直接删除
- **Status**: validated (evidence: 3)
- **Domain**: compatibility, database, api
- **When**: 在首个受支持正式版本冻结前重构元数据 schema、角色模型、协议接口或配置项时
- **Rule**: 直接更新单一可变数据库基线、接口契约与实现代码，删除废弃字段、枚举、过渡适配器与非官方双轨分支，不为早期开发提交或未冻结基线保留兼容回退路径。
- **Trade-off**: 开发或测试环境在遇到不兼容变更时需重建数据库，换取基线干净直白与架构零历史包袱。
- **Unless**: 一旦正式宣布首个受支持版本并冻结迁移基线，必须切换为只追加前向迁移并遵守跨版本兼容窗口（[ADR 0002](adr/0002-pre-release-single-database-baseline.md)）。
- **Evidence**:
  - `2026-11-30`: [ADR 0002](adr/0002-pre-release-single-database-baseline.md) — 合并旧迁移方案为单一可变基线，明确冻结前不保留别名与回填
  - `2026-11-30`: [ADR 0009](adr/0009-three-token-capability-separation.md) — 剥夺项目 Token 读权限直接返回 403，不设旧行为兼容开关
  - `2026-11-30`: [ADR 0012](adr/0012-signal-storage-is-victoria-only.md) & [ADR 0018](adr/0018-project-scoped-access-control.md) — 拍板预发布期删除冗余查询适配路径，并将全局角色直接收口为 `admin` / `user`

### P04: 凭据按最小能力物理隔离，公开凭据与保密凭据永不混用
- **Status**: validated (evidence: 3)
- **Domain**: security, auth, api
- **When**: 设计会进入公开端、CI 流水线、外部脚本或自观测链路的认证凭据与作用域字段时
- **Rule**: 不同能力与信任边界的凭据拆分为独立物理表、独立前缀及独立认证器，越权访问明确返回 403 拒绝码；凡支持范围受限的凭据必须有显式范围枚举字段并严格 fail-closed，禁止用「关联表为空」暗指全权限。
- **Trade-off**: 承担多一张凭据表、额外前缀校验与弹窗切换成本，杜绝前端公开密钥或删资源引起的隐式提权。
- **Unless**: 不适用（公开可观测凭据与保密操作凭据的物理隔离属于不可退让的安全红线）。
- **Evidence**:
  - `2026-11-30`: [ADR 0009](adr/0009-three-token-capability-separation.md) — 物理分表隔离写入（仅摄取）、上传（仅传映射表）与用户查询 Token 并各自返回专属 403 错误码
  - `2026-11-30`: [ADR 0016](adr/0016-web-self-monitoring.md) — Web 控制台自观测 Token 仅在认证会话后动态下发，绝不内联进公开首页 HTML
  - `2026-11-30`: [ADR 0018](adr/0018-project-scoped-access-control.md) — 用户 API Token 显式增加范围模式列，选定项目被删空后严格降为 0 个可读项目

### P05: 项目访问默认显式授权，项目内部按角色自助闭环
- **Status**: validated (evidence: 3)
- **Domain**: security, auth, product
- **When**: 界定实例级管理与项目级资源（可见性、成员角色、通知渠道、前端隐私遮罩）之间的权限归属时
- **Rule**: 系统管理员只在实例级管人与管项目分配，普通账号不设默认全员可见也不设冗余全局读写档位，所有项目访问与项目内角色均由显式成员表赋予；一旦进入项目，项目资源管理向项目内有写权限的成员开放自助闭环，同时对敏感管理员界面维持前端录屏隔离保护。
- **Trade-off**: 新建项目需显式添加非管理员成员，且对开放了项目内出站渠道配置的成员须辅以严格地址校验与审计；换取清晰的双层权限心智模型与团队自助效率。
- **Unless**: 系统全局配置（如用户账号、全局 AI 配置、实例审计与诊断）只属于实例管理员，不随项目权限下放。
- **Evidence**:
  - `2026-11-30`: [ADR 0018](adr/0018-project-scoped-access-control.md) — 取消全员可见并简化全局角色为 `admin` / `user`，所有项目必须显式维护成员与每项目角色
  - `2026-11-30`: [ADR 0018](adr/0018-project-scoped-access-control.md) — 通知渠道项目化并留在项目告警组，允许项目内 `member` 自助增删改与测试
  - `2026-11-30`: [ADR 0016](adr/0016-web-self-monitoring.md) & [ADR 0018](adr/0018-project-scoped-access-control.md) — 因可把普通用户拉入自观测白名单，长期保留非 `viewer` 后台路由的前端回放遮罩

### P06: 用行为级深模块接缝隔离底层实现，拒绝浅层逐表仓储
- **Status**: validated (evidence: 3)
- **Domain**: architecture, code-structure, testing
- **When**: 划分持久化层、认证边界或复杂前端交互状态机与上层调用方的模块接口时
- **Rule**: 通过少量高内聚、面向业务行为的接缝暴露纯粹值对象与意图命令，将 ORM 实体、数据库方言差异、框架运行时与传输细节关在实现内部；测试优先穿透该行为接缝与真实轻量存储运行，不仅为打桩测试拆出只包一层增删改查的浅仓储接口。
- **Trade-off**: 调用方无法跨模块随手拼查询或直改内部表结构，且需守护静态包边界测试；换取高局部性与极易重构的内部实现。
- **Unless**: 当存在两个以上生产级真实实现（例如单机持久化会话与多副本共享会话适配器）时，才在模块内部定义显式端口接口。
- **Evidence**:
  - `2026-11-30`: [ADR 0003](adr/0003-keep-ent-behind-metadata-persistence-seam.md) — 将生成 ORM 类型隔离在元数据接缝之后并设边界单测守护，拒绝逐表仓储
  - `2026-11-30`: [ADR 0005](adr/0005-centralize-current-user-access-behavior.md) — 建立账户模块接缝并通过真 SQLite + 共享会话适配器共同验证
  - `2026-11-30`: [ADR 0007](adr/0007-headless-logs-exploration-workspace.md) — 抽取无框架依赖的日志探索状态机，实现跨异步竞态的快速无浏览器回归验证

### P07: 共享协调、租约与状态时间一律以数据库权威时钟和隔离纪元为准
- **Status**: validated (evidence: 3)
- **Domain**: architecture, distributed, persistence
- **When**: 实现多副本可竞争的所有权租约、状态跃迁重放、超时保护或依赖客户端上报时间戳的逻辑时
- **Rule**: 所有跨副本互斥、状态推进与超时判断均绑定数据库服务端时钟（毫秒级一致性）与单调递增隔离纪元（fencing epoch），并在状态变更同一事务持久化待处理跃迁日志或发件箱；客户端时间戳仅在服务端时间窗校验与截断后才可用于展示趋势。
- **Trade-off**: 增加租约表、纪元校验（禁止静默吞错）及数据库方言时钟封装复杂度，彻底消除进程时钟漂移与脑裂双发。
- **Unless**: 纯进程内不跨副本共享的状态窗口（如单副本局部时间窗限流器）可直接使用本机单调时钟。
- **Evidence**:
  - `2026-11-30`: [ADR 0001](adr/0001-nightingale-style-alert-engine.md) — 规则所有权使用隔离纪元约束写入，并以跃迁日志 + 因果发件箱保证通知有序与防崩溃丢失
  - `2026-11-30`: [ADR 0010](adr/0010-sqlite-alert-lease-millisecond-clock.md) — 多个租约与上传保护表强制统一走数据库毫秒时钟入口（含静态检查守卫）
  - `2026-11-30`: [ADR 0008](adr/0008-run-issue-ai-as-durable-jobs.md) — 持久分析任务接管推进单调纪元，拒绝过期响应回写

### P08: 不输出存在已知系统性失真的遥测精度，宁可显式收窄支持面
- **Status**: validated (evidence: 2)
- **Domain**: product, sdk, observability
- **When**: 运行时限制（如解释器锁、采样盲区）或信号语义差异会导致聚合指标看起来可用但实则指鹿为马时
- **Rule**: 直接通过特性探测停用或缩窄到可证明准确的运行环境并记录结构化原因，明确文档边界；计算核心性能聚合指标选用有界、稳定、全量的信号源，而把经过采样的证据用作下钻调查。
- **Trade-off**: 放弃表面上「全版本可用」的覆盖面与单一信号万金油叙事，保证呈现在用户面板中的火焰图与性能分位真实可信。
- **Unless**: 用户显式选择并独立承担的实验性能力或外部辅助工具，只要在文档与状态中诚实标注局限即可保留入口。
- **Evidence**:
  - `2026-11-30`: [ADR 0004](adr/0004-metrics-backed-application-performance.md) — 后端端点性能聚合坚持使用指标直方图而非易采样失真的链路
  - `2026-11-30`: [ADR 0013](adr/0013-python-profiling-on-cpython-315-sampling.md) — 拒绝在有全局锁盲区或墙钟误权重下生成误导性 CPU 火焰图，只支持无锁自由线程运行时的特性探测采样

### P09: 异步接管先有界落盘再返回成功，可选下游绝不阻塞核心链路
- **Status**: validated (evidence: 2)
- **Domain**: architecture, reliability, ai
- **When**: 处理跨存储写入的不可原子异步工作、重负载分析或附加智能增强功能时
- **Rule**: 面向外部返回成功响应前必须先将不可变上下文与工作项在容量上限内耐久接管（队列满则显式拒收而不丢弃已有任务），并配置有界重试上限与终态可观测；附加智能能力必须独立建模且严格受限于只读边界与成本预算，即使完全禁用或暂时剥离也不影响主平台闭环。
- **Trade-off**: 引入额外收件箱表、容量拒绝与后台重放工程量，换取崩溃可恢复性与核心可观测主干的高可用。
- **Unless**: 原本可在单个权威写入即完成的同步端点，不得为了异步化而绕过存储确认直接返 2xx。
- **Evidence**:
  - `2026-11-30`: [ADR 0006](adr/0006-bound-accepted-asynchronous-telemetry-work.md) — 持久有界收件箱接管并锁定制品快照后再返回 2xx，区分保留期与去重窗口
  - `2026-11-30`: [ADR 0008](adr/0008-run-issue-ai-as-durable-jobs.md) — 持久分析任务不与错误收件箱混用预算且暂缓期间发版前独立剥离，绝不挡住主干发布

### P10: 严守零 CGO 单二进制与 MIT 许可证洁净，单仓耦合而不拖重接入端
- **Status**: validated (evidence: 3)
- **Domain**: build, supply-chain, sdk
- **When**: 选型第三方依赖、组织仓库结构与构建分发方式、或修改客户端接入协议与分发形态时
- **Rule**: 核心服务端坚持零 CGO 与禁用 AGPL/GPL 运行时依赖；客户端 SDK 与服务端同一仓库协同改协议并共用 CI 闭环，但保持各自独立依赖边界、显式轻量插桩、开箱即用标准传输与尽量少的内外网依赖，不引入强制代码生成运行时魔法。
- **Trade-off**: 禁止使用强绑定 C 库的包或单仓硬依赖共享，并放弃某些语言级黑科技钩子；换取极简私有化部署与零法律/跨架构构建阻碍。
- **Unless**: 仅有少量明确限定的本地开发 CLI 或构建期工具可纳入例外清单，且严禁链接进运行时产物。
- **Evidence**:
  - `2026-11-30`: [ADR 0002](adr/0002-pre-release-single-database-baseline.md) & [AGENTS.md](../../AGENTS.md) — 明确禁用 AGPL 迁移实现与运行期 CGO 依赖，严守依赖许可证门禁
  - `2026-11-30`: [ADR 0011](adr/0011-monorepo-sdks-and-github-hosting.md) — 四端 SDK 并入单仓通过独立嵌套模块配合同 PR 联测联改协议矩阵
  - `2026-11-30`: 历史拍板 — 浏览器 SDK 保持标准 JSON（+gzip）不引入重型二进制序列化运行时，防止增大包体与兼容成本

### P11: 供应链门禁默认 fail-closed，但只对可控产物阻断发版
- **Status**: validated (evidence: 2)
- **Domain**: supply-chain, security, ci
- **When**: 制定依赖自动更新冷却规则、制品校验策略与发版前漏洞扫描阻断标准时
- **Rule**: 所有依赖升级与远端下载必须具备冷却窗口与完整性摘要校验，对元信息抓取失败采取默认拒放（fail-closed）策略；对自身构建的产物命中可修复高危漏洞即阻塞，而对只原封打包、自身无法修补的上游官方预编译二进制只告警与核对工具运行健康状态，不伪装成可控门禁卡死发版。
- **Trade-off**: 依赖上游周期或需在发布前人工复核一次等待清单，同时承担上游底层标准库遗留 CVE 警告噪音；换取不被恶意抢发投毒、也不因无法自修的上游缺陷死锁发版流水线。
- **Unless**: 当扫描工具本身报错、未识别出预期全部目标组件或报告结果冲突时，即使警告模式也必须视为门禁失败。
- **Evidence**:
  - `2026-11-30`: [ADR 0014](adr/0014-renovate-and-embedded-victoria-cve-policy.md) — 全仓统一 7 天最小发布年龄；容器镜像分页取时间戳失败自动回退 pending 而绝不提前放行
  - `2026-11-30`: [ADR 0014](adr/0014-renovate-and-embedded-victoria-cve-policy.md) — 严禁自行重编上游二进制，嵌入组件 CVE 仅告警而自建容器镜像可修高危即阻断发版

### P12: 用户侧文档与内部研发决策档案严格分治
- **Status**: validated (evidence: 2)
- **Domain**: docs, governance
- **When**: 编写或修订面向外部用户与接入方的 README、部署运维指南、安全政策及 SDK 说明文档时
- **Rule**: 外部用户文档只以产品与运维事实语言描述能力、契约与边界并在用户文档目录内互链，禁止引用内部 Agent 工作流目录（`.agents/`）或内部 ADR 编号；`.agents/` 与源码注释中的 ADR 编号对内部演进保持真实、精确且同步。
- **Trade-off**: 需要在用户文档中完整自洽地重写少量架构约束说明（并在重构 ADR 时独立同步代码注释），换取用户文档永不因内部知识库重组而产生断链或认知噪音。
- **Unless**: 面向仓库贡献者与编码 Agent 的协作指南文件允许指向 `.agents/` 以索引研发规范与决策。
- **Evidence**:
  - `2026-11-30`: Round 1 拍板 — 明确用户文档不得引用 `.agents/` 内部目录或 ADR 编号
  - `2026-11-30`: Round 2 核查 — 清理 17 篇用户侧文档与集成示例的内部引用，同步固化至 [AGENTS.md](../../AGENTS.md)

### P13: 暂缓实施不等于决策废弃，仅在明确推翻或替代时改写状态
- **Status**: hypothesis (evidence: 1)
- **Domain**: governance, docs, planning
- **When**: 因发版优先级、人力节奏或前置依赖尚未就绪，需要暂时搁置或从主分支剥离已拍板方案的现有代码时
- **Rule**: 只要原有架构目标并未被推翻否定，对应 ADR 保持 `accepted` 状态不改为 `deprecated`，只在文首显式补加「暂缓 / 剥离边界」与恢复条件注记；真正被新设计否定或合并替换时，方可将状态改为 `deprecated` 或 `superseded`。
- **Trade-off**: 要求在索引和 ADR 文首清晰标注「已接受但暂缓/未全量启用」，防止后续开发误将其视为当前立刻要交付或彻底废弃。
- **Unless**: 当明确的架构方向已确定改走不同技术路线且确认不再按旧方案实现时，应及时更新状态为废弃或已被取代。
- **Evidence**:
  - `2026-11-30`: Round 1 拍板 — 对「发版前先剥离现行 Issue AI、后续视外部 Agent 规划调整」坚持「只是暂缓又不是弃用」，[ADR 0008](adr/0008-run-issue-ai-as-durable-jobs.md) 保持 `accepted`

### P14: 内部组织与可推导决策由 Agent 主动收敛，只升级真实取舍并附完整前后文
- **Status**: validated (evidence: 2)
- **Domain**: workflow, governance
- **When**: 在 `$grill-with-docs` 访谈或规划过程中规划 ADR 合并/编号方案、PR 切片粒度、工具流内部整理顺序或向用户表述方案选项时
- **Rule**: ADR 合并顺号、测试文件名重构、小步 PR 拆分以及能按既有已验证项目原则直接推导收敛的决策，由 Agent 主动择优或预选落定并透明说明，不把琐事或倾向已明的问题逐项抛给负责人投票；只把真正存在原则冲突、新暴露边界或不可逆产品/安全取舍的问题升级给负责人，且每个升级问题须用通俗产品/运维语言给出清晰完整的前因后果、仓库事实与选项代价。
- **Trade-off**: 赋予 Agent 对内部工程与文档结构更大的自主整理权，大幅减少无效访谈摩擦，集中负责人精力于不可逆产品与安全契约。
- **Unless**: 一旦涉及公共产品契约、安全权衡（如权限模型/端口公开/降级策略）或打破既定工作流纪律的大改，仍须先向负责人对齐。
- **Evidence**:
  - `2026-11-30`: Round 2 反馈 — 明确 ADR 合并重排与切片拆分由 Agent 择优，产品权限问题直白呈现，收尾确认走对话内精简清单
  - `2026-12-24`: Issue AI `$grill-with-docs` 复审反馈 — 要求按既有项目决策倾向直接预选可推导项，并为每个升级问题提供清晰完整的前后文

### P15: 单机与 HA 同为一等公民，核心运行形态一次做全不做半成品
- **Status**: validated (evidence: 1)
- **Domain**: architecture, product, topology
- **When**: 规划同时覆盖单机（All-in-One / Standalone）与高可用多副本（HA）拓扑的功能架构，或评估是否为了短期快交付先砍掉 HA 专属运行形态时
- **Rule**: 单机与 HA 同为一等公民，确定需要的核心运行形态按完整目标拓扑一次设计落地，不为了短期省事把 HA 降级成残缺半成品而把更高返工成本留给后续；但若某个可选子特性本身投入产出比过低（而非拓扑完整性问题），应从产品面整块裁掉，而不是凑合保留半套。
- **Trade-off**: 接受本期承担单机与 HA 完整运行形态的接口、部署与 E2E 成本，换取架构一次成型、避免后期推翻返工。
- **Unless**: 纯可选的辅助增强能力在明确标注为独立后续阶段时，可以整体延后，但一旦进入实施仍须单机与 HA 闭环一致。
- **Evidence**:
  - `2026-12-24`: Issue AI `$grill-with-docs` 复审 — 负责人明确「功能完整性优先，只做一半后面成本更高，单机和 HA 都是一等公民」，坚持保留 [ADR 0019](adr/0019-issue-ai-agent-pulls-work.md) 单机内嵌 + HA 外置 Agent 全形态，同时整块裁掉投入产出比失衡的实时流式 SSE 改为非流式单次执行

## Superseded / Retired

（尚无已退休或被取代的原则；后续被覆盖时按 `~~**P00**: {Short title}~~ — {Why retired or superseded, YYYY-MM-DD}` 归档并保留原编号不复用。）
