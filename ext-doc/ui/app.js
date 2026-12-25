// FDBase ext-doc Rich Block Document Workbench.
// 100% safe DOM APIs (createElement + textContent only), zero direct network calls,
// CJK IME composition guards on slash commands, live Visual <-> .fdbdoc.md sync,
// nested containers (Callout, Toggle, Columns), drag handle reordering, TOC outline,
// and mod-collab block-anchor comment linkage via MessageChannel.

import {
  DocHostClient,
  Y_MSG_AWARENESS,
  Y_MSG_AUTH,
  Y_MSG_SYNC,
  Y_SYNC_STEP1,
  Y_SYNC_STEP2,
  Y_SYNC_UPDATE,
  base64ToBytes,
  bytesToBase64,
  decodeYFrame,
  encodeYFrame,
} from "./rpc.js";
import {
  buildBlockAnchorURI,
  countBlocks,
  defaultSampleMarkdown,
  extractOutline,
  genBlockId,
  parseFdbDocMarkdown,
  serializeFdbDocMarkdown,
} from "./codec.js";

const SLASH_COMMANDS = [
  { id: "h1", label: "Heading 1 / 一级标题", keywords: "h1 heading title 标题", make: () => ({ id: genBlockId(), type: "heading", props: { level: 1 }, text: "一级标题" }) },
  { id: "h2", label: "Heading 2 / 二级标题", keywords: "h2 heading 标题", make: () => ({ id: genBlockId(), type: "heading", props: { level: 2 }, text: "二级标题" }) },
  { id: "h3", label: "Heading 3 / 三级标题", keywords: "h3 heading 标题", make: () => ({ id: genBlockId(), type: "heading", props: { level: 3 }, text: "三级标题" }) },
  { id: "para", label: "Paragraph / 段落", keywords: "paragraph text 段落 正文", make: () => ({ id: genBlockId(), type: "paragraph", props: {}, text: "" }) },
  {
    id: "callout",
    label: "Callout / 高亮提示块",
    keywords: "callout alert tip warning 高亮 提示",
    make: () => ({
      id: genBlockId("blk_call"),
      explicit_id: true,
      type: "callout",
      props: { tone: "info", icon: "info" },
      children: [{ id: genBlockId(), type: "paragraph", props: {}, text: "支持嵌套富块与列表。" }],
    }),
  },
  {
    id: "toggle",
    label: "Toggle / 折叠块",
    keywords: "toggle details collapse 折叠 展开",
    make: () => ({
      id: genBlockId("blk_tog"),
      explicit_id: true,
      type: "toggle",
      props: { summary: "点击展开详情", open: true },
      children: [{ id: genBlockId(), type: "paragraph", props: {}, text: "折叠块内部子块内容..." }],
    }),
  },
  {
    id: "columns",
    label: "Columns / 多栏布局",
    keywords: "columns layout grid 多栏 双栏",
    make: () => ({
      id: genBlockId("blk_cols"),
      explicit_id: true,
      type: "columns",
      props: { ratios: [50, 50] },
      children: [
        { id: genBlockId("blk_col"), type: "column", props: {}, children: [{ id: genBlockId(), type: "paragraph", props: {}, text: "左栏内容" }] },
        { id: genBlockId("blk_col"), type: "column", props: {}, children: [{ id: genBlockId(), type: "paragraph", props: {}, text: "右栏内容" }] },
      ],
    }),
  },
  {
    id: "task",
    label: "Checklist / 任务清单",
    keywords: "task todo checklist 任务 待办",
    make: () => ({
      id: genBlockId(),
      type: "list",
      props: { ordered: false, task: true },
      items: [{ id: genBlockId(), checked: false, text: "待办事项" }],
    }),
  },
  {
    id: "code",
    label: "Code Block / 代码块",
    keywords: "code snippet 代码",
    make: () => ({ id: genBlockId(), type: "code", props: { language: "go" }, text: "// code..." }),
  },
  {
    id: "table",
    label: "Table / 表格",
    keywords: "table grid 表格",
    make: () => ({
      id: genBlockId(),
      type: "table",
      props: { aligns: ["left", "left"] },
      rows: [
        ["Column A", "Column B"],
        ["Value 1", "Value 2"],
      ],
    }),
  },
  {
    id: "embed",
    label: "Resource Embed / 资源嵌入卡",
    keywords: "embed table card fdb 嵌入 多维表",
    make: () => ({
      id: genBlockId("blk_emb"),
      explicit_id: true,
      type: "resource_embed",
      props: {
        uri: "fdb://eng/tables/view/tbl_roadmap",
        height: 360,
        fallback_summary: "[内嵌视图摘要]",
      },
    }),
  },
  { id: "quote", label: "Blockquote / 引用", keywords: "quote blockquote 引用", make: () => ({ id: genBlockId(), type: "blockquote", props: {}, text: "引用内容" }) },
  { id: "divider", label: "Divider / 分割线", keywords: "divider hr line 分割线", make: () => ({ id: genBlockId(), type: "divider", props: {} }) },
];

const host = new DocHostClient();
const state = {
  doc: parseFdbDocMarkdown(defaultSampleMarkdown()),
  baseMarkdown: defaultSampleMarkdown(),
  space: "eng",
  relPath: "docs/q3-arch-review.fdbdoc.md",
  view: "visual",
  composing: false,
  dragRef: null,
  slashTarget: null,
  slashActiveIdx: 0,
  conflicts: [],
  sourceTimer: null,
  collab: {
    mode: "mode_a", // "mode_a" | "channel" | "http_relay"
    roomId: "default",
    channelId: "",
    clientId: `cli_${Date.now().toString(36)}_${Math.random().toString(36).slice(2, 6)}`,
    userId: "local",
    displayName: "You",
    role: "editor",
    isLeader: false,
    members: [],
    updateSeq: 0,
    applyingRemote: false,
    broadcastTimer: null,
    materializeTimer: null,
    pollTimer: null,
  },
};

