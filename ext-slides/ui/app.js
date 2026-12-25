import { SlidesHostClient } from "./rpc.js";
import { createSampleDeck, deckToMarkdown, markdownToDeck } from "./codec.js";

const STORAGE_KEY = "fdbase.ext-slides.standalone.v1";

const host = new SlidesHostClient();
const state = {
  deck: loadStandaloneDeck(),
  activeIdx: 0,
  view: "cards",
  presenting: false,
  gridOpen: false,
  notesOpen: false,
  presentStartMs: 0,
  clockTimer: null,
  hostContext: null,
};

const el = (id) => document.getElementById(id);

function loadStandaloneDeck() {
  try {
    const raw = window.localStorage.getItem(STORAGE_KEY);
    if (raw) {
      const parsed = JSON.parse(raw);
      if (parsed && Array.isArray(parsed.slides) && parsed.slides.length > 0) return parsed;
    }
  } catch {
    // Opaque sandboxed iframe blocks localStorage; fall back safely.
  }
  return createSampleDeck();
}

function persistStandaloneDeck() {
  try {
    window.localStorage.setItem(STORAGE_KEY, JSON.stringify(state.deck));
  } catch {
    // Expected inside sandbox="allow-scripts allow-forms" iframe.
  }
}

function showStatus(msg) {
  const bar = el("status-bar");
  bar.textContent = msg;
  bar.hidden = false;
  clearTimeout(showStatus._t);
  showStatus._t = setTimeout(() => { bar.hidden = true; }, 3200);
}

function activeCard() {
  if (!state.deck.slides.length) state.deck.slides.push({ id: "card_1", layout: "cover", title: "New Slide", slots: {} });
  if (state.activeIdx >= state.deck.slides.length) state.activeIdx = state.deck.slides.length - 1;
  if (state.activeIdx < 0) state.activeIdx = 0;
  return state.deck.slides[state.activeIdx];
}

function skinClass() {
  const p = (state.deck.theme && state.deck.theme.preset) || "paper";
  return p === "obsidian" ? "deck-skin-obsidian" : p === "brand" ? "deck-skin-brand" : "deck-skin-paper";
}

function node(tag, cls, text) {
  const n = document.createElement(tag);
  if (cls) n.className = cls;
  if (text !== undefined && text !== null) n.textContent = String(text);
  return n;
}

