# ext-erp-sync — 金蝶用友与主流数据库同步

FDBase L2 完整应用插件（`fdbase.ext/v2`），用于安全、可控地将 **金蝶云星空（K3Cloud）**、**用友 YonSuite / U8**、**PostgreSQL 只读视图** 以及 **MySQL / CSV 结构化快照** 中的主数据与财务业务单据同步至 FDBase。

## 核心能力

- **多适配器增量同步引擎**：
  - `kingdee_k3cloud`：支持金蝶云星空 WebAPI（`LoginByAppSecret` / `ValidateUser` + `ExecuteBillQuery`），内置 `BD_CUSTOMER`、`BD_MATERIAL`、`STK_Inventory`、`SAL_SaleOrder`、`AR_receivable`、`IV_SalesInvoice` 预设映射。
  - `yonyou_yonsuite`：支持用友 YonSuite / U8 OpenAPI（HMAC-SHA256 签名换票 + `pubts` 增量拉取），内置 `customer`、`product`、`stock`、`salesorder`、`receivable`、`invoice` 预设映射。
  - `postgres_readonly`：基于 `pgx/v5` 的只读视图直连同步（强制 `default_transaction_read_only=on` 与只读事务、严格标识符白名单、全参数化查询）。
  - `mysql_csv_bridge` / `structured_payload`：支持离线增量 CSV 快照与结构化 JSON 批处理演练。
- **增量游标水位线 + SHA-256 校验**：按 `(connection_id, entity_type)` 维护 `last_cursor` 与规范化 `content_sha256`，精确识别新增（`created`）、更新（`updated`）、未变化（`unchanged`）、冲突（`conflict`）与异常行（`error`）。
- **整数分金额归一**：全部金额统一转为 `BIGINT` 整数分（`amount_cents`），彻底杜绝浮点精度漂移。
- **试跑预览与对账报告**：支持 `dry_run: true` 零写入试跑，提前查看差异样本与整数分金额对账汇总后再正式落库。
- **冲突保护与人工裁决**：检测到本地修改、时间倒退或未结冲突时拒绝静默覆盖，支持 `keep_source`（以源为准）、`keep_local`（保留本地）与 `skip`（跳过）。

## 安全红线

- `configSchema` 中所有密钥、密码、令牌与 DSN 字段均声明 `"format": "password"`、`"writeOnly": true`、`"x-secret": true`。
- 内置 SSRF 与云元数据地址拦截（禁止 `169.254.169.254`、`fd00:ec2::254`、`metadata.google.internal`、`file://`、公网 ERP 接口裸 IP 与非 HTTPS 请求，以及重定向与 DNS 重绑定防护）。
- PostgreSQL 只读视图强制标识符正则校验（`^[a-zA-Z_][a-zA-Z0-9_.]*$`），拦截任何 DDL/DML 关键字与分号注释。
- 全链路 `ScrubSecrets` 脱敏，凭据永不回显、永不写入日志。

## 运行与存储架构

- **通信协议**：FDBase `ext/wire v2`（`unix_socket`，支持 `wireenv` 自动适配）。
- **隔离存储**：PostgreSQL 17 独立 Schema `app_erp_sync`（通过 `FDBASE_PLUGIN_DATABASE_URL` / `FDBASE_APP_DSN` 注入，未配置时自动降级内存模式）。
- **内嵌 Tone UI v1.3 工作台**：挂载 `/apps/ext-erp-sync`，包含「数据源连接」「同步记录与试跑对账」「冲突处理与已同步台账」三视图及渐进式「新增数据源」弹窗。
- **AI 工具**：`erp.upsert_connection`、`erp.list_connections`、`erp.test_connection`、`erp.sync_run`、`erp.list_records`、`erp.resolve_conflict`。