const els = {
  titleInput: document.getElementById("doc-title-input"),
  versionPill: document.getElementById("doc-version-pill"),
  collabModePill: document.getElementById("collab-mode-pill"),
  collabPresence: document.getElementById("collab-presence"),
  syncStatus: document.getElementById("doc-sync-status"),
  workspace: document.getElementById("doc-workspace"),
  visualPane: document.getElementById("visual-pane"),
  sourcePane: document.getElementById("source-pane"),
  canvas: document.getElementById("doc-canvas"),
  sourceEditor: document.getElementById("source-editor"),
  sourceError: document.getElementById("source-error"),
  tocList: document.getElementById("toc-list"),
  docStats: document.getElementById("doc-stats"),
  collabInfo: document.getElementById("collab-info"),
  slashMenu: document.getElementById("slash-menu"),
  slashFilter: document.getElementById("slash-filter"),
  slashItems: document.getElementById("slash-items"),
  conflictBanner: document.getElementById("conflict-banner"),
  conflictSummary: document.getElementById("conflict-summary"),
  conflictList: document.getElementById("conflict-list"),
};

function el(tag, attrs = {}, children = []) {
  const node = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v === undefined || v === null) continue;
    if (k === "class") node.className = v;
    else if (k === "text") node.textContent = String(v);
    else if (k === "dataset") Object.assign(node.dataset, v);
    else if (k.startsWith("on") && typeof v === "function") node.addEventListener(k.slice(2).toLowerCase(), v);
    else node.setAttribute(k, String(v));
  }
  for (const ch of children) {
    if (ch !== null && ch !== undefined) node.appendChild(typeof ch === "string" ? document.createTextNode(ch) : ch);
  }
  return node;
}

function setStatus(msg) {
  els.syncStatus.textContent = msg;
}

function syncSourceFromModel({ broadcast = true } = {}) {
  const md = serializeFdbDocMarkdown(state.doc);
  if (els.sourceEditor.value !== md) els.sourceEditor.value = md;
  els.sourceError.textContent = "";
  if (broadcast && !state.collab.applyingRemote) {
    scheduleCollabBroadcast(md);
  }
}

function renderTOC() {
  const items = extractOutline(state.doc.blocks);
  els.docStats.textContent = `${countBlocks(state.doc.blocks)} blocks`;
  els.tocList.replaceChildren();
  if (!items.length) {
    els.tocList.appendChild(el("div", { class: "doc-toc-stats", text: "No headings yet" }));
    return;
  }
  for (const item of items) {
    const btn = el("button", {
      type: "button",
      class: "doc-toc-item",
      dataset: { level: String(Math.min(3, item.level)) },
      text: item.text,
      onClick: () => scrollToBlock(item.id),
    });
    els.tocList.appendChild(btn);
  }
}

function scrollToBlock(blkID) {
  const target = els.canvas.querySelector(`[data-block-id="${blkID}"]`);
  if (!target) return;
  target.scrollIntoView({ behavior: "smooth", block: "center" });
  target.classList.add("highlight");
  setTimeout(() => target.classList.remove("highlight"), 1100);
}

function renderAll({ skipSource = false, broadcast = true } = {}) {
  els.titleInput.value = state.doc.title || "";
  els.versionPill.textContent = `v${state.doc.version || 1}`;
  els.canvas.replaceChildren(...renderBlockList(state.doc.blocks, state.doc.blocks));
  renderTOC();
  if (!skipSource) syncSourceFromModel({ broadcast });
}

function renderBlockList(list) {
  return list.map((blk, idx) => renderBlockCard(blk, list, idx));
}

function renderBlockCard(blk, parentList, idx) {
  const card = el("div", {
    class: "doc-block",
    dataset: { blockId: blk.id, blockType: blk.type },
  });

  // Left Gutter: + slash trigger & drag handle
  const dragBtn = el("button", {
    type: "button",
    class: "doc-gutter-btn doc-drag-handle",
    title: "Drag to reorder",
    draggable: "true",
    text: "::",
  });
  dragBtn.addEventListener("dragstart", (ev) => {
    state.dragRef = { list: parentList, index: idx };
    card.classList.add("dragging");
    if (ev.dataTransfer) {
      ev.dataTransfer.effectAllowed = "move";
      ev.dataTransfer.setData("text/plain", blk.id);
    }
  });
  dragBtn.addEventListener("dragend", () => {
    card.classList.remove("dragging");
    state.dragRef = null;
  });

  card.addEventListener("dragover", (ev) => {
    if (!state.dragRef || state.dragRef.list !== parentList) return;
    ev.preventDefault();
    card.classList.add("drop-target");
  });
  card.addEventListener("dragleave", () => card.classList.remove("drop-target"));
  card.addEventListener("drop", (ev) => {
    card.classList.remove("drop-target");
    if (!state.dragRef || state.dragRef.list !== parentList) return;
    ev.preventDefault();
    const from = state.dragRef.index;
    const to = idx;
    if (from === to) return;
    const [moved] = parentList.splice(from, 1);
    parentList.splice(from < to ? to - 1 : to, 0, moved);
    renderAll();
  });

  const plusBtn = el("button", {
    type: "button",
    class: "doc-gutter-btn",
    title: "Insert block below (/)",
    text: "+",
    onClick: (ev) => openSlashMenu(ev.currentTarget, { list: parentList, index: idx + 1 }),
  });
  const gutter = el("div", { class: "doc-gutter" }, [plusBtn, dragBtn]);

  // Body content
  const body = el("div", { class: "doc-block-body" }, [renderBlockInner(blk)]);

  // Right hover actions: up, down, comment/anchor, delete
  const actions = el("div", { class: "doc-block-actions" }, [
    el("button", {
      type: "button",
      class: "doc-gutter-btn",
      title: "Move up",
      text: "↑",
      onClick: () => {
        if (idx <= 0) return;
        const [m] = parentList.splice(idx, 1);
        parentList.splice(idx - 1, 0, m);
        renderAll();
      },
    }),
    el("button", {
      type: "button",
      class: "doc-gutter-btn",
      title: "Move down",
      text: "↓",
      onClick: () => {
        if (idx >= parentList.length - 1) return;
        const [m] = parentList.splice(idx, 1);
        parentList.splice(idx + 1, 0, m);
        renderAll();
      },
    }),
    el("button", {
      type: "button",
      class: "doc-gutter-btn",
      title: "Block comment / anchor (mod-collab)",
      text: "💬",
      onClick: () => triggerBlockComment(blk),
    }),
    el("button", {
      type: "button",
      class: "doc-gutter-btn",
      title: "Delete block",
      text: "×",
      onClick: () => {
        parentList.splice(idx, 1);
        renderAll();
      },
    }),
  ]);

  card.appendChild(gutter);
  card.appendChild(body);
  card.appendChild(actions);
  return card;
}

