# Office 文档工具集

专为 FDBase AI Agent 打造的纯离线、零外部依赖 OOXML 文档生成与套打插件。支持模板占位符无幻觉提取、Word 合同/报价单模板套打与明细表行循环复制、带原生公式的多 Sheet Excel 报表渲染，以及带演讲者备注的 PowerPoint 演示文稿生成，内置 Zip-Bomb 与 XML 注入防护。

## 工具清单

| 工具名 | 风险等级 | 权限 | 说明 |
| --- | --- | --- | --- |
| `office.inspect_template` | `L0` | 只读 | 解析 `.docx` / `.xlsx` / `.pptx` 中所有 `{{var}}` 与 `{{#rows}}...{{/rows}}` 占位符，自动合并被 Word 拆散在多个 `<w:r><w:t>` 节点中的变量。 |
| `office.fill_docx_template` | `L1` | 写操作 | 套打 `.docx` 正文、页眉与页脚，并支持报价明细等表格行循环复制，完整保留原有字体与排版样式。 |
| `office.render_xlsx_report` | `L1` | 写操作 | 纯离线生成多 Sheet 标准 `.xlsx` 工作簿，支持加粗表头、首行冻结、数字/文本/布尔自动识别及 `=` 原生公式。 |
| `office.build_pptx` | `L1` | 写操作 | 纯离线生成 16:9 标准 `.pptx` 演示文稿，包含封面页、多页要点内容页与演讲者备注。 |

## 典型业务场景

- **外贸报价单 & 商业发票（PI/CI）**：先用 `office.inspect_template` 扫描企业标准报价单 `.docx` 模板拿到精确字段清单，再用 `office.fill_docx_template` 批量填充客户信息、页眉编号与多行 SKU 明细，同步用 `office.render_xlsx_report` 产出带 `=B2*C2` / `=SUM(...)` 公式的可核算报价表。
- **法务合同与采购协议**：保留原合同印章位置、页眉页脚与段落格式，自动转义 `&`、`<`、`>` 等 XML 特殊字符，避免破坏 Word 结构。
- **周报 / 客户提案 / 经营复盘**：使用 `office.build_pptx` 一键生成结构化汇报幻灯片，附带逐页演讲者备注，可直接在 PowerPoint、Keynote 与 LibreOffice 中打开编辑。

## 双模式数据面（VFS 流式 & Base64 直传）

- **FDBase VFS 流式模式（生产推荐）**：传入 `vfs_stream_url` 流式读取空间模板，传入 `vfs_output_url`（可选 `expected_sha256` 附带 `X-Expected-SHA256` 乐观锁头）直接 `PUT` 写回空间文件，避免大文件占满 Agent 上下文。
- **Base64 直传模式**：直接传入 `content_base64` 并在结果中返回 `content_base64` 与 `sha256`，便于快速联调或本地流水线集成。

## 入参 / 出参示例

### 1. `office.inspect_template`（模板变量探测）

**入参**
```json
{
  "filename": "外贸报价单模板.docx",
  "vfs_stream_url": "http://127.0.0.1:8080/api/v1/ext/vfs-stream/tkt_abc123"
}
```

**出参**
```json
{
  "format": "docx",
  "variables": ["buyer_company", "currency", "quote_date", "quote_no", "total_amount"],
  "loops": [
    {
      "name": "items",
      "fields": ["amount", "qty", "sku", "unit_price"]
    }
  ],
  "parts_scanned": ["word/document.xml", "word/header1.xml", "word/footer1.xml"]
}
```

### 2. `office.fill_docx_template`（Word 合同/报价单套打）

**入参**
```json
{
  "filename": "外贸报价单模板.docx",
  "output_filename": "QT-2026-089-Acme报价单.docx",
  "vfs_stream_url": "http://127.0.0.1:8080/api/v1/ext/vfs-stream/tkt_read_1",
  "vfs_output_url": "http://127.0.0.1:8080/api/v1/ext/vfs-stream/tkt_write_1",
  "expected_sha256": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
  "values": {
    "quote_no": "QT-2026-089",
    "quote_date": "2026-12-25",
    "buyer_company": "Acme Trading GmbH",
    "currency": "USD",
    "total_amount": "$14,250.00"
  },
  "tables": {
    "items": [
      {"sku": "BL-400", "qty": "500", "unit_price": "18.50", "amount": "9,250.00"},
      {"sku": "BL-650", "qty": "200", "unit_price": "25.00", "amount": "5,000.00"}
    ]
  }
}
```

**出参**
```json
{
  "filename": "QT-2026-089-Acme报价单.docx",
  "mime_type": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
  "size_bytes": 18432,
  "sha256": "7b2f...",
  "uploaded": true,
  "replaced_count": 13,
  "tables_expanded": {"items": 2}
}
```

### 3. `office.render_xlsx_report`（Excel 报表渲染）

**入参**
```json
{
  "filename": "Q4外贸报价核算.xlsx",
  "sheets": [
    {
      "name": "报价明细",
      "headers": ["产品型号", "数量", "单价(USD)", "小计(USD)"],
      "freeze_header": true,
      "rows": [
        ["BL-400", 500, 18.5, "=B2*C2"],
        ["BL-650", 200, 25.0, "=B3*C3"],
        ["合计", "=SUM(B2:B3)", "", "=SUM(D2:D3)"]
      ]
    }
  ]
}
```

**出参**
```json
{
  "filename": "Q4外贸报价核算.xlsx",
  "mime_type": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
  "size_bytes": 4612,
  "sha256": "9c1a...",
  "sheet_count": 1,
  "total_rows": 3,
  "content_base64": "UEsDBBQ..."
}
```

### 4. `office.build_pptx`（PPT 汇报生成）

**入参**
```json
{
  "filename": "Q4经营复盘.pptx",
  "title": "Q4 外贸业务经营复盘",
  "subtitle": "FDBase AI Agent 自动生成 · 2026 年 12 月",
  "slides": [
    {
      "title": "核心增长亮点",
      "bullets": [
        "欧洲与亚太区订单量同比增长 28%。",
        "报价单制作与核对平均耗时由 4 小时缩短至 6 分钟。"
      ],
      "notes": "重点强调模板套打与公式自动核算带来的准确率提升。"
    }
  ]
}
```

**出参**
```json
{
  "filename": "Q4经营复盘.pptx",
  "mime_type": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
  "size_bytes": 11240,
  "sha256": "4f8d...",
  "slide_count": 2,
  "content_base64": "UEsDBBQ..."
}
```

## 安全与联网说明

- **纯离线零外网（`egressDomains: []`）**：基于 Go 标准库实现完整 OOXML 引擎，不连接任何外网域名，不依赖任何第三方商业库或外部进程。
- **Zip-Bomb 与 XML 安全护栏**：强制校验压缩条目数、单文件与总解压上限、压缩比阈值、路径穿越拒绝、XML 1.0 特殊字符全量转义及 `<!DOCTYPE`/`<!ENTITY` 拒绝。
- **开源协议**：Apache-2.0。
