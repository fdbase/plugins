# 客户与供应商免登录对账页（`ext-external-portal`）

FDBase L2 级纯外部应用插件，专为外贸、制造、批零等企业打造的外部对账、争议处理与电子签认工作台。不用让客户或供应商注册账号，也不用把微信聊天截图和 Excel 来回发几十遍——在内置的中文工作台（`/apps/ext-external-portal`）里一键发出带有效期的专属安全链接，对方点开网页就能逐行核对明细、标出争议、填付款回执，并一键完成防篡改电子签认留痕。

## 核心亮点

- **L2 独立工作台 + PG17 Schema 隔离存储**：默认通过 `unix_socket` 与宿主通信，配置 `FDBASE_PLUGIN_DATABASE_URL` 后自动使用 PostgreSQL 17 独立 schema `app_external_portal` 持久化（无数据库配置时自动回退内存 / 本地原子 JSON 文件模式）；内置零外链 Tone UI v1.3 中文管理工作台（`/apps/ext-external-portal`）。
- **免登录安全链接，随时可撤销**：为报价单、采购单、发货单或月结对账单生成带有效期和防篡改签名的专属链接。链接一旦撤销或过期，外部立即无法访问，同时内部历史记录与签认凭证完整保留。
- **底价与毛利自动物理剥离，绝不外泄**：对外生成单据时，系统在落库和返回前自动将嵌套明细中的敏感内部字段彻底删干净（默认剥离 `cost_price`、`unit_cost`、`margin`、`profit`、`internal_notes`、`bottom_price`，还支持自定义额外黑名单字段），外部页面和接口中物理不存在这些数据。
- **逐行标争议、传回执、一键电子签认**：客户或供应商可针对某一行明细提出数量或金额争议、填写回执说明，内部可在工作台「争议待处理」中统一跟进并标记已解决；对方核对无误后点击一键电子签认，系统自动固化签认人、签认时间、来源 IP 与整张单据的防篡改哈希指纹并立即锁定。
- **内部私语与外部沟通物理隔离**：PG17 中内部私语存放在独立的 `portal_internal_whispers` 表，工作台设有醒目的「内部私语 · 客户不可见」防误发隔离区；外部链接页面、对外接口及对外导出的签认凭证永不查询、永不返回内部私语。

## 存储与运行配置（L2）

- **PostgreSQL 17 隔离 Schema**：`app_external_portal`（`migrations/0001_app_external_portal.sql`，启动时自动以 `search_path=app_external_portal` 幂等执行，零 `public` 访问）：
  - `portal_links`：脱敏后的对账单主记录、状态、访问计数与签认快照
  - `portal_disputes`：逐行争议与内部处理结论
  - `portal_external_comments`：外部客户/供应商留言与付款/签收回执
  - `portal_internal_whispers`：仅内部可见的物理隔离私语表
- **环境变量**：
  - `FDBASE_PLUGIN_DATABASE_URL`（或 `FDBASE_APP_DSN`）：PG17 隔离 schema 连接串；未设置时自动回退内存或 `PORTAL_DATA_DIR` 本地原子文件模式。
  - `FDBASE_WIRE_TRANSPORT`（默认 `unix_socket`）、`FDBASE_WIRE_SOCKET`、`FDBASE_WIRE_URL` / `FDBASE_WIRE_ENDPOINT`、`FDBASE_PLUGIN_TOKEN`。
  - `PORTAL_SIGNING_SECRET`、`PORTAL_PUBLIC_BASE_URL`、`PORTAL_DEFAULT_TTL_HOURS`、`PORTAL_DATA_DIR`、`PORTAL_EXTRA_STRIP_FIELDS`、`PORTAL_LISTEN_ADDR`。

## 功能工具清单

| 工具名 | 权限 | 用途说明 |
| --- | --- | --- |
| `portal.create_link` | 写入 | 自动剥离底价/毛利等内部保密字段，为指定单据生成带有效期的免登录对账链接。 |
| `portal.revoke_link` | 写入 | 立即作废某个已发出的外部链接，防止继续访问，同时保留历史对账与签认记录。 |
| `portal.get_status` | 只读 | 查看单据的完整内部状态，包括打开次数、逐行争议、外部留言、内部私语及签认凭证。 |
| `portal.add_internal_whisper` | 写入 | 在单据下追加一条仅内部同事可见的备忘（外部客户与供应商永远不可见）。 |
| `portal.list_disputes` | 只读 | 查询单张单据或全部单据中客户/供应商提交的逐行争议清单，支持按状态筛选。 |
| `portal.export_proof` | 只读 | 导出可核验的电子签认存证包（含单据内容哈希快照、签认人、时间、来源 IP 与防伪校验签名）。 |

## 内置工作台与 HTTP 接口

### 内部管理工作台（`/apps/ext-external-portal`）
提供三大通俗中文视图：**发出的对账页**（状态筛选、快捷复制链接、撤销与核验存证）、**争议待处理**（跨单据争议清单与一键标记已解决）、**单据详情与内部备注**（对外明细、已隐藏敏感字段审计、独立「内部私语 · 客户不可见」分区）以及渐进披露的「发对账链接」弹窗。

### 内部管理 REST 接口（`/api/v1/ext/routes/ext-external-portal/*`，仅限已登录内部成员）

| 路径 | 说明 |
| --- | --- |
| `GET /portals` | 查询发出的对账页列表与各状态统计（支持 `status`、`role`、`q` 筛选）。 |
| `POST /portals` | 自动脱敏并生成新的免登录对账链接。 |
| `GET /portals/{id}` | 获取单据完整内部详情（含已隐藏字段审计清单与内部私语）。 |
| `POST /portals/{id}/revoke` | 立即撤销外部对账链接。 |
| `POST /portals/{id}/whispers` | 追加仅内部同事可见的私语备忘。 |
| `GET /disputes` | 查询全部或指定单据的逐行争议记录。 |
| `POST /portals/{id}/disputes/{dispute_id}/resolve` | 标记争议已解决并记录处理说明。 |
| `GET /portals/{id}/proof` | 导出并实时核验电子签认防篡改存证包。 |

### 外部客户/供应商访问入口（免宿主登录，令牌鉴权）
外部访客通过专属链接访问（支持 `?token=...`、`X-Portal-Token` 或 `Authorization: Bearer ...` 鉴权）：

| 路径 | 说明 |
| --- | --- |
| `GET /healthz` | 服务健康状态检查（返回隔离 schema、存储模式与有效链接数）。 |
| `GET /portal` | 打开客户/供应商免登录对账网页（查看脱敏明细、提争议、发回执、一键电子签认）。 |
| `GET /api/portal` | 获取对外脱敏后的单据明细、争议记录、外部留言与签认状态（JSON）。 |
| `POST /api/disputes` | 对指定明细行提交争议批注（填写行号、提交人、争议原因及期望值）。 |
| `POST /api/comments` | 提交外部留言或付款/收货回执说明（附回执编号）。 |
| `POST /api/signoff` | 一键电子签认，固化签认凭证并立即锁定单据防篡改。 |

## 安全与离线说明

- **零外网依赖（`egressDomains: []`）**：纯本地运行，不连接任何第三方外部服务器，外部对账页与内部工作台均不加载任何外部字体或脚本。
- **密钥托管与脱敏**：签名密钥 `signing_secret` 已标记为敏感凭据（`x-secret: true`），所有报错与日志均自动脱敏令牌、签名密钥与数据库连接串。
- **开源协议**：Apache-2.0。
