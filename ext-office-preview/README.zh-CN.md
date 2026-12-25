# Office 文档预览 (`ext-office-preview`)

FDBase 官方轻量级默认只读 Office 预览插件。按需将 Word、Excel、PowerPoint、OpenDocument 与 RTF 文档流式转换为高保真 PDF，直接回传至 FDBase 预览数据面，统一适配 Web、桌面端与移动端，无需依赖任何第三方云服务。

## 支持格式

| 类型 | 扩展名 | 说明 |
| --- | --- | --- |
| 文档 / 富文本 | `.docx`、`.doc`、`.odt`、`.rtf` | 标准多页高保真 PDF 渲染 |
| 电子表格 | `.xlsx`、`.xls`、`.xlsm`、`.ods` | 默认启用 Gotenberg v9 `singlePage=true`，避免宽表横向被截断分页 |
| 演示文稿 | `.pptx`、`.ppt`、`.odp` | 逐页幻灯片 PDF 渲染 |

单个源文件严格限制不超过 **50 MiB**（`52,428,800` 字节）。

## 核心特性

- **双后端自适应**：
  - **Gotenberg v9（`gotenberg`）**：Docker 生产部署推荐。流式 multipart 上传至 `/forms/libreoffice/convert`，对表格严格使用 v9 参数 `singlePage=true`（不传已废弃参数）。
  - **零 Docker 裸机模式（`local_soffice` / `unoserver`）**：自动探测本机 `soffice` / `libreoffice` 或 `unoconvert`。每次调用 `soffice` 均创建独立临时 `-env:UserInstallation` 配置目录隔离并发，并自动写入禁宏（`DisableMacrosExecution=true`、`MacroSecurityLevel=3`）与防外链（`BlockUntrustedRefererLinks=true`）安全配置，超时强杀整个进程组并彻底清理临时目录。
- **SHA-256 内容寻址磁盘缓存**：原子落盘、容量上限 LRU 淘汰与并发 `singleflight` 去重，同一份文件多人同时打开只转换一次。
- **2C4G 机器友好**：默认 `max_concurrency=1` 并发信号量限流，避免 LibreOffice 瞬间吃满内存。
- **纯离线零外网**：`egressDomains` 为空，完全支持内网隔离与离线部署。

## 部署方式 A：Docker Compose + Gotenberg v9（推荐）

1. 准备中文字体（Noto Sans CJK / Noto Serif CJK），避免中文、日文、韩文文档出现方框乱码：

   ```bash
   mkdir -p fonts
   # 以 Debian/Ubuntu 宿主机为例，将已安装的 Noto CJK 字体复制到 ./fonts
   cp /usr/share/fonts/opentype/noto/NotoSansCJK-*.ttc ./fonts/ 2>/dev/null || true
   ```

2. 配置 FDBase 插件令牌并一键拉起 [compose.office-preview.yml](./compose.office-preview.yml)：

   ```bash
   export FDBASE_WIRE_ENDPOINT="ws://fdbase:8080/api/v1/ext/wire/ws"
   export FDBASE_PLUGIN_TOKEN="<你的插件令牌>"
   docker compose -f compose.office-preview.yml up -d
   ```

3. 验证容器内中文字体已正确挂载：

   ```bash
   docker compose -f compose.office-preview.yml exec gotenberg fc-list :lang=zh
   ```

该编排默认将 `gotenberg` 放入 `internal: true` 隔离网络（彻底禁止访问外网），关闭冗余的 Chromium 路由，启用 `--libreoffice-max-memory=1024` 内存保护与 `--libreoffice-restart-after=100` 定期回收进程，边车以非特权 `UID 10002` 运行。

## 部署方式 B：零 Docker 裸机部署（`local_soffice` / `unoserver`）

1. 在宿主机安装无头 LibreOffice 与 Noto CJK 中文字体：

   ```bash
   # Debian / Ubuntu
   sudo apt-get update
   sudo apt-get install -y --no-install-recommends libreoffice-core libreoffice-writer libreoffice-calc libreoffice-impress fonts-noto-cjk

   # 可选：安装 unoserver 常驻服务消除冷启动耗时
   pip install unoserver
   ```

