# Third-Party Notices

This extension (`ext-js-connectors`) is licensed under the Apache License, Version 2.0.
All first-party source code in `ext-js-connectors/src/` and `ext-js-connectors/test/` is
100% clean-room, authored under Apache-2.0, with zero proprietary or Sustainable Use License
(SUL) source code or dependencies.

---

## 1. Zero-SUL & Clean-Room Compliance Statement

- `ext-js-connectors` does **not** bundle, install, depend on, or redistribute `n8n-workflow`,
  `n8n-core`, `n8n-nodes-base`, `@n8n/n8n-nodes-langchain`, or any package governed by
  `LicenseRef-n8n-sustainable-use` (SUL) or proprietary Enterprise licenses.
- `src/adapters/n8n-shim/clean-n8n-workflow.ts` is an independent, clean-room Apache-2.0
  implementation of the minimal public interface contracts (`NodeOperationError`,
  `NodeApiError`, `ApplicationError`, `jsonParse`, `deepCopy`, `NodeConnectionTypes`,
  `BINARY_ENCODING`) required by MIT/Apache-2.0 third-party community `n8n-nodes-*` packages.
- `src/spdx-guard.ts` enforces a strict OSI permissive SPDX license allowlist across every
  direct and transitive dependency before any connector package is loaded or executed.

---

## 2. Development Tooling Dependencies

### `typescript`
- **License**: Apache License, Version 2.0
- **Repository**: https://github.com/microsoft/TypeScript

### `@types/node`
- **License**: MIT License
- **Repository**: https://github.com/DefinitelyTyped/DefinitelyTyped

---

## 3. Container Base Image & Package Managers (Tier D OCI Image)

- **Node.js (`node:22-slim`, Debian bookworm glibc)**: MIT License (Node.js) and Debian DFSG packages.
- **`pnpm` (via Corepack)**: MIT License (https://github.com/pnpm/pnpm).

---

## 4. Optional User-Installed Connector Packages

Users may optionally install third-party MIT/Apache-2.0 connector packages at deployment time
into the UID `10002` data directory:

- **`@activepieces/piece-*` community pieces**: MIT License (https://github.com/activepieces/activepieces).
- **Third-party community `n8n-nodes-*` packages**: Governed by each community author's OSI
  permissive license (`MIT`, `Apache-2.0`, `ISC`, `BSD-2-Clause`, `BSD-3-Clause`, `0BSD`,
  `BlueOak-1.0.0`, `CC0-1.0`, `Unlicense`), strictly verified by `src/spdx-guard.ts`.

---

## 5. Trademark Notice

"Activepieces" and "n8n" are trademarks of their respective owners. This runtime is an
independent Apache-2.0 implementation for the FDBase ecosystem that supports loading
permissively licensed Activepieces pieces and community connector packages and is not
affiliated with or endorsed by Activepieces or n8n GmbH.
