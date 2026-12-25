# Third-Party Notices

This extension (`ext-dify-runtime`) is licensed under the Apache License, Version 2.0.
It contains zero source code copied from the `langgenius/dify` main repository.

The runtime is protocol-compatible with `.difypkg` plugin packages and the `dify_plugin`
Python SDK NDJSON stdin/stdout protocol, and includes design references and third-party
libraries governed by the licenses listed below.

---

## 1. Protocol & Environment Allowlist Reference

### `langgenius/dify-plugin-daemon`
- **Repository**: https://github.com/langgenius/dify-plugin-daemon
- **License**: Apache License, Version 2.0
- **Copyright**: Copyright 2025 LangGenius, Inc.
- **Notice (Apache-2.0 Section 4(b) / 4(c))**:
  - `ext-dify-runtime/internal/runner/env.go` adapts the subprocess environment allowlist
    pattern (`pluginCommandEnvAllowlist` and dual-case proxy injection) from
    `dify-plugin-daemon/internal/core/local_runtime/subprocess.go`, modified for FDBase
    UID `10002` isolation, `.master.key` path blocking, and mandatory `netsec` proxy binding.
  - `ext-dify-runtime/internal/runner/protocol.go` implements a clean-room Go codec
    compatible with the Apache-2.0 `dify-plugin-daemon` NDJSON universal event and
    full-duplex backwards-invocation wire envelope (`heartbeat`, `log`, `error`, `session`,
    `request`, `backwards_response`).

---

## 2. Go Module Dependencies

### `github.com/fdbase/fdbase/server/pkg/extsdk`
- **License**: Apache License, Version 2.0
- **Copyright**: Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.

### `github.com/coder/websocket`
- **License**: ISC License
- **Repository**: https://github.com/coder/websocket

### `go.yaml.in/yaml/v3`
- **License**: MIT License and Apache License, Version 2.0
- **Repository**: https://github.com/yaml/go-yaml

---

## 3. Container Base & Python Tooling (Tier D OCI Image)

- **Debian / `python:3.12-slim`**: Python Software Foundation License & Debian DFSG packages.
- **`uv` (Astral)**: Dual-licensed under Apache License, Version 2.0 or MIT License
  (https://github.com/astral-sh/uv).

---

## 4. Trademark Notice

"Dify" is a trademark of LangGenius, Inc. This runtime is an independent Apache-2.0
implementation for the FDBase ecosystem that supports running `.difypkg` plugin packages
and is not affiliated with or endorsed by LangGenius, Inc.
