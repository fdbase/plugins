# 批量合同与单据对照表

专门用来把一摞合同、供应商报价单、报关单或发票，一次性批量抽成整整齐齐的横纵对照表。每一行对应一份文件，每一列对应你关心的字段，每个格子都保留原始页码、字符起止位置和原话摘录，点一下就能回到原页核对。

## 能解决什么日常问题

- **采购多方比价**：同时丢进去几份供应商报价单，自动拉出供应商名称、含税总价、税率、账期和交货日期，一眼标出最低价、最高价和明显偏高的异常报价。
- **法务批量审合同**：批量扫出每份合同的甲方、乙方、付款周期、违约金与赔偿上限；遇到“月结超过 60 天”或“无违约上限”这类高危条款，直接自动标红提醒。
- **财务与外贸单据核对**：批量抽取发票、报关单里的币种、金额、税率和开票日期，快速发现不同单据之间不一致的地方，人工微调后再一键导出给业务或财务存档。

## 支持抽取哪些列

| 列类型 | 适用内容 | 常见写法都能认 |
| --- | --- | --- |
| `amount` / `money` | 合同总价、单价、发票金额 | `¥120,000.00`、`人民币 35.8 万元`、`USD 18,500`、`€9,200` |
| `tax_rate` / `percent` | 税率、折扣、预付款比例 | `13%`、`增值税 6%`、`VAT 9.5%` |
| `date` | 签订日期、生效日期、交货期 | `2026-05-01`、`2026年5月1日`、`May 1, 2026` |
| `payment_term` / `days` | 账期与付款周期（自动换算成天数） | `月结60天`、`Net 45`、`T+30`、`货到后30个工作日`、`3个月` |
| `penalty` / `clause` | 违约金、赔偿上限与指定条款有无 | 自动区分“有赔偿上限（如 10%）”与“无违约上限 / 不设上限” |
| `party_a` / `party_b` | 甲方 / 买方 与 乙方 / 卖方 | `甲方（采购方）：...`、`乙方：...`、`Buyer:`、`Supplier:` |
| `keyword` / `regex` | 任意自定义字段 | 按关键词或自定义匹配规则抓取合同编号、型号、起运港等 |

## 工具清单

| 工具名 | 风险等级 | 权限 | 说明 |
| --- | --- | --- | --- |
| `matrix.create_and_extract` | `L1` | 写操作 | 一次接收多份分页文档与列定义，并发抽取生成对照表，每格附带页码、位置与原话摘录。 |
| `matrix.get_matrix` | `L0` | 只读 | 查询已生成的对照表内容、抽取统计及最近一次核查结果。 |
| `matrix.compare_and_audit` | `L0` | 只读 | 自动执行跨文档比价、异常金额识别、条款不一致排查，并按内置或自定义红线规则打风险等级。 |
| `matrix.update_cell` | `L1` | 写操作 | 人工复核时修正某个格子的内容并留下修改备注，保留原有出处信息。 |
| `matrix.export` | `L0` | 只读 | 导出对照表：支持 Excel 直接打开不乱码的 CSV（带 UTF-8 BOM）、结构化 JSON 与附带原文摘录的 Markdown 审阅表。 |

## 查询与导出接口（HTTP）

除直接调用工具外，也支持通过插件 HTTP 通道查询与导出：

- `GET /healthz` — 查看服务运行状态与当前对照表数量。
- `GET /matrices` — 列出全部已生成的对照表。
- `GET /matrices/{matrix_id}` — 查看某张对照表的完整数据。
- `GET /matrices/{matrix_id}/audit` — 查看核查与红线扫描结果（若尚未扫描会自动按默认规则计算）。
- `POST /matrices/{matrix_id}/audit` — 传入自定义红线规则并立即执行对比核查。
- `GET /matrices/{matrix_id}/export?format=csv|json|markdown&include_provenance=true` — 导出指定格式的对照表。

## 使用示例

### 1. 批量抽取（`matrix.create_and_extract`）

```json
{
  "name": "Q4 供应商报价与合同对照",
  "columns": [
    {"key": "supplier", "title": "供应商", "type": "party_b"},
    {"key": "total_amount", "title": "含税总价", "type": "amount", "keywords": ["含税总价", "合同总价"]},
    {"key": "tax_rate", "title": "税率", "type": "tax_rate", "keywords": ["税率", "增值税"]},
    {"key": "payment_days", "title": "付款账期", "type": "payment_term"},
    {"key": "penalty_clause", "title": "违约上限", "type": "penalty"}
  ],
  "documents": [
    {
      "doc_id": "doc-01",
      "filename": "星海制造报价单.pdf",
      "pages": [
        {
          "page_number": 1,
          "text": "乙方：星海精密制造有限公司\n含税总价：¥120,000.00\n增值税税率：13%\n付款周期：月结45天\n违约责任：违约金上限为合同总额的10%。"
        }
      ]
    },
    {
      "doc_id": "doc-02",
      "filename": "宏远机电报价单.pdf",
      "pages": [
        {
          "page_number": 1,
          "text": "乙方：宏远机电设备有限公司\n含税总价：¥185,000.00\n增值税税率：13%\n付款周期：月结90天\n违约责任：本合同无违约上限。"
        }
      ]
    }
  ]
}
```

### 2. 跨文档比对与红线扫描（`matrix.compare_and_audit`）

```json
{
  "matrix_id": "mtx_xxx",
  "rules": [
    {
      "rule_id": "pay-60",
      "name": "账期超过 60 天",
      "column_key": "payment_days",
      "operator": "gt",
      "threshold": 60,
      "severity": "high",
      "message": "付款周期超过 60 天红线，需财务负责人审批"
    },
    {
      "rule_id": "price-cap",
      "name": "总价超过预算基准",
      "column_key": "total_amount",
      "operator": "gt",
      "baseline": 150000,
      "severity": "high",
      "message": "报价超过 150,000 元预算基准线"
    },
    {
      "rule_id": "penalty-cap",
      "name": "缺少违约赔偿上限",
      "column_key": "penalty_clause",
      "operator": "clause_absent",
      "severity": "high",
      "message": "合同未设置违约赔偿上限，存在敞口风险"
    }
  ]
}
```

## 隐私与安全说明

- **纯离线本地运行（零外网访问）**：所有文档抽取、金额换算、红线检查与文件导出全部在本地完成，不向任何外部网络发送合同或单据内容。
- **并发稳定**：内置可控并发池处理大批量文件，读写状态独立加锁，多人同时查询、复核和导出互不干扰。
- **开源协议**：Apache-2.0。