function makeEditableText(blk, extraClass, onTextChange) {
  const div = el("div", {
    class: `doc-editable ${extraClass || ""}`.trim(),
    contenteditable: "true",
    role: "textbox",
    text: blk.text || "",
  });
  div.addEventListener("compositionstart", () => {
    state.composing = true;
  });
  div.addEventListener("compositionend", () => {
    setTimeout(() => {
      state.composing = false;
    }, 0);
  });
  div.addEventListener("input", () => {
    blk.text = div.textContent || "";
    if (onTextChange) onTextChange(blk.text);
    syncSourceFromModel();
    renderTOC();
  });
  div.addEventListener("keydown", (ev) => {
    if (state.composing || ev.isComposing || ev.keyCode === 229) return;
    if (ev.key === "/" && (!div.textContent || div.textContent.trim() === "")) {
      ev.preventDefault();
      const loc = findBlockLocation(state.doc.blocks, blk.id);
      if (loc) openSlashMenu(div, { list: loc.list, index: loc.index + 1, replaceEmpty: loc });
    }
  });
  return div;
}

function findBlockLocation(list, targetId) {
  for (let i = 0; i < list.length; i++) {
    if (list[i].id === targetId) return { list, index: i };
    if (Array.isArray(list[i].children)) {
      const found = findBlockLocation(list[i].children, targetId);
      if (found) return found;
    }
  }
  return null;
}

