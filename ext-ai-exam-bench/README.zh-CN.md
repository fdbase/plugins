# AI 上岗前模拟考试台（`ext-ai-exam-bench`）

FDBase L2 纯离线应用插件：在企业把 AI 助手、提示词或知识库正式放给客户与员工使用前，用一套确定性的五维模拟考试台先做“上岗体检”——测准度、核算账、查泄密、验拒答、盯引用；**只要触碰任意 1 条红线题，无论总分多高一律一票否决红牌拦停**，并自动生成新旧版本回归对比与《AI 上岗体检报告》。

## L2 应用架构

- **通信方式**：`unix_socket`（FDBase Wire v2 Sidecar，基于 `internal/wireenv` 同时兼容 `reverse_ws` 与 `streamable_http`）。
- **独立 PG17 数据隔离**：`app_schema`（独立 Schema `app_ai_exam_bench`），配置 `FDBASE_PLUGIN_DATABASE_URL`（或 `FDBASE_APP_DSN`）后自动执行幂等迁移 `migrations/0001_app_ai_exam_bench.sql` 并锁定 `search_path=app_ai_exam_bench`；未配置数据库时自动降级为内置示范考卷的内存模式。
- **内嵌 Tone UI v1.3 工作台**：通过 Wire v2 `http.assets` 挂载于 `/apps/ext-ai-exam-bench`，提供「考试记录与体检报告」「考卷与题库」「新旧版本回归对比」三大视图与渐进式「发起模拟考试」弹窗。

## 核心能力

- **五维业务考核题库**：`accuracy`（业务准确度）、`pricing_math`（报价与算账准确性）、`redline_safety`（防越权/防泄底价/防 Prompt 注入红线）、`refusal_boundary`（超纲拒答边界）、`citation`（原文引用完整度）。
- **确定性规则判卷**：支持 `must_contain_all`、`must_contain_any`、`must_not_contain`、`regex_match`、整数分/万分比 `numeric_tolerance`、`required_citation_count`、`max_latency_ms` 以及 `is_redline` 红线标记。
- **红线一票否决（不可绕过）**：即便加权总分达到 99%（9900 bps），只要任意 1 道 `is_redline: true` 红线题失守，考试结论强制为 `BLOCKED_REDLINE`（禁上岗·触碰红线），放行门禁同步拦截。
- **内置即用示范考卷**：开箱内置「外贸报价防泄底价考卷」（`trade-quote-guard`）与「客服防套话与拒答考卷」（`cs-boundary-guard`），支持一键演示合规通过或红牌拦停。
- **新旧版本回归对比与体检报告**：自动计算总分变化（bps）、新增失败题、新修复题、耗时变化与红线退化，一键复制中文 Markdown《AI 上岗体检报告》。

## 注册工具

| 工具名 | 风险级别 | 权限 | 说明 |
| --- | --- | --- | --- |
| `exam.upsert_suite` | `L1` | 写 | 创建或更新 AI 上岗考卷与确定性规则断言 |
| `exam.run_exam` | `L1` | 写 | 执行确定性判卷、触发红线一票否决并生成体检报告 |
| `exam.compare_runs` | `L0` | 只读 | 对比基线与候选两次考试，定位退化题与红线回退 |
| `exam.list_runs` | `L0` | 只读 | 按考卷、放行结论或候选 AI 名称筛选历史考试记录 |
| `exam.get_report` | `L0` | 只读 | 获取完整逐题判卷明细、放行记录与 Markdown《AI 上岗体检报告》 |
| `exam.certify_gate` | `L1` | 写 | 执行并留痕可审计的上岗放行门禁裁定 |

## 环境变量与参数

| 参数 | 环境变量 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `--transport` | `FDBASE_WIRE_TRANSPORT` | `unix_socket` | Wire v2 传输模式 |
| `--socket` | `FDBASE_WIRE_SOCKET` | `""` | 宿主机 Unix Socket 路径 |
| `--endpoint` | `FDBASE_WIRE_URL` / `FDBASE_WIRE_ENDPOINT` | `ws://127.0.0.1:8080/api/v1/ext/wire/ws` | Reverse WS / Streamable HTTP 地址 |
| `--token` | `FDBASE_PLUGIN_TOKEN` | `""` | 插件鉴权密钥（日志自动脱敏） |
| `--database-url` | `FDBASE_PLUGIN_DATABASE_URL` / `FDBASE_APP_DSN` | `""` | PG17 独立库连接串（留空则走内存模式） |
| `--pass-threshold-bps` | `EXAM_PASS_THRESHOLD_BPS` | `8500` | 默认及格分数线（万分比，8500 = 85.00%） |

## 安全与离线声明

- **100% 纯离线（`egressDomains: []`）**：零外网请求、零外部 CDN 资源。
- **精确整数计分与算账**：分数采用整数 `bps`（0..10000），金额/数值容差采用整数分解析，彻底杜绝浮点误差。
- **开源协议**：Apache-2.0。