function renderSlideInto(target, card, index, total) {
  target.className = `sl-slide ${skinClass()}${target.id === "presenter-canvas" ? " sl-presenter-slide" : ""}`;
  target.replaceChildren();
  const sl = card.slots || {};

  if (card.layout === "cover") {
    const body = node("div", "sl-slide-body sl-layout-cover");
    body.append(node("div", "sl-accent-bar"));
    body.append(node("h1", "sl-slide-title", card.title || "Untitled"));
    if (sl.subtitle) body.append(node("p", "sl-slide-subtitle", sl.subtitle));
    if (sl.body) body.append(node("p", "", sl.body));
    target.append(body);
  } else if (card.layout === "section") {
    const body = node("div", "sl-slide-body sl-layout-section");
    body.append(node("h1", "sl-slide-title", card.title || "Section"));
    if (sl.subtitle) body.append(node("p", "sl-slide-subtitle", sl.subtitle));
    if (sl.body) body.append(node("p", "", sl.body));
    target.append(body);
  } else if (card.layout === "quote") {
    if (card.title) target.append(node("div", "sl-muted", card.title));
    const body = node("div", "sl-slide-body");
    const box = node("blockquote", "sl-quote-box");
    const qObj = sl.quote || { text: sl.body || "Add quote text..." };
    box.append(node("p", "sl-quote-text", `“${qObj.text || ""}”`));
    if (qObj.author || qObj.role) {
      box.append(node("div", "sl-quote-author", `— ${qObj.author || ""}${qObj.role ? `, ${qObj.role}` : ""}`));
    }
    body.append(box);
    target.append(body);
  } else {
    const head = node("div", "sl-slide-head");
    head.append(node("h2", "sl-slide-title", card.title || `Slide ${index + 1}`));
    if (sl.subtitle) head.append(node("p", "sl-slide-subtitle", sl.subtitle));
    target.append(head);

    const body = node("div", "sl-slide-body");
    if (card.layout === "two-col" || card.layout === "three-col") {
      const cols = Array.isArray(sl.columns) && sl.columns.length ? sl.columns : [sl.bullets || ["Add points..."]];
      const grid = node("div", `sl-cols ${card.layout === "three-col" ? "sl-cols-3" : "sl-cols-2"}`);
      cols.forEach((col) => {
        const panel = node("div", "sl-panel");
        const items = Array.isArray(col) ? col : [];
        if (items.length > 1) {
          panel.append(node("h3", "sl-panel-heading", items[0]));
          const ul = node("ul", "sl-list");
          items.slice(1).forEach((it) => ul.append(node("li", "", it)));
          panel.append(ul);
        } else {
          const ul = node("ul", "sl-list");
          items.forEach((it) => ul.append(node("li", "", it)));
          panel.append(ul);
        }
        grid.append(panel);
      });
      body.append(grid);
    } else if (card.layout === "metric-strip") {
      const strip = node("div", "sl-metrics");
      (sl.metrics || []).forEach((m) => {
        const mc = node("div", "sl-metric-card");
        mc.append(node("div", "sl-metric-label", m.label || "Metric"));
        mc.append(node("div", "sl-metric-value", m.value || "0"));
        if (m.delta) mc.append(node("div", "sl-metric-delta", m.delta));
        strip.append(mc);
      });
      body.append(strip);
      if (sl.body) body.append(node("p", "sl-muted", sl.body));
    } else if (card.layout === "timeline") {
      const rail = node("div", "sl-timeline");
      (sl.timeline || []).forEach((t) => {
        const panel = node("div", "sl-panel");
        panel.append(node("div", "sl-timeline-date", `${t.date || ""}${t.status ? ` · ${t.status}` : ""}`));
        panel.append(node("h3", "sl-panel-heading", t.title || "Milestone"));
        if (t.description) panel.append(node("p", "sl-muted", t.description));
        rail.append(panel);
      });
      body.append(rail);
    } else if (card.layout === "split-media") {
      const split = node("div", "sl-split");
      const left = node("div", "");
      if (sl.body) left.append(node("p", "", sl.body));
      if (Array.isArray(sl.bullets) && sl.bullets.length) {
        const ul = node("ul", "sl-list");
        sl.bullets.forEach((b) => ul.append(node("li", "", b)));
        left.append(ul);
      }
      const right = node("div", "sl-media-box");
      const m = sl.media || {};
      if (m.url && /^data:image\/(png|jpeg|webp|gif);base64,/i.test(m.url)) {
        const img = document.createElement("img");
        img.className = "sl-media-img";
        img.src = m.url;
        img.alt = m.alt || "";
        right.append(img);
      }
      right.append(node("strong", "", m.caption || m.alt || "Media Slot"));
      if (m.url) right.append(node("span", "sl-muted", m.url));
      split.append(left, right);
      body.append(split);
    } else if (card.layout === "table-focus") {
      const t = sl.table || { headers: ["Column 1", "Column 2"], rows: [["Value A", "Value B"]] };
      const tbl = node("table", "sl-table");
      const thead = document.createElement("thead");
      const hr = document.createElement("tr");
      (t.headers || []).forEach((h) => hr.append(node("th", "", h)));
      thead.append(hr);
      const tbody = document.createElement("tbody");
      (t.rows || []).forEach((row) => {
        const tr = document.createElement("tr");
        row.forEach((cell) => tr.append(node("td", "", cell)));
        tbody.append(tr);
      });
      tbl.append(thead, tbody);
      body.append(tbl);
    }
    target.append(body);
  }

  const footer = node("div", "sl-slide-footer");
  footer.append(node("span", "", sl.footer || state.deck.title || ""));
  footer.append(node("span", "", `${index + 1} / ${total}`));
  target.append(footer);
}

