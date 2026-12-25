# FDBase Tencent Meeting Browser Companion (Mode 3)

Dual-form browser companion (**Chrome MV3 Extension** + **Single-File Tampermonkey / Violentmonkey Userscript**) for zero-cookie, user-initiated capture of Tencent Meeting cloud recording transcripts, AI minutes, and chapters into FDBase (`ext-tencent-meeting`).

## Security & Compliance Guarantees

1. **Zero Tencent Cookie / Auth Exfiltration**:
   - Neither the Chrome extension nor the userscript ever reads `document.cookie`, `chrome.cookies`, `Authorization`, `csrf`, or Tencent session headers.
   - `inject-main.js` runs in `world: "MAIN"` at `document_start`, passively observes responses from `meeting.tencent.com/wemeet-cloudrecording-webapi/...`, and extracts **only allowlisted business fields** before posting to `content.js` on a strict origin-scoped `postMessage` channel.
2. **Minimal MV3 Permissions**:
   - `host_permissions`: strictly `["https://meeting.tencent.com/*"]`.
   - `optional_host_permissions`: `["https://*/*", "http://localhost/*", "http://127.0.0.1/*"]`, requested dynamically only for the user's configured FDBase server origin when saved in the popup.
   - Never requests `<all_urls>` or `cookies`.
3. **Dual-Channel Capture & Polite Pagination**:
   - **Primary**: Passive `fetch` / `XMLHttpRequest` capture of `wemeet-cloudrecording-webapi/v1/minutes/detail` (`start_pid` pagination & `more` flag), AI summary, chapters, and recording metadata. If `more === true`, remaining pages are fetched politely with randomized `300–600ms` backoff using browser-native same-origin requests.
   - **Fallback**: If API capture is missing or incomplete, `content.js` runs a `75%`-viewport step virtual-list scroll with `MutationObserver` and `Map` deduplication (preferring `data-pid`, falling back to `${ms}|${speaker}|${text.slice(0,32)}`), always restoring the user's original scroll position.
4. **Permissions & PIPL Consent Signaling**:
   - Password-protected share pages must be unlocked normally by the user before the push button activates.
   - Detects "download disabled" / view-only indicators and reports `source_permissions.download_allowed` accurately (`true` / `false`), enforced server-side by `allow_download_disabled_companion`.
   - Requires explicit user consent confirmation (`consent_ack: true`, `consent_mode`, `retention_policy`) prior to every push.
   - Authenticates to FDBase solely with the user's minimum-scope PAT (`Authorization: Bearer <FDBASE_PAT>`) and deterministic `X-Idempotency-Key` at `POST {fdbaseUrl}/api/v1/ext/routes/ext-tencent-meeting/ingest/browser`.
   - Transient network/5xx errors are persisted in an offline retry queue (`chrome.storage.local` / `GM_setValue`) with exponential backoff.

## Installation

### Option A: Chrome MV3 Extension (Unpacked)

1. Open `chrome://extensions` and enable **Developer mode**.
2. Click **Load unpacked** and select `ext-tencent-meeting/companion/chrome-mv3/`.
3. Click the extension icon in the toolbar, enter your FDBase server URL (e.g. `https://box.fdbase.com`), minimum-scope PAT, target Space slug, and default consent mode, then click **保存并授权域名**.
4. Open any Tencent Meeting cloud recording page (`https://meeting.tencent.com/cw/...` or `/crm/...`), confirm consent in the bottom-right **FDBase 伴侣** drawer, and push.

### Option B: Tampermonkey / Violentmonkey Userscript

1. Install Tampermonkey or Violentmonkey in your browser.
2. Install `ext-tencent-meeting/companion/userscript/fdbase-tencent-meeting.user.js` directly (or download it from your FDBase plugin workbench at `/api/v1/ext/routes/ext-tencent-meeting/companion/userscript.js`).
3. Open a Tencent Meeting recording page, click **FDBase 伴侣** (or the userscript menu command), configure your FDBase URL & PAT, check the consent confirmation, and push.

## Testing

Run the built-in Node test suite (Node 20+):

```bash
node --test ext-tencent-meeting/companion/companion.test.mjs
```
