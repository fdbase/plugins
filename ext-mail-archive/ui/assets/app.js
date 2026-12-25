import { MailHostRPC } from "./rpc.js";

const rpc = new MailHostRPC();

const state = {
  activeTab: "timeline",
  threads: [],
  selectedMessage: null,
  approvals: [],
  activeDraft: null,
  pendingPayload: null,
};

const SAFE_BITMAP_MIMES = new Set(["image/png", "image/jpeg", "image/gif", "image/webp"]);
const SAFE_BASE64_RE = /^[A-Za-z0-9+/=\r\n]+$/;
const MAX_HYDRATED_B64_CHARS = 6 * 1024 * 1024;

async function hydrateProxiedImages(srcdoc, cidProxyIds, externalProxyUrls) {
  let hydrated = srcdoc || "";
  if (!hydrated) return "";
  if (Array.isArray(cidProxyIds)) {
    for (const id of cidProxyIds) {
      if (typeof id !== "string" || !/^[a-zA-Z0-9._:-]{1,128}$/.test(id)) continue;
      try {
        const res = await rpc.api("GET", `/cid-bitmaps/${encodeURIComponent(id)}`);
        if (!res || !SAFE_BITMAP_MIMES.has(res.mime) || typeof res.base64 !== "string") continue;
        if (res.base64.length === 0 || res.base64.length > MAX_HYDRATED_B64_CHARS || !SAFE_BASE64_RE.test(res.base64)) continue;
        // Use verified raster data: URI so inner opaque-origin srcdoc iframe renders reliably under img-src data:.
        const safeDataUrl = `data:${res.mime};base64,${res.base64.replace(/[\r\n]/g, "")}`;
        hydrated = hydrated.replaceAll(`data-cid-proxy-id="${id}"`, `src="${safeDataUrl}"`);
      } catch {
        // Fail closed: skip any cid asset that fails validation or download.
      }
    }
  }
  if (Array.isArray(externalProxyUrls)) {
    for (const url of externalProxyUrls) {
      if (typeof url !== "string" || !(url.startsWith("https://") || url.startsWith("http://"))) continue;
      try {
        const res = await rpc.api("POST", "/proxy-image", { body: { url } });
        if (!res || !SAFE_BITMAP_MIMES.has(res.mime) || typeof res.base64 !== "string") continue;
        if (res.base64.length === 0 || res.base64.length > MAX_HYDRATED_B64_CHARS || !SAFE_BASE64_RE.test(res.base64)) continue;
        const safeDataUrl = `data:${res.mime};base64,${res.base64.replace(/[\r\n]/g, "")}`;
        hydrated = hydrated.replaceAll(`data-proxy-external-src="${url}"`, `src="${safeDataUrl}"`);
      } catch {
        // Fail closed: leave external image unrendered if proxy rejects or fails.
      }
    }
  }
  return hydrated;
}

const el = (id) => document.getElementById(id);

function showAlert(text, variant = "", diagnostic = "") {
  const box = el("global-alert");
  const txt = el("global-alert-text");
  const l2 = el("global-alert-l2");
  const diag = el("global-alert-diag");
  if (!text) {
    box.hidden = true;
    return;
  }
  box.className = "mail-alert" + (variant ? ` is-${variant}` : "");
  txt.textContent = text;
  if (diagnostic) {
    diag.textContent = diagnostic;
    l2.hidden = false;
  } else {
    l2.hidden = true;
    diag.textContent = "";
  }
  box.hidden = false;
}

function switchTab(tabName) {
  state.activeTab = tabName;
  document.querySelectorAll(".mail-tab").forEach((btn) => {
    const active = btn.dataset.tab === tabName;
    btn.classList.toggle("is-active", active);
    btn.setAttribute("aria-selected", active ? "true" : "false");
  });
  document.querySelectorAll(".mail-panel").forEach((panel) => {
    panel.classList.toggle("is-active", panel.id === `panel-${tabName}`);
  });
  if (tabName === "approvals") loadApprovals();
}