function serializeStructuredField(card) {
  const sl = card.slots || {};
  switch (card.layout) {
    case "two-col":
    case "three-col":
      return (sl.columns || []).map((c) => c.join("\n")).join("\n---\n");
    case "metric-strip":
      return (sl.metrics || []).map((m) => `${m.label} | ${m.value} | ${m.delta || ""}`).join("\n");
    case "timeline":
      return (sl.timeline || []).map((t) => `${t.date} | ${t.title} | ${t.status || ""} | ${t.description || ""}`).join("\n");
    case "split-media": {
      const m = sl.media || {};
      const bullets = (sl.bullets || []).join("\n");
      return `URL: ${m.url || ""}\nCaption: ${m.caption || ""}\n---\n${bullets}`;
    }
    case "quote": {
      const q = sl.quote || {};
      return `${q.text || ""}\n---\n${q.author || ""} | ${q.role || ""}`;
    }
    case "table-focus": {
      const t = sl.table || { headers: [], rows: [] };
      return [t.headers.join(" | "), ...(t.rows || []).map((r) => r.join(" | "))].join("\n");
    }
    default:
      return (sl.bullets || []).join("\n");
  }
}

function structuredLabel(layout) {
  const map = {
    "two-col": "Columns (separate columns with ---)",
    "three-col": "Columns (separate columns with ---)",
    "metric-strip": "Metrics (Label | Value | Delta per line)",
    "timeline": "Milestones (Date | Title | Status | Description)",
    "split-media": "Media (URL/Caption then --- then bullets)",
    "quote": "Quote (Text then --- then Author | Role)",
    "table-focus": "Table (Header row, then data rows with |)",
  };
  return map[layout] || "Bullets (one per line)";
}

function applyStructuredField(card, text) {
  card.slots = card.slots || {};
  const lines = text.replace(/\r\n/g, "\n").split("\n");
  switch (card.layout) {
    case "two-col":
    case "three-col":
      card.slots.columns = text.split(/\n---\n/).map((b) => b.split("\n").map((l) => l.trim()).filter(Boolean));
      break;
    case "metric-strip":
      card.slots.metrics = lines.filter((l) => l.trim()).map((l) => {
        const p = l.split("|").map((s) => s.trim());
        return { label: p[0] || "KPI", value: p[1] || "0", delta: p[2] || "" };
      });
      break;
    case "timeline":
      card.slots.timeline = lines.filter((l) => l.trim()).map((l) => {
        const p = l.split("|").map((s) => s.trim());
        return { date: p[0] || "", title: p[1] || "", status: p[2] || "", description: p[3] || "" };
      });
      break;
    case "split-media": {
      const [metaPart, bulletPart = ""] = text.split(/\n---\n/);
      const media = { url: "", caption: "", alt: "", kind: "image" };
      for (const l of metaPart.split("\n")) {
        if (l.startsWith("URL:")) media.url = l.slice(4).trim();
        else if (l.startsWith("Caption:")) media.caption = l.slice(8).trim();
      }
      card.slots.media = media;
      card.slots.bullets = bulletPart.split("\n").map((l) => l.trim()).filter(Boolean);
      break;
    }
    case "quote": {
      const [qText, attrPart = ""] = text.split(/\n---\n/);
      const p = attrPart.split("|").map((s) => s.trim());
      card.slots.quote = { text: qText.trim(), author: p[0] || "", role: p[1] || "" };
      break;
    }
    case "table-focus": {
      const rows = lines.filter((l) => l.trim()).map((l) => l.split("|").map((c) => c.trim()));
      card.slots.table = rows.length ? { headers: rows[0], rows: rows.slice(1) } : { headers: [], rows: [] };
      break;
    }
    default:
      card.slots.bullets = lines.map((l) => l.trim()).filter(Boolean);
  }
}

