# 企业邮件档案与记忆引擎（`ext-mail-archive`）

`ext-mail-archive` 是 FDBase 官方纯外置只读企业邮件归档与记忆引擎插件（ADR-0014），面向外贸、B2B 销售与法务合规团队，将分散在员工邮箱中的询盘、报价、订单承诺与附件沉淀为可审计、可检索、可联动的企业活记忆。

## 核心能力

- **全企业邮多源采集**：统一 `MailSourceDriver` 抽象，原生适配腾讯企业邮、阿里企业邮、网易企业邮（自动发 RFC 2971 `ID` 命令）、263/Coremail（`BODY.PEEK[]` 不改未读状态、`UIDVALIDITY` 零正文自愈、多语言中文文件夹探测），并支持 M365 Graph Delta、Gmail History、企业被动归档（归档抄送箱 / SMTP Journaling）及 `.eml`/`.mbox` 历史冷启动导入。
- **热冷双轨防雪崩回填**：零 Redis、零 Kafka，基于 PG17 `app_ext_mail_archive.mail_sync_jobs`（`FOR UPDATE SKIP LOCKED`）分轨调度——新邮箱最近 30 天热邮件秒级上线，历史年份按 500-UID 链式单切片低优回填。
- **单趟流式 MIME → S3 CAS 去重**：纯 Go（`CGO_ENABLED=0`）宽松许可栈，单并发 Worker 峰值内存 `≤ 4 MiB`（支持 128 MiB 单封）；完美修复 `GBK`/`GB18030`/`Big5`/`Shift-JIS` 与畸形 RFC 2047 乱码；内置防伪造 `Message-ID` 碰撞、先 Inbox 后 Sent 补全 BCC、先 Sent 后 Inbox 升级 `full_dkim` 存证与 24 小时 CAS GC 冷静期。
- **单存多权零信任隔离**：全租户 18 张表独占隔离于 PG17 `app_ext_mail_archive`（0 张主库 `public` 表），跨 Space 抄送不分裂线程，严格执行 BCC 五重防线、公开 `#频道` 零泄密与先审后读。
- **读写物理分离**：本插件不持有任何 SMTP 外发能力，一切业务回复均经 L1 HITL 审批后由 `channel-email` 受控外发。

## 开源许可说明

本插件采用纯 **Apache-2.0** 协议开源。历史遗留 `.pst`/`.ost` 文件请通过进程外转换工具转为标准 `.eml` 或 `.mbox` 后导入，主二进制绝不链接任何 GPL/AGPL 库。