function renderBlockInner(blk) {
  switch (blk.type) {
    case "heading": {
      const lvl = Math.min(3, Math.max(1, Number((blk.props && blk.props.level) || 1)));
      const levelSelect = el(
        "select",
        {
          class: "doc-select",
          "aria-label": "Heading level",
          onChange: (ev) => {
            blk.props = blk.props || {};
            blk.props.level = Number(ev.target.value);
            renderAll();
          },
        },
        [1, 2, 3].map((n) => {
          const opt = el("option", { value: String(n), text: `H${n}` });
          if (n === lvl) opt.selected = true;
          return opt;
        })
      );
      const wrap = el("div", { class: "doc-list-row" }, [levelSelect, makeEditableText(blk, `doc-h${lvl}`)]);
      return wrap;
    }

    case "paragraph":
      return makeEditableText(blk, "");

    case "blockquote":
      return makeEditableText(blk, "doc-quote");

    case "divider":
      return el("hr", { class: "doc-divider" });

    case "callout": {
      const tone = (blk.props && blk.props.tone) || "info";
      const box = el("div", { class: "doc-callout", dataset: { tone } });
      const toneSel = el(
        "select",
        {
          class: "doc-select",
          "aria-label": "Callout tone",
          onChange: (ev) => {
            blk.props = blk.props || {};
            blk.props.tone = ev.target.value;
            renderAll();
          },
        },
        ["info", "warning", "success", "danger"].map((t) => {
          const opt = el("option", { value: t, text: `Callout: ${t}` });
          if (t === tone) opt.selected = true;
          return opt;
        })
      );
      const addChildBtn = el("button", {
        type: "button",
        class: "doc-btn doc-btn-sm",
        text: "+ Child",
        onClick: (ev) => {
          blk.children = blk.children || [];
          openSlashMenu(ev.currentTarget, { list: blk.children, index: blk.children.length });
        },
      });
      box.appendChild(el("div", { class: "doc-container-head" }, [toneSel, addChildBtn]));
      const nested = el("div", { class: "doc-nested-list" }, renderBlockList(blk.children || []));
      box.appendChild(nested);
      return box;
    }

    case "toggle": {
      blk.props = blk.props || { summary: "Toggle", open: true };
      const isOpen = blk.props.open !== false;
      const box = el("div", { class: "doc-toggle" });
      const toggleBtn = el("button", {
        type: "button",
        class: "doc-btn doc-btn-sm",
        text: isOpen ? "▼" : "▶",
        onClick: () => {
          blk.props.open = !isOpen;
          renderAll();
        },
      });
      const summaryInput = el("input", {
        type: "text",
        class: "doc-toggle-input",
        value: blk.props.summary || "",
        "aria-label": "Toggle summary",
        onInput: (ev) => {
          blk.props.summary = ev.target.value;
          syncSourceFromModel();
        },
      });
      const addChildBtn = el("button", {
        type: "button",
        class: "doc-btn doc-btn-sm",
        text: "+ Child",
        onClick: (ev) => {
          blk.props.open = true;
          blk.children = blk.children || [];
          openSlashMenu(ev.currentTarget, { list: blk.children, index: blk.children.length });
        },
      });
      box.appendChild(el("div", { class: "doc-toggle-summary" }, [toggleBtn, summaryInput, addChildBtn]));
      if (isOpen) {
        box.appendChild(el("div", { class: "doc-nested-list" }, renderBlockList(blk.children || [])));
      }
      return box;
    }

    case "columns": {
      const cols = blk.children || [];
      const ratios = (blk.props && blk.props.ratios) || cols.map(() => 50);
      const grid = el("div", { class: "doc-columns" });
      grid.style.gridTemplateColumns = ratios.map((r) => `${r}fr`).join(" ");
      cols.forEach((col, cIdx) => {
        col.children = col.children || [];
        const colBox = el("div", { class: "doc-column" }, [
          el("div", { class: "doc-container-head" }, [
            el("span", { text: `Col ${cIdx + 1}` }),
            el("button", {
              type: "button",
              class: "doc-btn doc-btn-sm",
              text: "+ Block",
              onClick: (ev) => openSlashMenu(ev.currentTarget, { list: col.children, index: col.children.length }),
            }),
          ]),
          el("div", { class: "doc-nested-list" }, renderBlockList(col.children)),
        ]);
        grid.appendChild(colBox);
      });
      return grid;
    }

    case "list": {
      const ordered = Boolean(blk.props && blk.props.ordered);
      const task = Boolean(blk.props && blk.props.task);
      const wrap = el("div", { class: "doc-list" });
      (blk.items || []).forEach((item, iIdx) => {
        let marker;
        if (task || typeof item.checked === "boolean") {
          const cb = el("input", {
            type: "checkbox",
            onChange: (ev) => {
              item.checked = ev.target.checked;
              renderAll();
            },
          });
          cb.checked = Boolean(item.checked);
          marker = cb;
        } else {
          marker = el("span", { class: "doc-list-bullet", text: ordered ? `${iIdx + 1}.` : "•" });
        }
        const edit = makeEditableText(item, item.checked ? "doc-task-checked" : "");
        const delItem = el("button", {
          type: "button",
          class: "doc-gutter-btn",
          text: "×",
          title: "Remove item",
          onClick: () => {
            blk.items.splice(iIdx, 1);
            renderAll();
          },
        });
        wrap.appendChild(el("div", { class: "doc-list-row" }, [marker, edit, delItem]));
      });
      wrap.appendChild(
        el("button", {
          type: "button",
          class: "doc-btn doc-btn-sm doc-btn-ghost",
          text: "+ Item",
          onClick: () => {
            blk.items = blk.items || [];
            blk.items.push(task ? { id: genBlockId(), checked: false, text: "New task" } : { id: genBlockId(), text: "New item" });
            renderAll();
          },
        })
      );
      return wrap;
    }

    case "code": {
      const wrap = el("div", { class: "doc-code-wrap" });
      const langInput = el("input", {
        type: "text",
        class: "doc-inline-input",
        value: (blk.props && blk.props.language) || "",
        placeholder: "language (go/ts/sql)",
        "aria-label": "Code language",
        onInput: (ev) => {
          blk.props = blk.props || {};
          blk.props.language = ev.target.value.trim();
          syncSourceFromModel();
        },
      });
      const area = el("textarea", {
        class: "doc-code-area",
        spellcheck: "false",
        "aria-label": "Code block content",
        onInput: (ev) => {
          blk.text = ev.target.value;
          syncSourceFromModel();
        },
      });
      area.value = blk.text || "";
      wrap.appendChild(el("div", { class: "doc-code-bar" }, [el("span", { text: "Code" }), langInput]));
      wrap.appendChild(area);
      return wrap;
    }

    case "table": {
      const rows = blk.rows || [["Header"]];
      const tbl = el("table", { class: "doc-table" });
      rows.forEach((row, rIdx) => {
        const tr = el("tr");
        row.forEach((cellVal, cIdx) => {
          const cellTag = rIdx === 0 ? "th" : "td";
          const cellEdit = el("div", {
            class: "doc-editable",
            contenteditable: "true",
            text: cellVal,
            onInput: (ev) => {
              rows[rIdx][cIdx] = ev.currentTarget.textContent || "";
              syncSourceFromModel();
            },
          });
          tr.appendChild(el(cellTag, {}, [cellEdit]));
        });
        tbl.appendChild(tr);
      });
      const addRowBtn = el("button", {
        type: "button",
        class: "doc-btn doc-btn-sm",
        text: "+ Row",
        onClick: () => {
          const colsCount = rows[0] ? rows[0].length : 2;
          rows.push(Array(colsCount).fill(""));
          renderAll();
        },
      });
      return el("div", { class: "doc-table-wrap" }, [tbl, addRowBtn]);
    }

    case "resource_embed": {
      blk.props = blk.props || { uri: "fdb://eng/tables/view/tbl_demo", height: 360, fallback_summary: "" };
      const card = el("div", { class: "doc-embed-card" });
      const uriInput = el("input", {
        type: "text",
        class: "doc-inline-input doc-embed-uri",
        value: blk.props.uri || "",
        "aria-label": "Embed FDB URI",
        onInput: (ev) => {
          blk.props.uri = ev.target.value.trim();
          syncSourceFromModel();
        },
      });
      const sumInput = el("input", {
        type: "text",
        class: "doc-inline-input",
        value: blk.props.fallback_summary || "",
        placeholder: "Fallback summary for Git/AI/Mobile",
        "aria-label": "Embed fallback summary",
        onInput: (ev) => {
          blk.props.fallback_summary = ev.target.value;
          syncSourceFromModel();
        },
      });
      const openBtn = el("button", {
        type: "button",
        class: "doc-btn doc-btn-sm",
        text: "Open Resource Drawer",
        onClick: () => openEmbeddedResource(blk.props.uri, blk.props.fallback_summary || "Embedded Resource"),
      });
      card.appendChild(el("div", { class: "doc-container-head" }, [el("strong", { text: "FDBase Resource Embed" }), openBtn]));
      card.appendChild(uriInput);
      card.appendChild(sumInput);
      return card;
    }

    default:
      return makeEditableText(blk, "");
  }
}