function renderAll() {
  const card = activeCard();
  const total = state.deck.slides.length;
  el("deck-title-input").value = state.deck.title || "";
  el("theme-select").value = (state.deck.theme && state.deck.theme.preset) || "paper";
  el("slide-count-label").textContent = `${total} slide${total === 1 ? "" : "s"}`;

  // Outline
  const list = el("outline-list");
  list.replaceChildren();
  state.deck.slides.forEach((s, i) => {
    const btn = node("button", `sl-outline-item${i === state.activeIdx ? " is-active" : ""}`);
    btn.type = "button";
    const meta = node("div", "sl-outline-meta");
    meta.append(node("span", "", `#${i + 1}`), node("span", "", s.layout));
    btn.append(meta, node("div", "sl-outline-title", s.title || `Slide ${i + 1}`));
    btn.addEventListener("click", () => {
      state.activeIdx = i;
      renderAll();
    });
    list.append(btn);
  });

  // Stage & Inspector
  el("layout-select").value = card.layout;
  el("field-title").value = card.title || "";
  el("field-subtitle").value = (card.slots && card.slots.subtitle) || "";
  el("field-structured-label").textContent = structuredLabel(card.layout);
  el("field-structured").value = serializeStructuredField(card);
  el("field-body").value = (card.slots && card.slots.body) || "";
  el("field-footer").value = (card.slots && card.slots.footer) || "";
  el("field-notes").value = card.speakerNotes || "";
  renderSlideInto(el("stage-canvas"), card, state.activeIdx, total);

  // Markdown view preview
  if (state.view === "markdown") {
    el("md-preview-index").textContent = `${state.activeIdx + 1} / ${total}`;
    renderSlideInto(el("md-preview-canvas"), card, state.activeIdx, total);
  }

  // Presenter overlay
  if (state.presenting) {
    renderPresenter();
  }
  persistStandaloneDeck();
}

function renderPresenter() {
  const card = activeCard();
  const total = state.deck.slides.length;
  renderSlideInto(el("presenter-canvas"), card, state.activeIdx, total);
  el("presenter-counter").textContent = `${state.activeIdx + 1} / ${total}`;
  el("presenter-progress-bar").style.width = `${((state.activeIdx + 1) / total) * 100}%`;
  el("presenter-notes-panel").hidden = !state.notesOpen;
  el("presenter-notes-body").textContent = card.speakerNotes || "No speaker notes for this slide.";
  const next = state.deck.slides[state.activeIdx + 1];
  el("presenter-next-hint").textContent = next ? `Next: ${next.title || next.layout}` : "End of presentation";

  el("presenter-grid").hidden = !state.gridOpen;
  if (state.gridOpen) {
    const grid = el("presenter-grid-items");
    grid.replaceChildren();
    state.deck.slides.forEach((s, i) => {
      const btn = node("button", `sl-grid-card${i === state.activeIdx ? " is-active" : ""}`);
      btn.type = "button";
      btn.append(node("div", "sl-outline-meta", `#${i + 1} · ${s.layout}`), node("div", "sl-outline-title", s.title || `Slide ${i + 1}`));
      btn.addEventListener("click", () => {
        state.activeIdx = i;
        state.gridOpen = false;
        renderPresenter();
      });
      grid.append(btn);
    });
  }
}

function enterPresenter() {
  state.presenting = true;
  state.gridOpen = false;
  state.presentStartMs = Date.now();
  el("presenter-overlay").hidden = false;
  clearInterval(state.clockTimer);
  state.clockTimer = setInterval(() => {
    const sec = Math.floor((Date.now() - state.presentStartMs) / 1000);
    const mm = String(Math.floor(sec / 60)).padStart(2, "0");
    const ss = String(sec % 60).padStart(2, "0");
    el("presenter-clock").textContent = `${mm}:${ss}`;
  }, 1000);
  renderPresenter();
}

function exitPresenter() {
  state.presenting = false;
  state.gridOpen = false;
  el("presenter-overlay").hidden = true;
  clearInterval(state.clockTimer);
  renderAll();
}

