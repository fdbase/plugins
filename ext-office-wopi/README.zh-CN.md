# Office 在线预览与协同编辑 (WOPI)（`ext-office-wopi`）

基于标准 **WOPI（Web Application Open Platform Interface）** 协议的 FDBase 重型 Office 高保真预览与多人实时协同编辑插件。

默认推荐 **Collabora Online（CODE / Enterprise，MPL-2.0）**，同时支持 **ONLYOFFICE Docs（强制 `>= 10.0.0`，AGPLv3 独立容器隔离）**，以独立非特权 Sidecar 进程通过 `ext/wire` v2 接入 FDBase。

## 支持格式

- **文档**：`.docx`、`.doc`、`.odt`
- **表格**：`.xlsx`、`.xls`、`.xlsm`、`.ods`
- **演示文稿**：`.pptx`、`.ppt`、`.odp`

## 核心架构：三地址分离（彻底根治 NAT Hairpin）

在容器化与企业内网私有化部署中，浏览器、FDBase 后端与 Office 引擎往往位于不同网络平面，混用单一地址极易触发 NAT 回流（NAT Hairpin）或内外网 DNS 分裂故障。本插件强制区分**三个独立地址**：

| 配置项 | 通信方向 | 示例 | 作用说明 |
| :--- | :--- | :--- | :--- |
| `engine_public_url` | 浏览器 → Office 引擎 | `https://office.example.com` | 替换 Discovery 返回的内部主机，供前端以 HTML `<form method="POST">` 在 iframe 中安全拉起编辑器。 |
| `engine_internal_url` | `ext-office-wopi` → Office 引擎 | `http://collabora:9980` | 经容器内网直连拉取 `/hosting/discovery` XML 与健康/版本探针，零公网绕行。 |
| `wopi_callback_base_url` | Office 引擎 → `ext-office-wopi` | `http://ext-office-wopi:8092` | 拼接为 `WOPISrc` 参数，让 Collabora / ONLYOFFICE 通过内网直接回调 `CheckFileInfo`/`GetFile`/`PutFile` 与锁接口。 |

### 独立 HTTPS 子域与 HostOnly Cookie 隔离要求

- 务必为 `engine_public_url` 分配**独立 HTTPS 子域**（例如 `https://office.example.com`），与 FDBase 主站（例如 `https://app.example.com`）严格隔离。
- FDBase 主站会话 Cookie 必须保持 **HostOnly**（切勿设置宽泛的 `Domain=.example.com`），确保 Office 编辑器 iframe 无法接触主站登录态。
- 在 FDBase 服务端将 `engine_public_url` 加入 `FDBASE_ALLOWED_UI_ENTRY_ORIGINS`，使响应头 CSP `frame-src` 与 `form-action` 放行标准 WOPI POST 表单启动。
- `access_token` 使用 HMAC-SHA256 签发短效令牌，强绑定 `{file_id, user_id, can_write, vfs_ticket, exp}`，仅通过 POST 表单字段提交，**绝不拼入 URL Query，也绝不打印明文日志**。

## 引擎配置与部署

### 方案一：Collabora Online（默认推荐，MPL-2.0）

1. 直接使用本目录提供的 [`compose.office-wopi.yml`](./compose.office-wopi.yml) 一键拉起 `collabora/code` 与 `ext-office-wopi` 内网编排。
2. 在 Collabora 环境变量中正确配置 `aliasgroup1`（放行 `wopi_callback_base_url` 内网回调来源）。
3. **中文字体热加载（`remote_font_config`）**：无需重新构建 Collabora 镜像，只需将思源黑体/宋体（Noto CJK）或企业授权字体与本目录示例 [`fonts-manifest.json`](./fonts-manifest.json) 托管至内网静态文件服务，并在 Collabora `extra_params` 中启用 `--o:remote_font_config.url=...`，即可自动热加载中文字体，彻底避免中文排版方块乱码。

### 方案二：ONLYOFFICE Docs（`>= 10.0.0` 安全红线与 AGPLv3 容器隔离）

- **`>= 10.0.0` 强制安全版本红线**：当 `engine_kind` 设为 `onlyoffice` 时，`ext-office-wopi` 会在启动探测、状态检查及会话创建阶段校验引擎版本，**显式拒绝任何 `< 10.0.0` 版本**（彻底阻断存在 Rapid7 提权链风险的 `9.4.x` 版本）。该下限为硬安全底线，不可通过配置下调绕过。
- **AGPLv3 物理容器隔离**：`onlyoffice/documentserver:10.0` 仅作为独立外部容器通过标准 HTTP WOPI 协议通信（需开启 `WOPI_ENABLED=true`）；本插件自身保持纯 Apache-2.0 协议。
- 取消 [`compose.office-wopi.yml`](./compose.office-wopi.yml) 中 `onlyoffice` 段的注释，并将 `engine_kind` 设为 `"onlyoffice"` 即可切换。

## 安全机制与多端体验

- **默认只读保护**：`allow_edit` 默认为 `false`（仅预览）。开启编辑后，最终写权限仍严格取 `UserRBAC ∩ SpaceACL ∩ allow_edit` 交集。
- **完整 WOPI 锁表与乐观锁回写**：支持 `LOCK`、`GET_LOCK`、`REFRESH_LOCK`、`UNLOCK`、`UNLOCK_AND_RELOCK`（30 分钟锁过期、锁冲突严格返回 `409 Conflict` + `X-WOPI-Lock` 响应头）；`PutFile` 直接流式 `PUT` 回写 FDBase `vfs-stream/{ticket}` 并携带 `X-Expected-SHA256` 乐观锁，写回成功后刷新并返回 `X-WOPI-ItemVersion`。
- **移动端优雅降级**：声明 `platforms: ["web", "desktop"]` 及完整中英文 `mobile_fallback` 降级卡片，FDBase 移动端自动展示原生降级提示卡，不强行加载重型 iframe。

## 权限与网络说明

- **联网范围**：零公网外联需求（`egressDomains: []`），完全适配气隙内网；仅连接管理员配置的内网 WOPI 引擎与 FDBase 主服务。
- **密钥安全**：`wopi_token_secret` 标注 `x-secret: true`，由 FDBase L1 Vault 加密托管。