async function openEmbeddedResource(uri, title) {
  els.collabInfo.textContent = `Resource URI: ${uri}`;
  if (!host.isConnected()) {
    setStatus("Standalone mode: previewing embed URI");
    return;
  }
  try {
    await host.openResourceDrawer(uri, title);
  } catch (err) {
    setStatus(err.message);
  }
}

async function triggerBlockComment(blk) {
  blk.explicit_id = true;
  syncSourceFromModel();
  const sel = window.getSelection ? String(window.getSelection()).trim() : "";
  const uri = buildBlockAnchorURI(state.space, state.relPath, blk.id);
  const anchor = {
    block_id: blk.id,
    quote_exact: sel || (blk.text || "").slice(0, 80),
  };
  els.collabInfo.textContent = sel ? `${uri} | Quote: "${sel}"` : `${uri} (block comment ready)`;
  if (!host.isConnected()) {
    setStatus(`Anchored ${blk.id} (offline preview)`);
    return;
  }
  try {
    await host.openResourceDrawer(uri, `Comments · ${blk.id}`, anchor);
    setStatus(`Opened mod-collab drawer for ${blk.id}`);
  } catch (err) {
    setStatus(err.message);
  }
}

// --- Slash Command Menu ---

function openSlashMenu(anchorEl, target) {
  state.slashTarget = target;
  state.slashActiveIdx = 0;
  els.slashFilter.value = "";
  renderSlashItems("");
  const rect = anchorEl.getBoundingClientRect();
  els.slashMenu.style.left = `${Math.min(window.innerWidth - 296, Math.max(12, rect.left))}px`;
  els.slashMenu.style.top = `${Math.min(window.innerHeight - 330, Math.max(12, rect.bottom + 4))}px`;
  els.slashMenu.classList.remove("hidden");
  els.slashFilter.focus();
}

function closeSlashMenu() {
  els.slashMenu.classList.add("hidden");
  state.slashTarget = null;
}

function filteredSlashCommands(query) {
  const q = query.trim().toLowerCase();
  if (!q) return SLASH_COMMANDS;
  return SLASH_COMMANDS.filter((c) => c.label.toLowerCase().includes(q) || c.keywords.toLowerCase().includes(q));
}

function renderSlashItems(query) {
  const list = filteredSlashCommands(query);
  els.slashItems.replaceChildren();
  list.forEach((cmd, idx) => {
    const btn = el("button", {
      type: "button",
      class: `doc-slash-item${idx === state.slashActiveIdx ? " active" : ""}`,
      onClick: () => applySlashCommand(cmd),
    }, [el("span", { text: cmd.label }), el("span", { class: "doc-slash-hint", text: `/${cmd.id}` })]);
    els.slashItems.appendChild(btn);
  });
}

function applySlashCommand(cmd) {
  if (!state.slashTarget) return;
  const { list, index, replaceEmpty } = state.slashTarget;
  const newBlk = cmd.make();
  if (replaceEmpty) {
    replaceEmpty.list.splice(replaceEmpty.index, 1, newBlk);
  } else {
    list.splice(index, 0, newBlk);
  }
  closeSlashMenu();
  renderAll();
}

els.slashFilter.addEventListener("input", () => {
  state.slashActiveIdx = 0;
  renderSlashItems(els.slashFilter.value);
});

els.slashFilter.addEventListener("keydown", (ev) => {
  if (state.composing || ev.isComposing || ev.keyCode === 229) return;
  const list = filteredSlashCommands(els.slashFilter.value);
  if (ev.key === "Escape") {
    closeSlashMenu();
  } else if (ev.key === "ArrowDown") {
    ev.preventDefault();
    state.slashActiveIdx = list.length ? (state.slashActiveIdx + 1) % list.length : 0;
    renderSlashItems(els.slashFilter.value);
  } else if (ev.key === "ArrowUp") {
    ev.preventDefault();
    state.slashActiveIdx = list.length ? (state.slashActiveIdx - 1 + list.length) % list.length : 0;
    renderSlashItems(els.slashFilter.value);
  } else if (ev.key === "Enter" && list.length) {
    ev.preventDefault();
    applySlashCommand(list[state.slashActiveIdx] || list[0]);
  }
});

document.addEventListener("click", (ev) => {
  if (!els.slashMenu.classList.contains("hidden") && !els.slashMenu.contains(ev.target)) {
    if (!ev.target.closest(".doc-gutter-btn") && ev.target.id !== "btn-insert-block") closeSlashMenu();
  }
});

// --- View Switching & Live Source Sync ---

function setView(view) {
  state.view = view;
  els.workspace.dataset.view = view;
  els.visualPane.classList.toggle("hidden", view === "source");
  els.sourcePane.classList.toggle("hidden", view === "visual");
  document.querySelectorAll(".doc-tab").forEach((tab) => {
    const active = tab.dataset.view === view;
    tab.classList.toggle("active", active);
    tab.setAttribute("aria-selected", String(active));
  });
  if (view !== "visual") syncSourceFromModel();
}

document.querySelectorAll(".doc-tab").forEach((tab) => {
  tab.addEventListener("click", () => setView(tab.dataset.view));
});

els.titleInput.addEventListener("input", () => {
  state.doc.title = els.titleInput.value;
  state.doc.hasFrontmatter = true;
  syncSourceFromModel();
});