function renderTimelineList(items) {
  const list = el("timeline-list");
  list.textContent = "";
  if (!items || items.length === 0) {
    const empty = document.createElement("div");
    empty.className = "mail-empty";
    empty.textContent = "暂无客户往来记录";
    list.appendChild(empty);
    return;
  }
  for (const item of items) {
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "mail-item" + (state.selectedMessage && state.selectedMessage.id === item.id ? " is-selected" : "");
    btn.addEventListener("click", () => openMessage(item.id));

    const row = document.createElement("div");
    row.className = "mail-item-row";

    const subj = document.createElement("span");
    subj.className = "mail-item-subject";
    subj.textContent = item.subject || "无主题往来";

    const tm = document.createElement("span");
    tm.className = "mail-item-time";
    tm.textContent = item.human_time || "";

    row.append(subj, tm);
    btn.appendChild(row);

    const summary = document.createElement("div");
    summary.className = "mail-item-summary";
    summary.textContent = item.summary || item.sender_name || "";
    btn.appendChild(summary);

    if (item.delegated_access || item.quarantined || item.auth_warning) {
      const badges = document.createElement("div");
      badges.className = "mail-attachments";
      if (item.delegated_access) badges.appendChild(makeBadge("经授权查看", ""));
      if (item.quarantined) badges.appendChild(makeBadge("敏感内容已隔离", "danger"));
      if (item.auth_warning) badges.appendChild(makeBadge("发件人身份存疑", "warning"));
      btn.appendChild(badges);
    }
    list.appendChild(btn);
  }
}

function makeBadge(label, variant) {
  const span = document.createElement("span");
  span.className = "mail-badge" + (variant ? ` is-${variant}` : "");
  span.textContent = label;
  return span;
}

async function loadTimeline() {
  try {
    showAlert("");
    const q = el("entity-filter-input").value.trim();
    const res = await rpc.api("GET", "/threads", { query: q ? { entity_query: q } : undefined });
    state.threads = (res && res.items) || [];
    renderTimelineList(state.threads);
  } catch (err) {
    showAlert(err.message, "warning", err.diagnostic);
  }
}

async function openMessage(messageId, allowExternalImages = false) {
  try {
    showAlert("");
    const res = await rpc.api("GET", `/messages/${encodeURIComponent(messageId)}`, {
      query: allowExternalImages ? { allow_images: "1" } : undefined,
    });
    state.selectedMessage = res;
    el("reader-subject").textContent = res.subject || "无主题往来";
    el("reader-meta").textContent = `${res.from_display || ""} · ${res.human_time || ""}`;
    el("btn-draft-reply").hidden = Boolean(res.quarantined);

    const secBanner = el("reader-security-banner");
    if (res.quarantined) {
      el("reader-security-text").textContent = "敏感内容已隔离：检测到可疑诱导指令，已自动阻断智能摘要与自动流程。";
      secBanner.hidden = false;
    } else if (res.auth_warning) {
      el("reader-security-text").textContent = "发件人身份存疑：发件域验证未通过或存在相似仿冒域名，请谨慎核实。";
      secBanner.hidden = false;
    } else {
      secBanner.hidden = true;
    }

    el("reader-image-banner").hidden = !(res.blocked_external_images > 0 && !allowExternalImages);
    // Hydrate >=64 KiB cid bitmaps & opt-in proxied external images via cookie-free api_proxy -> verified raster data: URIs.
    const hydratedSrcdoc = await hydrateProxiedImages(
      res.safe_srcdoc || "",
      res.proxied_cid_bitmaps || [],
      allowExternalImages ? (res.proxied_external_images || []) : []
    );
    el("mail-body-frame").srcdoc = hydratedSrcdoc;

    renderAttachments(res.attachments || []);
    el("reader-l2-body").textContent = res.evidence_summary || "原始凭证已通过完整性校验。";
  } catch (err) {
    showAlert(err.message, "warning", err.diagnostic);
  }
}

function renderAttachments(list) {
  const container = el("reader-attachments");
  container.textContent = "";
  for (const att of list) {
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "mail-btn" + (att.blocked_executable ? " is-danger" : "");
    btn.disabled = Boolean(att.blocked_executable);
    btn.textContent = att.blocked_executable
      ? `已拦截高危附件：${att.filename}`
      : `预览附件：${att.filename}`;
    if (!att.blocked_executable) {
      btn.addEventListener("click", async () => {
        try {
          if (att.preview_uri) {
            await rpc.openResourceDrawer(att.preview_uri, att.filename);
          }
        } catch (err) {
          showAlert(err.message, "warning", err.diagnostic);
        }
      });
    }
    container.appendChild(btn);
  }
}

