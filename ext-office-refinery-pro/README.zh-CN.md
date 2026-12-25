# 高精文档解析边车（Office Refinery Pro）

严格对齐 `DECISIONS #24`、`ADR-0005`、`ADR-0007` 与 `ADR-0013` 的 3 档容器隔离高精文档解析边车插件（`fdbase.ext/v2`、Apache-2.0、`egressDomains: []`）。

通过禁外网隔离桥接网络（`internal: true`）编排两套 100% MIT 开源高精解析引擎：
- **Kreuzberg / Xberg（`--profile xberg`，MIT）**：基于 Rust + PDFium 的高吞吐 PDF 与扫描件 OCR 解析引擎；
- **IBM Docling（`--profile docling`，MIT）**：基于 TableFormer 的复杂跨页表/合并单元格精洗引擎。

所有解析输出统一规整为 **`fdb.docir/v2`** 文档中间表示与块锚定白盒 **`.fdbdoc.md`**，并内置 **ADR-0007 Go 确定性「数字零篡改校对器」**，自动核对金额、百分比、日期与条款编号，直接为人类 3 秒确认卡输出 `numeric_integrity` 校验摘要。

## AI 工具清单

| 工具名 | 风险等级 | 权限 | 说明 |
| --- | --- | --- | --- |
| `refinery_pro.parse_document` | `L0` | 只读 | 自动路由或指定调用内网 Xberg / Docling 边车解析复杂 PDF/扫描件/多合并表文档，输出 `fdb.docir/v2`、`.fdbdoc.md` 与 `numeric_integrity`。 |
| `refinery_pro.verify_numbers` | `L0` | 只读 | ADR-0007 确定性数字零篡改校对器：抽取并比对原文粗提与精洗稿中的金额、百分比、日期、条款编号，输出 `{passed, missing_numbers[], added_numbers[]}`。 |
| `refinery_pro.health` | `L0` | 只读 | 探针检测已配置的 Xberg 与 Docling 3 档容器就绪状态与延迟。 |

## Wire HTTP 路由

挂载于 `/api/v1/ext/routes/ext-office-refinery-pro/`：
- `GET /healthz`：双引擎 3 档边车健康探针；
- `POST /parse`：文档解析与 `fdb.docir/v2` + `.fdbdoc.md` 规整；
- `POST /verify-numbers`：ADR-0007 数字零篡改确定性校对。

## 3 档容器编排（`compose.refinery-pro.yml`）

```bash
# 仅启用 Xberg（高吞吐 PDF / 扫描件 OCR）
FDBASE_PLUGIN_TOKEN=... docker compose -f compose.refinery-pro.yml --profile xberg up -d

# 仅启用 Docling（复杂财报与 TableFormer 表格精洗）
FDBASE_PLUGIN_TOKEN=... docker compose -f compose.refinery-pro.yml --profile docling up -d

# 双引擎同时启用（自动路由与故障降级）
FDBASE_PLUGIN_TOKEN=... docker compose -f compose.refinery-pro.yml --profile all up -d
```

## 安全隔离与开源合规

- **默认零外网出站（`egressDomains: []`）**：Xberg 与 Docling 容器仅挂载于 `internal: true` 隔离网桥，彻底阻断文档外泄；Go 适配器内置严格 SSRF 防护（仅允许 loopback/RFC1918 私网与显式白名单内网服务名，拦截云元数据 `169.254.169.254`/`metadata.google.internal`、公网 IP/域名与 HTTP 重定向），强制输入/响应体积上限与密钥日志脱敏。
- **非 root 只读沙箱**：全栈容器锁定 `user: "10002:10002"`、`read_only: true`、`cap_drop: ALL`、`no-new-privileges:true`、受限 `tmpfs` 与 `mem_limit`。
- **100% 宽松许可**：适配器为 **Apache-2.0**（纯 Go stdlib + `extsdk`），Kreuzberg/Xberg 与 IBM Docling 均为 **MIT**，零 AGPL/GPL/PyMuPDF/商业依赖。