els.sourceEditor.addEventListener("input", () => {
  clearTimeout(state.sourceTimer);
  state.sourceTimer = setTimeout(() => {
    try {
      const parsed = parseFdbDocMarkdown(els.sourceEditor.value);
      parsed.version = state.doc.version;
      state.doc = parsed;
      els.sourceError.textContent = "";
      renderAll({ skipSource: true });
    } catch (err) {
      els.sourceError.textContent = err.message;
    }
  }, 160);
});

document.getElementById("btn-insert-block").addEventListener("click", (ev) => {
  openSlashMenu(ev.currentTarget, { list: state.doc.blocks, index: state.doc.blocks.length });
});

document.getElementById("btn-append-para").addEventListener("click", () => {
  state.doc.blocks.push({ id: genBlockId(), type: "paragraph", props: {}, text: "" });
  renderAll();
});

document.getElementById("btn-export-md").addEventListener("click", () => {
  const md = serializeFdbDocMarkdown(state.doc);
  const blob = new Blob([md], { type: "text/markdown;charset=utf-8" });
  const url = URL.createObjectURL(blob);
  const a = el("a", { href: url, download: `${state.doc.doc_id || "document"}.fdbdoc.md` });
  document.body.appendChild(a);
  a.click();
  a.remove();
  URL.revokeObjectURL(url);
  setStatus("Exported .fdbdoc.md");
});

document.getElementById("btn-dismiss-conflicts").addEventListener("click", () => {
  els.conflictBanner.classList.add("hidden");
});

function renderConflicts(conflicts) {
  state.conflicts = conflicts || [];
  if (!state.conflicts.length) {
    els.conflictBanner.classList.add("hidden");
    return;
  }
  els.conflictSummary.textContent = `${state.conflicts.length} block conflict(s) detected`;
  els.conflictList.replaceChildren();
  for (const c of state.conflicts) {
    els.conflictList.appendChild(
      el("div", { class: "doc-conflict-item" }, [
        el("span", { text: `${c.block_id} (${c.kind}): ${c.message}` }),
        el("span", { class: "doc-meta-pill", text: `base v${c.base_version} / ours v${c.ours_version} / theirs v${c.theirs_version}` }),
      ])
    );
  }
  els.conflictBanner.classList.remove("hidden");
}

document.getElementById("btn-save-doc").addEventListener("click", async () => {
  const md = serializeFdbDocMarkdown(state.doc);
  if (!host.isConnected()) {
    state.doc.version = (state.doc.version || 1) + 1;
    state.baseMarkdown = md;
    els.versionPill.textContent = `v${state.doc.version}`;
    setStatus("Saved locally (standalone preview)");
    return;
  }
  setStatus("Saving...");
  try {
    const res = await host.api("PUT", `/docs/${encodeURIComponent(state.doc.doc_id || "default")}`, {
      body: {
        base_version: state.doc.version || 1,
        base_markdown: state.baseMarkdown,
        markdown: md,
      },
    });
    if (res && res.markdown) {
      state.doc = parseFdbDocMarkdown(res.markdown);
      state.doc.version = (res.document && res.document.version) || state.doc.version + 1;
      state.baseMarkdown = res.markdown;
      renderConflicts([]);
      renderAll();
    }
    setStatus(`Saved v${state.doc.version}`);
  } catch (err) {
    if (err.status === 409 && err.payload && Array.isArray(err.payload.conflicts)) {
      renderConflicts(err.payload.conflicts);
      setStatus("Merge conflict: review highlighted blocks");
    } else {
      setStatus(`Save error: ${err.message}`);
    }
  }
});

// --- Realtime Collaboration (L2 collab_channel + graceful Mode A fallback) ---

const textEncoder = new TextEncoder();
const textDecoder = new TextDecoder();

function renderPresence() {
  if (!els.collabModePill || !els.collabPresence) return;
  const c = state.collab;
  const isHot = c.mode === "channel" || c.mode === "http_relay";
  const count = c.members.length;
  els.collabModePill.classList.toggle("doc-mode-hot", isHot);
  if (isHot) {
    const roleTag = c.isLeader ? "Leader" : c.role;
    els.collabModePill.textContent = `HOT · ${count || 1} online (${roleTag})`;
  } else {
    els.collabModePill.textContent = "Mode A";
  }

  els.collabPresence.replaceChildren();
  const visible = c.members.slice(0, 5);
  for (const m of visible) {
    const label = String(m.display_name || m.user_id || "U").trim();
    const initial = label.slice(0, 2).toUpperCase();
    const roleCls = m.is_leader ? "doc-avatar-leader" : m.role === "viewer" ? "doc-avatar-viewer" : "";
    els.collabPresence.appendChild(
      el("span", {
        class: `doc-avatar ${roleCls}`.trim(),
        title: `${label} · ${m.is_leader ? "Leader (editor)" : m.role}`,
        text: initial,
      })
    );
  }
  if (c.members.length > 5) {
    els.collabPresence.appendChild(
      el("span", { class: "doc-meta-pill", text: `+${c.members.length - 5}` })
    );
  }
}

function updateRoomPresenceFromStatus(status) {
  if (!status || typeof status !== "object") return;
  const c = state.collab;
  if (Array.isArray(status.members)) c.members = status.members;
  if (typeof status.update_seq === "number") c.updateSeq = status.update_seq;
  c.isLeader = Boolean(status.leader_id && status.leader_id === c.clientId);
  renderPresence();
}

function encodeDocSyncFrame(syncSub, markdown) {
  const payload = textEncoder.encode(JSON.stringify({
    v: 1,
    client_id: state.collab.clientId,
    doc_id: state.doc.doc_id || "default",
    version: state.doc.version || 1,
    markdown,
  }));
  return encodeYFrame(Y_MSG_SYNC, syncSub, payload);
}

