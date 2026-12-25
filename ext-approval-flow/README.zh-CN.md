# ext-approval-flow — 公司通用审批流（FDBase L2 应用插件）

面向报价折扣特批、超低毛利审批、采购付款、合同用印、费用报销及高危操作审批的企业级通用审批流插件。以离线 Sidecar 形态运行，内置 PostgreSQL 17 独立 Schema 隔离存储与 Tone UI v1.3 嵌入式中文工作台。

## 核心能力

1. **灵活模板与条件分流引擎（`engine.go`）**：
   - 支持按金额（精确 `int64` 整数分 `amount_cents`）、毛利率（精确 `int64` 基点 `margin_bps`，`100 bps = 1%`）、分类、部门与紧急度自动路由多级审批节点，零浮点误差。
   - 完整支持三种节点审批模式：**逐级审批（`serial`）**、**全员会签（`all`）**、**任一或签（`any`）**，支持抄送人（`cc`）与节点处理时限（`sla_hours`）。
   - 开箱预置 4 套常用公司模板：**超低毛利特批**、**采购付款审批**、**合同用印审批**、**通用费用报销**，10 秒即可投入使用。
2. **完整状态机与风控红线**：
   - 支持 `pending`（审批中）→ `approved`（已通过）/ `rejected`（已驳回）/ `returned`（退回修改再提交）/ `cancelled`（发起人撤回），并支持 `delegate`（转交他人）与 `remind`（超时催办）。
   - **严格禁自批保护**：默认 `allow_self_approve = false`，发起人无法审批、驳回、退回或转交自己的申请单，也无法转交给发起人本人。
   - **防重复投票与身份校验**：同一审批人在同一节点重复投票直接拒绝；非当前待办审批人（含逐级审批未轮到的后续审批人）无权越级操作；提交支持 `idempotency_key` 幂等防重。
3. **SHA-256 防篡改哈希链审计账本**：
   - 每次发起、同意、驳回、退回、转交、撤回、催办与重提均追加不可变哈希链记录（`prev_hash` + `entry_hash`）。
   - 提供全链密码学核验接口（`GET /audit/verify` 与 `approval.check_sla_and_audit`），任何字段篡改或记录缺失均可精确定位断裂序号。
4. **L2 独立存储与嵌入式中文工作台**：
   - **PostgreSQL 17 独立 Schema（`app_approval_flow`）**：自动读取宿主注入的 `FDBASE_PLUGIN_DATABASE_URL`（或 `FDBASE_APP_DSN`），严格锁定 `search_path=app_approval_flow` 并幂等执行 `migrations/0001_app_approval_flow.sql`；未配置数据库时自动降级为线程安全内存存储。
   - **Tone UI v1.3 工作台（`/apps/ext-approval-flow`）**：内置「待我审批 / 我发起的与全部 / 审批流程模板」三视图、「发起审批」极简表单（L0 仅 4 项核心输入 + 展开更多设置）、审批节点进度轴、一键同意/驳回/退回/转交与审计链完整度徽章。

## 注册的 AI 工具（`ext/wire` v2）

| 工具名 | 所需权限 | 功能说明 |
| --- | --- | --- |
| `approval.upsert_template` | `space:write` | 新建或更新审批流程模板、表单字段与条件分流节点 |
| `approval.submit` | `space:write` | 发起审批单，自动计算路由节点并支持幂等键防重 |
| `approval.decide` | `space:write` | 执行同意、驳回、退回修改、转交他人、撤回、催办或修改再提交 |
| `approval.list_inbox` | `space:read` | 查询待我审批、我发起的或全员审批列表与总览指标 |
| `approval.get_detail` | `space:read` | 获取审批单完整节点进度、审批意见与已校验的审计留痕 |
| `approval.check_sla_and_audit` | `space:read` | 巡检超时未处理的待办审批并校验全量 SHA-256 审计链完整性 |

## 本地启动示例

```bash
# 内存模式（通过宿主 Unix Socket 托管启动）
FDBASE_WIRE_SOCKET=/tmp/fdbase-wire.sock \
FDBASE_PLUGIN_TOKEN=dev-secret \
  go run ./ext-approval-flow

# PostgreSQL 17 独立 app_approval_flow 模式
FDBASE_WIRE_SOCKET=/tmp/fdbase-wire.sock \
FDBASE_PLUGIN_TOKEN=dev-secret \
FDBASE_PLUGIN_DATABASE_URL="postgres://app_user:secret@127.0.0.1:5432/fdbase?sslmode=disable" \
  go run ./ext-approval-flow
```

## 开源协议

Apache-2.0，详见 [LICENSE](./LICENSE)。