async function runSearch(event) {
  event.preventDefault();
  const q = el("search-query").value.trim();
  if (!q) return;
  try {
    showAlert("");
    const res = await rpc.api("GET", "/search", { query: { q } });
    const container = el("search-results");
    container.textContent = "";
    const hits = (res && res.items) || [];
    if (hits.length === 0) {
      const empty = document.createElement("div");
      empty.className = "mail-empty";
      empty.textContent = "未找到匹配的客户往来记录";
      container.appendChild(empty);
      return;
    }
    for (const hit of hits) {
      const card = document.createElement("button");
      card.type = "button";
      card.className = "mail-item";
      card.addEventListener("click", () => {
        switchTab("timeline");
        openMessage(hit.message_id);
      });
      const row = document.createElement("div");
      row.className = "mail-item-row";
      const title = document.createElement("span");
      title.className = "mail-item-subject";
      title.textContent = hit.subject || "无主题往来";
      const tm = document.createElement("span");
      tm.className = "mail-item-time";
      tm.textContent = hit.human_time || "";
      row.append(title, tm);

      const snippet = document.createElement("div");
      snippet.className = "mail-item-summary";
      snippet.textContent = hit.snippet || "";
      card.append(row, snippet);
      if (hit.delegated_access) {
        card.appendChild(makeBadge("经授权查看", ""));
      }
      container.appendChild(card);
    }
  } catch (err) {
    showAlert(err.message, "warning", err.diagnostic);
  }
}

async function loadApprovals() {
  try {
    const res = await rpc.api("GET", "/approvals/pending");
    state.approvals = (res && res.items) || [];
    const list = el("approval-list");
    list.textContent = "";
    if (state.approvals.length === 0) {
      el("approval-editor").hidden = true;
      const empty = document.createElement("div");
      empty.className = "mail-empty";
      empty.textContent = "当前没有待确认发送的回复草稿";
      list.appendChild(empty);
      return;
    }
    for (const draft of state.approvals) {
      const card = document.createElement("button");
      card.type = "button";
      card.className = "mail-item";
      card.addEventListener("click", () => selectDraft(draft));
      const title = document.createElement("div");
      title.className = "mail-item-subject";
      title.textContent = draft.subject || "AI 回复草稿";
      const sub = document.createElement("div");
      sub.className = "mail-item-summary";
      sub.textContent = `收件人：${(draft.to || []).join(", ")}`;
      card.append(title, sub);
      list.appendChild(card);
    }
    selectDraft(state.approvals[0]);
  } catch (err) {
    showAlert(err.message, "warning", err.diagnostic);
  }
}

function selectDraft(draft) {
  state.activeDraft = draft;
  el("approval-editor").hidden = false;
  el("apr-to").value = (draft.to || []).join(", ");
  el("apr-cc").value = (draft.cc || []).join(", ");
  el("apr-price").value = draft.quoted_price || "";
  el("apr-body").value = draft.body_markdown || "";
  el("apr-evidence").textContent = draft.evidence_label ? `引用依据：${draft.evidence_label}` : "";
  updateExternalDomainIndicator();
}

function parseAddressList(raw) {
  return String(raw || "")
    .split(",")
    .map((s) => s.trim().toLowerCase())
    .filter(Boolean);
}

function findUnverifiedExternalRecipients(draft, editedTo, editedCc) {
  const allowed = new Set((draft && draft.verified_participants || []).map((s) => s.toLowerCase()));
  const all = [...editedTo, ...editedCc];
  return all.filter((addr) => addr.includes("@") && !allowed.has(addr));
}

function updateExternalDomainIndicator() {
  if (!state.activeDraft) return;
  const unverified = findUnverifiedExternalRecipients(
    state.activeDraft,
    parseAddressList(el("apr-to").value),
    parseAddressList(el("apr-cc").value)
  );
  el("approval-domain-badge").hidden = unverified.length === 0;
}