function encodeAwarenessFrame(activeBlockId) {
  const payload = textEncoder.encode(JSON.stringify({
    client_id: state.collab.clientId,
    user_id: state.collab.userId,
    display_name: state.collab.displayName,
    role: state.collab.role,
    block_id: activeBlockId || "",
  }));
  return encodeYFrame(Y_MSG_AWARENESS, null, payload);
}

async function sendCollabBytes(bytes) {
  const c = state.collab;
  if (c.mode === "channel" && c.channelId) {
    await host.sendCollabFrame(c.channelId, bytes);
    return;
  }
  if (c.mode === "http_relay" && host.isConnected()) {
    const res = await host.api("POST", "/collab/frame", {
      body: {
        room_id: c.roomId,
        doc_id: state.doc.doc_id || "default",
        client_id: c.clientId,
        display_name: c.displayName,
        action: "frame",
        frame_base64: bytesToBase64(bytes),
      },
    });
    if (res && res.status) updateRoomPresenceFromStatus(res.status);
    if (res && Array.isArray(res.frames_base64)) {
      for (const b64 of res.frames_base64) handleIncomingYFrame(base64ToBytes(b64));
    }
  }
}

function scheduleCollabBroadcast(markdown) {
  const c = state.collab;
  if (c.mode === "mode_a" || c.role !== "editor") return;
  clearTimeout(c.broadcastTimer);
  c.broadcastTimer = setTimeout(async () => {
    try {
      await sendCollabBytes(encodeDocSyncFrame(Y_SYNC_UPDATE, markdown));
      if (c.isLeader) scheduleLeaderMaterialize();
    } catch (err) {
      if (err && err.status === 403) {
        c.role = "viewer";
        renderPresence();
        setStatus("Read-only viewer: edits not broadcast");
      }
    }
  }, 240);
}

function scheduleLeaderMaterialize() {
  const c = state.collab;
  if (!c.isLeader || !host.isConnected()) return;
  clearTimeout(c.materializeTimer);
  c.materializeTimer = setTimeout(async () => {
    try {
      const md = serializeFdbDocMarkdown(state.doc);
      const res = await host.api("POST", "/collab/materialize", {
        body: {
          room_id: c.roomId,
          doc_id: state.doc.doc_id || "default",
          client_id: c.clientId,
          require_leader: true,
          base_version: state.doc.version || 1,
          base_markdown: state.baseMarkdown,
          markdown: md,
        },
      });
      if (res && res.document) {
        state.doc.version = res.document.version || state.doc.version;
        state.baseMarkdown = res.markdown || md;
        els.versionPill.textContent = `v${state.doc.version}`;
        if (res.collab_status) updateRoomPresenceFromStatus(res.collab_status);
        setStatus(`Materialized v${state.doc.version}`);
      }
    } catch (_) {
      // Leader may have rotated or optimistic lock changed; Mode A manual Save remains available.
    }
  }, 2400);
}

function handleIncomingYFrame(bytes) {
  const parsed = decodeYFrame(bytes);
  if (!parsed) return;
  const c = state.collab;

  if (parsed.msgType === Y_MSG_AUTH) {
    setStatus("Permission notice: read-only collaboration session");
    return;
  }

  if (parsed.msgType === Y_MSG_AWARENESS) {
    try {
      const info = JSON.parse(textDecoder.decode(parsed.payload));
      if (info && info.client_id && info.client_id !== c.clientId) {
        const idx = c.members.findIndex((m) => m.client_id === info.client_id);
        const entry = {
          client_id: info.client_id,
          user_id: info.user_id || info.client_id,
          display_name: info.display_name || info.user_id || "Peer",
          role: info.role || "editor",
          is_leader: false,
        };
        if (idx >= 0) c.members[idx] = { ...c.members[idx], ...entry };
        else c.members.push(entry);
        renderPresence();
      }
    } catch (_) {
      // Non-JSON opaque Yjs Awareness frame from another client: ignore gracefully.
    }
    return;
  }

  if (parsed.msgType === Y_MSG_SYNC) {
    if (parsed.syncSub === Y_SYNC_STEP1) {
      if (c.isLeader && c.role === "editor") {
        const md = serializeFdbDocMarkdown(state.doc);
        sendCollabBytes(encodeDocSyncFrame(Y_SYNC_STEP2, md)).catch(() => {});
      }
      return;
    }
    if (parsed.syncSub === Y_SYNC_UPDATE || parsed.syncSub === Y_SYNC_STEP2) {
      try {
        const msg = JSON.parse(textDecoder.decode(parsed.payload));
        if (!msg || msg.client_id === c.clientId || typeof msg.markdown !== "string") return;
        const nextDoc = parseFdbDocMarkdown(msg.markdown);
        nextDoc.version = Math.max(state.doc.version || 1, Number(msg.version || 1));
        c.applyingRemote = true;
        state.doc = nextDoc;
        renderAll({ broadcast: false });
        c.applyingRemote = false;
        setStatus(`Live synced (v${state.doc.version})`);
      } catch (_) {
        // Opaque raw Yjs CRDT binary update (handled by native Yjs runtime when attached).
      }
    }
  }
}

function degradeToModeA(reason) {
  const c = state.collab;
  clearInterval(c.pollTimer);
  c.pollTimer = null;
  c.mode = "mode_a";
  c.channelId = "";
  c.isLeader = false;
  c.members = [];
  renderPresence();
  if (reason) setStatus(reason);
}