2. 启动 `ext-office-preview` 边车连接 FDBase：

   ```bash
   export FDBASE_PLUGIN_TOKEN="<你的插件令牌>"
   ./ext-office-preview \
     -transport reverse_ws \
     -endpoint ws://127.0.0.1:8080/api/v1/ext/wire/ws \
     -backend local_soffice \
     -cache-dir /var/cache/fdbase-office-preview \
     -max-concurrency 1
   ```

若本机已运行 `unoserver`（默认 `127.0.0.1:2003`），可指定 `-backend unoserver` 或保留 `-backend auto` 自动识别。

## 常用配置与环境变量

| 环境变量 | 命令行参数 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `FDBASE_WIRE_TRANSPORT` | `-transport` | `reverse_ws` | 传输协议：`reverse_ws` / `streamable_http` / `unix_socket` |
| `FDBASE_WIRE_ENDPOINT` | `-endpoint` | `ws://127.0.0.1:8080/api/v1/ext/wire/ws` | FDBase `ext/wire` v2 接入地址 |
| `FDBASE_WIRE_SOCKET` | `-socket` | *(空)* | UDS 套接字路径（`unix_socket` 模式） |
| `FDBASE_PLUGIN_TOKEN` | `-token` | *(必填)* | `X-FDBase-Plugin-Token` 认证密钥 |
| `OFFICE_PREVIEW_BACKEND` | `-backend` | `auto` | 转换后端：`auto` / `gotenberg` / `local_soffice` / `unoserver` |
| `OFFICE_PREVIEW_GOTENBERG_URL` | `-gotenberg-url` | `http://gotenberg:3000` | Gotenberg v9 内网地址 |
| `OFFICE_PREVIEW_GOTENBERG_USER` | `-gotenberg-user` | *(空)* | Gotenberg Basic Auth 用户名（可选） |
| `OFFICE_PREVIEW_GOTENBERG_PASSWORD` | `-gotenberg-password` | *(空)* | Gotenberg Basic Auth 密码（`x-secret`） |
| `OFFICE_PREVIEW_GOTENBERG_TOKEN` | `-gotenberg-token` | *(空)* | Gotenberg 网关 Bearer 令牌（`x-secret`） |
| `OFFICE_PREVIEW_SOFFICE_BIN` | `-soffice-bin` | *(自动探测)* | 手动指定本机 `soffice` / `libreoffice` 路径 |
| `OFFICE_PREVIEW_UNOSERVER_BIN` | `-unoserver-bin` | *(自动探测)* | 手动指定 `unoconvert` 路径 |
| `OFFICE_PREVIEW_CACHE_DIR` | `-cache-dir` | `/var/cache/fdbase-office-preview` | SHA-256 磁盘缓存目录 |
| `OFFICE_PREVIEW_CACHE_MAX_BYTES` | `-cache-max-bytes` | `1073741824` (1 GiB) | 缓存总容量上限（超出自动 LRU 清理） |
| `OFFICE_PREVIEW_MAX_CONCURRENCY` | `-max-concurrency` | `1` | 最大并发转换数 |
| `OFFICE_PREVIEW_CONVERT_TIMEOUT` | `-convert-timeout` | `60s` | 单文档转换超时时间 |
| `OFFICE_PREVIEW_ALLOWED_VFS_BASE` | `-allowed-vfs-base` | *(空)* | 可选：锁定允许的 VFS 流地址来源前缀 |
| `OFFICE_PREVIEW_HEALTH_ADDR` | `-health-addr` | *(空)* | 可选：本地 HTTP 健康检查监听地址（如 `:18090`） |

## 暴露的只读工具

- `office.preview_status`：返回当前后端状态、探测到的引擎健康度、支持格式、并发限制与磁盘缓存统计。
- `office.render_preview`：从 FDBase VFS 流式拉取源文档（≤50 MiB）→ 命中缓存或实时转换 PDF → 流式 `PUT` 回传至预览存储。

## 安全与权限说明

- **最小只读权限（`viewer` / `space:read`）**：绝不修改 VFS 原始文档。
- **零公网出站**：`egressDomains` 为空，无外网数据外泄风险。
- **子进程隔离与安全加固**：裸机 LibreOffice 自动禁宏、拦截外部链接回连，并剥离敏感环境变量。
- **SSRF 防护与密钥脱敏**：拦截云元数据地址、内嵌凭据 URL、路径穿越与非 HTTP(S) 协议，所有日志与错误信息均自动脱敏。