function downloadBlob(blob, filename) {
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = filename;
  a.click();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

async function handleExportPPTX() {
  const safeName = (state.deck.title || "deck").replace(/[^a-zA-Z0-9_-]+/g, "-").toLowerCase() + ".pptx";
  if (host.isConnected()) {
    try {
      const res = await host.api("POST", "/export/pptx", { body: { deck: state.deck } });
      if (res && res.content_base64) {
        const bin = atob(res.content_base64);
        const bytes = new Uint8Array(bin.length);
        for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
        downloadBlob(new Blob([bytes], { type: "application/vnd.openxmlformats-officedocument.presentationml.presentation" }), res.filename || safeName);
        showStatus(`Exported ${res.filename || safeName} (${res.slide_count} slides)`);
        return;
      }
    } catch (err) {
      showStatus(`PPTX export failed: ${err.message}`);
      return;
    }
  }
  const jsonBlob = new Blob([JSON.stringify(state.deck, null, 2)], { type: "application/json" });
  downloadBlob(jsonBlob, safeName.replace(/\.pptx$/, ".fdbslides.json"));
  showStatus("Standalone mode: exported .fdbslides.json (connect to FDBase sidecar for pure-Go .pptx export)");
}

async function handleSaveDeck() {
  persistStandaloneDeck();
  if (!host.isConnected()) {
    showStatus("Saved locally in Standalone preview");
    return;
  }
  try {
    const id = encodeURIComponent(state.deck.id || "default");
    await host.api("PUT", `/decks/${id}`, { body: state.deck });
    showStatus("Saved deck to FDBase");
  } catch (err) {
    showStatus(`Save failed: ${err.message}`);
  }
}

async function handleOpenComment() {
  const card = activeCard();
  if (!host.isConnected()) {
    showStatus(`Card anchor: fdb://default/vfs/file/deck.fdbslides.json#card:${card.id}`);
    return;
  }
  const baseUri = (state.hostContext && state.hostContext.resourceUri) || "fdb://default/vfs/file/deck.fdbslides.json";
  try {
    await host.openResourceDrawer(`${baseUri}#card:${card.id}`, card.title || card.id);
  } catch (err) {
    showStatus(`Comment drawer unavailable: ${err.message}`);
  }
}

function bindEvents() {
  document.querySelectorAll(".sl-tab").forEach((btn) => {
    btn.addEventListener("click", () => {
      state.view = btn.dataset.view;
      document.querySelectorAll(".sl-tab").forEach((b) => b.classList.toggle("is-active", b === btn));
      el("cards-view").hidden = state.view !== "cards";
      el("markdown-view").hidden = state.view !== "markdown";
      if (state.view === "markdown") {
        el("markdown-editor").value = deckToMarkdown(state.deck);
        el("md-sync-state").textContent = "Synced";
      }
      renderAll();
    });
  });

  el("deck-title-input").addEventListener("input", (e) => {
    state.deck.title = e.target.value;
    renderAll();
  });

  el("theme-select").addEventListener("change", (e) => {
    state.deck.theme = { ...(state.deck.theme || {}), preset: e.target.value };
    renderAll();
  });

  el("layout-select").addEventListener("change", (e) => {
    activeCard().layout = e.target.value;
    renderAll();
  });

  el("field-title").addEventListener("input", (e) => { activeCard().title = e.target.value; renderAll(); });
  el("field-subtitle").addEventListener("input", (e) => { activeCard().slots.subtitle = e.target.value; renderAll(); });
  el("field-structured").addEventListener("input", (e) => { applyStructuredField(activeCard(), e.target.value); renderAll(); });
  el("field-body").addEventListener("input", (e) => { activeCard().slots.body = e.target.value; renderAll(); });
  el("field-footer").addEventListener("input", (e) => { activeCard().slots.footer = e.target.value; renderAll(); });
  el("field-notes").addEventListener("input", (e) => { activeCard().speakerNotes = e.target.value; renderAll(); });

  el("btn-add-card").addEventListener("click", () => {
    const id = `card_${Date.now().toString(36)}`;
    state.deck.slides.splice(state.activeIdx + 1, 0, {
      id,
      layout: "two-col",
      title: "New Slide Card",
      slots: { columns: [["Left Column", "Key point 1"], ["Right Column", "Key point 2"]] },
      speakerNotes: "",
    });
    state.activeIdx += 1;
    renderAll();
  });

  el("btn-dup-card").addEventListener("click", () => {
    const copy = JSON.parse(JSON.stringify(activeCard()));
    copy.id = `card_${Date.now().toString(36)}`;
    state.deck.slides.splice(state.activeIdx + 1, 0, copy);
    state.activeIdx += 1;
    renderAll();
  });

  el("btn-del-card").addEventListener("click", () => {
    if (state.deck.slides.length <= 1) {
      showStatus("Deck must keep at least one slide card");
      return;
    }
    state.deck.slides.splice(state.activeIdx, 1);
    state.activeIdx = Math.max(0, state.activeIdx - 1);
    renderAll();
  });

  el("btn-move-up").addEventListener("click", () => {
    if (state.activeIdx <= 0) return;
    const s = state.deck.slides;
    [s[state.activeIdx - 1], s[state.activeIdx]] = [s[state.activeIdx], s[state.activeIdx - 1]];
    state.activeIdx -= 1;
    renderAll();
  });

  el("btn-move-down").addEventListener("click", () => {
    if (state.activeIdx >= state.deck.slides.length - 1) return;
    const s = state.deck.slides;
    [s[state.activeIdx + 1], s[state.activeIdx]] = [s[state.activeIdx], s[state.activeIdx + 1]];
    state.activeIdx += 1;
    renderAll();
  });

  el("markdown-editor").addEventListener("input", (e) => {
    try {
      state.deck = markdownToDeck(e.target.value);
      if (state.activeIdx >= state.deck.slides.length) state.activeIdx = state.deck.slides.length - 1;
      el("md-sync-state").textContent = `Synced (${state.deck.slides.length} slides)`;
      renderAll();
    } catch (err) {
      el("md-sync-state").textContent = `Draft: ${err.message}`;
    }
  });

  el("btn-export-md").addEventListener("click", () => {
    const md = deckToMarkdown(state.deck);
    const name = (state.deck.title || "deck").replace(/[^a-zA-Z0-9_-]+/g, "-").toLowerCase() + ".slides.md";
    downloadBlob(new Blob([md], { type: "text/markdown;charset=utf-8" }), name);
    showStatus(`Exported ${name}`);
  });

  el("btn-export-pptx").addEventListener("click", handleExportPPTX);
  el("btn-save").addEventListener("click", handleSaveDeck);
  el("btn-comment").addEventListener("click", handleOpenComment);
  el("btn-present").addEventListener("click", enterPresenter);

  el("btn-pres-prev").addEventListener("click", () => { if (state.activeIdx > 0) { state.activeIdx -= 1; renderPresenter(); } });
  el("btn-pres-next").addEventListener("click", () => { if (state.activeIdx < state.deck.slides.length - 1) { state.activeIdx += 1; renderPresenter(); } });
  el("btn-pres-grid").addEventListener("click", () => { state.gridOpen = !state.gridOpen; renderPresenter(); });
  el("btn-grid-close").addEventListener("click", () => { state.gridOpen = false; renderPresenter(); });
  el("btn-pres-notes").addEventListener("click", () => { state.notesOpen = !state.notesOpen; renderPresenter(); });
  el("btn-pres-exit").addEventListener("click", exitPresenter);

  window.addEventListener("keydown", (e) => {
    if (!state.presenting) return;
    if (e.key === "ArrowRight" || e.key === " " || e.key === "PageDown") {
      e.preventDefault();
      if (state.activeIdx < state.deck.slides.length - 1) { state.activeIdx += 1; renderPresenter(); }
    } else if (e.key === "ArrowLeft" || e.key === "PageUp") {
      e.preventDefault();
      if (state.activeIdx > 0) { state.activeIdx -= 1; renderPresenter(); }
    } else if (e.key === "Home") {
      state.activeIdx = 0; renderPresenter();
    } else if (e.key === "End") {
      state.activeIdx = state.deck.slides.length - 1; renderPresenter();
    } else if (e.key === "n" || e.key === "N") {
      state.notesOpen = !state.notesOpen; renderPresenter();
    } else if (e.key === "g" || e.key === "G") {
      state.gridOpen = !state.gridOpen; renderPresenter();
    } else if (e.key === "Escape") {
      if (state.gridOpen) exitPresenter();
      else { state.gridOpen = true; renderPresenter(); }
    }
  });
}

async function initHostBridge() {
  const connect = async () => {
    el("mode-badge").textContent = "FDBase";
    try { await host.syncTheme(); } catch { /* fallback tokens already active */ }
    try {
      state.hostContext = await host.getContext();
      const deckId = (state.hostContext && state.hostContext.deckId) || "default";
      const loaded = await host.api("GET", `/decks/${encodeURIComponent(deckId)}`);
      if (loaded && Array.isArray(loaded.slides) && loaded.slides.length > 0) {
        state.deck = loaded;
        renderAll();
      }
    } catch {
      // Keep local sample deck if host deck does not exist yet.
    }
  };
  host.onConnect(connect);
  const port = await host.waitForPort(350);
  if (port) await connect();
}

bindEvents();
renderAll();
initHostBridge();