async function connectCollab(roomId) {
  const c = state.collab;
  c.roomId = roomId || "default";

  // 1. Prefer FDBase Host L2 MessageChannel collab_channel (zero-cookie WS proxy).
  try {
    const ticket = await host.requestCollabTicket("auto");
    if (ticket && (ticket.channel_url || ticket.ticket)) {
      const opened = await host.openCollabChannel({
        ticket: ticket.ticket,
        channel_url: ticket.channel_url,
        encoding: "binary",
      });
      const chanId = opened && (opened.channelId || opened.channel_id);
      if (chanId) {
        c.mode = "channel";
        c.channelId = chanId;
        c.roomId = ticket.room_id || opened.roomId || c.roomId;
        c.role = (ticket.role || opened.role) === "viewer" ? "viewer" : "editor";
        c.members = [{
          client_id: c.clientId,
          user_id: c.userId,
          display_name: c.displayName,
          role: c.role,
          is_leader: c.role === "editor",
        }];
        c.isLeader = c.role === "editor";
        renderPresence();
        setStatus(`Realtime collab (${c.role})`);
        return;
      }
    }
  } catch (_) {
    // Host has not enabled L2 collab_channel yet: fall through cleanly to HTTP relay or Mode A.
  }

  // 2. Fallback: HTTP frame relay via api_proxy (/collab/frame) if available.
  try {
    const joined = await host.api("POST", "/collab/frame", {
      body: {
        room_id: c.roomId,
        doc_id: state.doc.doc_id || "default",
        client_id: c.clientId,
        display_name: c.displayName,
        action: "join",
      },
    });
    if (joined && joined.status) {
      c.mode = "http_relay";
      c.role = joined.role === "viewer" ? "viewer" : "editor";
      updateRoomPresenceFromStatus(joined.status);
      if (Array.isArray(joined.frames_base64)) {
        for (const b64 of joined.frames_base64) handleIncomingYFrame(base64ToBytes(b64));
      }
      sendCollabBytes(encodeAwarenessFrame("")).catch(() => {});
      c.pollTimer = setInterval(async () => {
        if (!host.isConnected() || c.mode !== "http_relay") return;
        try {
          const polled = await host.api("POST", "/collab/frame", {
            body: {
              room_id: c.roomId,
              client_id: c.clientId,
              action: "poll",
              since_seq: c.updateSeq,
            },
          });
          if (polled && polled.status) updateRoomPresenceFromStatus(polled.status);
          if (polled && Array.isArray(polled.frames_base64)) {
            for (const b64 of polled.frames_base64) handleIncomingYFrame(base64ToBytes(b64));
          }
        } catch (_) {
          degradeToModeA("Mode A · Snapshot sync");
        }
      }, 3000);
      setStatus(`Collab room active (${c.role})`);
      return;
    }
  } catch (_) {
    // Clean silent fallback to Mode A snapshot + three-way merge.
  }

  degradeToModeA("Synced · Mode A");
}

host.onCollabEvent((eventName, params) => {
  // Align with host L2 IFRAME_RPC_COLLAB_EVENT ("collab_channel_event") + legacy per-type event names.
  if (eventName === "collab_channel_event") {
    if (params.type === "open") {
      sendCollabBytes(encodeAwarenessFrame("")).catch(() => {});
      return;
    }
    if (params.type === "frame") {
      if (params.data instanceof Uint8Array) {
        handleIncomingYFrame(params.data);
      } else if (params.data instanceof ArrayBuffer) {
        handleIncomingYFrame(new Uint8Array(params.data));
      } else if (typeof params.base64 === "string") {
        handleIncomingYFrame(base64ToBytes(params.base64));
      } else if (params.encoding === "base64" && typeof params.data === "string") {
        handleIncomingYFrame(base64ToBytes(params.data));
      }
      return;
    }
    if (params.type === "close" || params.type === "error") {
      degradeToModeA(params.code === 4403 ? "Access revoked · Mode A" : "Mode A · Snapshot fallback");
    }
    return;
  }
  if (eventName === "collab_channel_frame") {
    if (params.frame_base64) {
      handleIncomingYFrame(base64ToBytes(params.frame_base64));
    } else if (params.frame instanceof Uint8Array) {
      handleIncomingYFrame(params.frame);
    }
    return;
  }
  if (eventName === "collab_channel_close" || eventName === "collab_channel_error") {
    degradeToModeA("Mode A · Snapshot fallback");
  }
});

window.addEventListener("pagehide", () => {
  const c = state.collab;
  clearInterval(c.pollTimer);
  if (c.mode === "channel" && c.channelId && host.isConnected()) {
    host.closeCollabChannel(c.channelId).catch(() => {});
  }
});

// --- Host Bridge Bootstrap ---

async function init() {
  renderPresence();
  renderAll({ broadcast: false });
  const port = await host.waitForPort(400);
  if (!port) {
    degradeToModeA("Offline Preview (Mode A)");
    return;
  }
  setStatus("Connected to FDBase Host");
  try {
    await host.syncTheme();
    const ctx = await host.getContext();
    if (ctx && ctx.space) state.space = ctx.space;
    if (ctx && ctx.rel_path) state.relPath = ctx.rel_path;
    if (ctx && ctx.user_id) state.collab.userId = ctx.user_id;
    if (ctx && ctx.user_name) state.collab.displayName = ctx.user_name;
    const docId = (ctx && ctx.doc_id) || "default";
    const remote = await host.api("GET", `/docs/${encodeURIComponent(docId)}`);
    if (remote && remote.markdown) {
      state.doc = parseFdbDocMarkdown(remote.markdown);
      state.doc.version = (remote.document && remote.document.version) || 1;
      state.baseMarkdown = remote.markdown;
      renderAll({ broadcast: false });
      setStatus(`Synced v${state.doc.version}`);
    }
    await connectCollab(docId);
  } catch (err) {
    degradeToModeA(`Host ready (${err.message})`);
  }
}

init();