async function submitApprovalDecision(decision, confirmedExternal = false) {
  if (!state.activeDraft) return;
  const toList = parseAddressList(el("apr-to").value);
  const ccList = parseAddressList(el("apr-cc").value);
  const payload = {
    decision,
    to: toList,
    cc: ccList,
    quoted_price: el("apr-price").value.trim(),
    body_markdown: el("apr-body").value,
    confirmed_new_external: confirmedExternal,
  };

  if (decision === "approved" && !confirmedExternal) {
    const unverified = findUnverifiedExternalRecipients(state.activeDraft, toList, ccList);
    if (unverified.length > 0) {
      state.pendingPayload = payload;
      el("ext-modal-desc").textContent = `以下收件人不在原往来参与者或已绑定客户联系人中，请核对域名拼写以防外泄：${unverified.join("、")}`;
      el("external-domain-modal").hidden = false;
      return;
    }
  }

  try {
    await rpc.api("POST", `/approvals/${encodeURIComponent(state.activeDraft.id)}/decide`, { body: payload });
    el("external-domain-modal").hidden = true;
    state.pendingPayload = null;
    showAlert(decision === "approved" ? "已批准并提交发送，完成后将自动记入往来时间轴" : "已退回该回复草稿");
    await loadApprovals();
  } catch (err) {
    showAlert(err.message, "warning", err.diagnostic);
  }
}

async function submitMailboxConnect(event) {
  event.preventDefault();
  try {
    await rpc.api("POST", "/mailboxes", {
      body: {
        provider_preset: el("cfg-provider").value,
        mailbox_address: el("cfg-email").value.trim(),
        archive_scope: el("cfg-scope").value,
        exclusion_preset: el("cfg-exclusion").value,
        advanced: {
          auth_mode: el("l2-auth-mode").value,
          imap_host: el("l2-imap-host").value.trim(),
          sent_folder: el("l2-sent-folder").value.trim(),
          internal_allowlist: el("l2-internal-allowlist").value.trim(),
        },
      },
    });
    showAlert("邮箱配置已保存，正在优先同步最近 30 天往来记录");
    switchTab("timeline");
    await loadTimeline();
  } catch (err) {
    showAlert(err.message, "warning", err.diagnostic);
  }
}

function bindEvents() {
  document.querySelectorAll(".mail-tab").forEach((btn) => {
    btn.addEventListener("click", () => switchTab(btn.dataset.tab));
  });
  el("btn-refresh-timeline").addEventListener("click", loadTimeline);
  el("entity-filter-input").addEventListener("keydown", (e) => {
    if (e.key === "Enter") loadTimeline();
  });
  el("btn-load-images").addEventListener("click", () => {
    if (state.selectedMessage) openMessage(state.selectedMessage.id, true);
  });
  el("btn-draft-reply").addEventListener("click", async () => {
    if (!state.selectedMessage) return;
    try {
      await rpc.api("POST", `/messages/${encodeURIComponent(state.selectedMessage.id)}/draft-reply`);
      switchTab("approvals");
    } catch (err) {
      showAlert(err.message, "warning", err.diagnostic);
    }
  });
  el("search-form").addEventListener("submit", runSearch);
  el("apr-to").addEventListener("input", updateExternalDomainIndicator);
  el("apr-cc").addEventListener("input", updateExternalDomainIndicator);
  // Prevent accidental single-Enter submission inside approval form.
  el("approval-editor").addEventListener("submit", (e) => e.preventDefault());
  el("btn-approve-send").addEventListener("click", () => submitApprovalDecision("approved", false));
  el("btn-reject-draft").addEventListener("click", () => submitApprovalDecision("rejected", false));
  el("btn-cancel-ext-send").addEventListener("click", () => {
    el("external-domain-modal").hidden = true;
    state.pendingPayload = null;
  });
  el("btn-confirm-ext-send").addEventListener("click", () => submitApprovalDecision("approved", true));
  el("connect-form").addEventListener("submit", submitMailboxConnect);
}

async function boot() {
  bindEvents();
  try {
    await rpc.syncTheme();
    await loadTimeline();
  } catch (err) {
    showAlert(err.message, "warning", err.diagnostic);
  }
}

boot();
