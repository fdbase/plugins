// Clean-room bidirectional .fdbdoc.md codec + Base62 Fractional Indexing for ext-doc UI.
// Mirrors Go ext-doc/blocks.go and open-office-kit fdb.docir/v2 contract.

const DIGITS = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";
const FRAC_MIN_SENTINEL = "A" + "0".repeat(26);
const ANCHOR_SUFFIX_RE = /\s+<!--\s*#([A-Za-z0-9][A-Za-z0-9_.-]{0,127})\s*-->$/;
const DIRECTIVE_OPEN_RE = /^(:{3,})([a-z][a-z0-9_-]*)(?:\{([^}]*)\})?\s*$/;
const DIRECTIVE_CLOSE_RE = /^(:{3,})\s*$/;
const ATTR_PAIR_RE = /([a-zA-Z_][a-zA-Z0-9_-]*)="([^"]*)"/g;
const ORDERED_ITEM_RE = /^\d+\.\s+(.*)$/;
const TABLE_SEP_CELL_RE = /^:?-+:?$/;

let uidSeq = 1;
export function genBlockId(prefix = "blk") {
  const rnd = Math.random().toString(36).slice(2, 6);
  return `${prefix}_${uidSeq++}_${rnd}`;
}

function intLen(ch) {
  const c = ch.charCodeAt(0);
  if (c >= 97 && c <= 122) return c - 97 + 2;
  if (c >= 65 && c <= 90) return 90 - c + 2;
  throw new Error(`fracidx: invalid integer prefix "${ch}"`);
}

export function validateFracKey(key) {
  if (typeof key !== "string" || key.length < 2) {
    throw new Error(`fracidx: key "${key}" is too short`);
  }
  const len = intLen(key[0]);
  if (key.length < len) {
    throw new Error(`fracidx: key "${key}" shorter than integer prefix length ${len}`);
  }
  for (let i = 1; i < key.length; i++) {
    if (DIGITS.indexOf(key[i]) < 0) {
      throw new Error(`fracidx: invalid Base62 digit "${key[i]}"`);
    }
  }
  if (key === FRAC_MIN_SENTINEL) {
    throw new Error("fracidx: minimum sentinel key is reserved");
  }
  const frac = key.slice(len);
  if (frac.length > 0 && frac[frac.length - 1] === "0") {
    throw new Error(`fracidx: key "${key}" has non-canonical trailing '0'`);
  }
}

export function generateKeyBetween(a, b) {
  let ia = "";
  let fa = "";
  let ib = "";
  let fb = "";
  if (a) {
    validateFracKey(a);
    const la = intLen(a[0]);
    ia = a.slice(0, la);
    fa = a.slice(la);
  }
  if (b) {
    validateFracKey(b);
    const lb = intLen(b[0]);
    ib = b.slice(0, lb);
    fb = b.slice(lb);
  }
  if (a && b && a >= b) {
    throw new Error(`fracidx: lower bound "${a}" must be strictly less than upper bound "${b}"`);
  }
  if (!a && !b) return "a0";
  if (!a) {
    if (ib === FRAC_MIN_SENTINEL) return ib + midpoint("", fb);
    if (fb) return ib;
    const prev = decrementSimple(ib);
    return prev || FRAC_MIN_SENTINEL + midpoint("", fb);
  }
  if (!b) {
    const next = incrementSimple(ia);
    return next || ia + midpoint(fa, "");
  }
  if (ia === ib) return ia + midpoint(fa, fb);
  const next = incrementSimple(ia);
  if (next && next < ib) return next;
  return ia + midpoint(fa, "");
}

function incrementSimple(intPart) {
  const head = intPart[0];
  const digs = intPart.slice(1).split("");
  let carry = true;
  for (let i = digs.length - 1; i >= 0 && carry; i--) {
    const idx = DIGITS.indexOf(digs[i]) + 1;
    if (idx === DIGITS.length) digs[i] = "0";
    else {
      digs[i] = DIGITS[idx];
      carry = false;
    }
  }
  if (!carry) return head + digs.join("");
  if (head === "Z") return "a0";
  if (head === "z") return "";
  const nextHead = String.fromCharCode(head.charCodeAt(0) + 1);
  return nextHead > "Z" ? nextHead + "0".repeat(digs.length + 1) : nextHead + "0".repeat(digs.length - 1);
}

function decrementSimple(intPart) {
  const head = intPart[0];
  const digs = intPart.slice(1).split("");
  let borrow = true;
  for (let i = digs.length - 1; i >= 0 && borrow; i--) {
    const idx = DIGITS.indexOf(digs[i]) - 1;
    if (idx < 0) digs[i] = "z";
    else {
      digs[i] = DIGITS[idx];
      borrow = false;
    }
  }
  if (!borrow) {
    const res = head + digs.join("");
    return res === FRAC_MIN_SENTINEL ? "" : res;
  }
  if (head === "a") return "Zz";
  if (head === "A") return "";
  const prevHead = String.fromCharCode(head.charCodeAt(0) - 1);
  return prevHead < "a" ? prevHead + "z".repeat(digs.length + 1) : prevHead + "z".repeat(digs.length - 1);
}

function midpoint(a, b) {
  let out = "";
  let i = 0;
  while (true) {
    const dA = i < a.length ? DIGITS.indexOf(a[i]) : 0;
    const dB = b && i < b.length ? DIGITS.indexOf(b[i]) : DIGITS.length;
    if (dA === dB) {
      out += DIGITS[dA];
      i++;
      continue;
    }
    if (dB - dA > 1) return out + DIGITS[Math.floor((dA + dB) / 2)];
    out += DIGITS[dA];
    return out + midpoint(a.slice(i + 1), "");
  }
}

export function buildBlockAnchorURI(space, relPath, blkID) {
  const sp = (space || "eng").trim();
  const rp = (relPath || "docs/untitled.fdbdoc.md").replace(/^\/+/, "");
  return `fdb://${sp}/vfs/file/${rp}#block:${blkID}`;
}

export function defaultSampleMarkdown() {
  return `---
fdb_schema: fdb.docir/v2
doc_id: doc_q3_arch_review
title: Q3 产品架构评审
language: zh-CN
---

# Q3 产品架构评审 <!-- #blk_h1_title -->

欢迎使用 **FDBase 富块文档工作台**（\`ext-doc\`）。普通正文保持纯净 *GFM Markdown*，支持标准 [块级引用链接](fdb://eng/vfs/file/docs/architecture.fdbdoc.md#block:blk_h1_title) 与零锁定 Git Diff。

:::callout{tone="warning" icon="alert" id="blk_call_rules"}
这里支持**完整的嵌套富文本**与子块列表：

- 纯 Go 静态侧车，零 Node.js 运行时依赖
- 所有多维表嵌入统一走 \`fld_*\` 不可变字段键
:::

## 里程碑与性能目标 <!-- #blk_h2_plan -->

:::columns{ratios="60,40" id="blk_cols_main"}
::::column
### 左栏：MVP 交付清单 <!-- #blk_h3_left -->

- [x] 完成扁平 Block Map 与 Base62 Fractional Indexing
- [x] 落地 .fdbdoc.md 双向无损编解码器
- [ ] 开启 V1 实时协同房间（Hot CRDT）
::::
::::column
:::toggle{summary="点击展开核心性能指标" open="true" id="blk_tog_sla"}
| 场景 | 目标 P95 |
| :--- | ---: |
| 1,000 块首屏渲染 | < 120 ms |
| 中文 IME 击键延迟 | < 16 ms |
:::
::::
:::

## 关联数据与代码示例 <!-- #blk_h2_embed -->

:::embed{uri="fdb://eng/tables/view/tbl_roadmap_kanban" height="360" id="blk_emb_roadmap"}
> [内嵌看板：Q3 研发路线图 · 12 条进行中任务]
:::

\`\`\`go
package main

func main() {
\t// FDBase ext-doc pure Apache-2.0 sidecar
}
\`\`\`
`;
}

export function parseFdbDocMarkdown(input) {
  const normalized = String(input || "").replace(/\r\n/g, "\n");
  const lines = normalized.split("\n");
  if (lines.length && lines[lines.length - 1] === "") lines.pop();

  const meta = { doc_id: "", title: "", language: "", hasFrontmatter: false };
  let idx = 0;
  if (lines.length >= 2 && lines[0].trim() === "---") {
    let endIdx = -1;
    for (let i = 1; i < lines.length; i++) {
      if (lines[i].trim() === "---") {
        endIdx = i;
        break;
      }
    }
    if (endIdx > 0 && lines.slice(1, endIdx).some((l) => l.includes(":"))) {
      meta.hasFrontmatter = true;
      for (const fl of lines.slice(1, endIdx)) {
        const c = fl.indexOf(":");
        if (c < 0) continue;
        const k = fl.slice(0, c).trim();
        const v = fl.slice(c + 1).trim().replace(/^["']|["']$/g, "");
        if (k === "doc_id") meta.doc_id = v;
        if (k === "title") meta.title = v;
        if (k === "language") meta.language = v;
      }
      idx = endIdx + 1;
    }
  }

  let autoSeq = 1;
  const blocks = parseLines(lines.slice(idx), () => `blk_${String(autoSeq++).padStart(4, "0")}`);
  assignSortKeys(blocks);
  return {
    schema: "fdb.docir/v2",
    doc_id: meta.doc_id,
    title: meta.title,
    language: meta.language,
    hasFrontmatter: meta.hasFrontmatter,
    version: 1,
    blocks,
  };
}

function assignSortKeys(blocks) {
  let prev = "";
  for (const b of blocks) {
    if (!b.sort_key) b.sort_key = generateKeyBetween(prev, "");
    prev = b.sort_key;
    if (Array.isArray(b.children) && b.children.length) assignSortKeys(b.children);
  }
}

function findFirstHeading(blocks) {
  for (const b of blocks) {
    if (b.type === "heading" && b.text) return b.text;
  }
  return "";
}

function stripAnchor(text) {
  const m = text.match(ANCHOR_SUFFIX_RE);
  if (!m) return { content: text, id: "" };
  return { content: text.slice(0, m.index), id: m[1] };
}

function parseAttrs(raw) {
  const out = {};
  if (!raw) return out;
  let m;
  ATTR_PAIR_RE.lastIndex = 0;
  while ((m = ATTR_PAIR_RE.exec(raw)) !== null) out[m[1]] = m[2];
  return out;
}

function findDirectiveClose(lines, start, colons) {
  let depth = 1;
  let inCode = false;
  for (let j = start; j < lines.length; j++) {
    const t = lines[j].trim();
    if (t.startsWith("```")) {
      inCode = !inCode;
      continue;
    }
    if (inCode) continue;
    const om = t.match(DIRECTIVE_OPEN_RE);
    if (om && om[1].length === colons) {
      depth++;
      continue;
    }
    const cm = t.match(DIRECTIVE_CLOSE_RE);
    if (cm && cm[1].length === colons) {
      depth--;
      if (depth === 0) return j;
    }
  }
  return -1;
}

function parseHeading(trimmed) {
  let lvl = 0;
  while (lvl < trimmed.length && trimmed[lvl] === "#") lvl++;
  if (lvl < 1 || lvl > 6 || trimmed[lvl] !== " ") return null;
  return { level: lvl, rest: trimmed.slice(lvl + 1).trim() };
}

function splitCells(line) {
  return line.trim().replace(/^\|/, "").replace(/\|$/, "").split("|").map((s) => s.trim());
}

function isTableSep(line) {
  if (!line.startsWith("|")) return false;
  const cells = splitCells(line);
  return cells.length > 0 && cells.every((c) => TABLE_SEP_CELL_RE.test(c));
}

function isListLine(t) {
  return t.startsWith("- ") || t.startsWith("* ") || ORDERED_ITEM_RE.test(t);
}

function parseLines(lines, nextId) {
  const out = [];
  let i = 0;
  while (i < lines.length) {
    const trimmed = lines[i].trim();
    if (!trimmed) {
      i++;
      continue;
    }

    const dm = trimmed.match(DIRECTIVE_OPEN_RE);
    if (dm) {
      const colons = dm[1].length;
      const name = dm[2];
      const attrs = parseAttrs(dm[3]);
      const closeIdx = findDirectiveClose(lines, i + 1, colons);
      if (closeIdx < 0) throw new Error(`Unclosed directive :::${name}`);
      const inner = lines.slice(i + 1, closeIdx);
      const id = attrs.id || nextId();
      const explicit_id = Boolean(attrs.id);
      if (name === "callout") {
        out.push({
          id,
          explicit_id,
          type: "callout",
          props: { tone: attrs.tone || "info", icon: attrs.icon || "" },
          children: parseLines(inner, nextId),
        });
      } else if (name === "columns") {
        const ratios = (attrs.ratios || "50,50")
          .split(",")
          .map((x) => Number(x.trim()))
          .filter((x) => x > 0);
        out.push({
          id,
          explicit_id,
          type: "columns",
          props: { ratios: ratios.length ? ratios : [50, 50] },
          children: parseLines(inner, nextId),
        });
      } else if (name === "column") {
        out.push({ id, explicit_id, type: "column", props: {}, children: parseLines(inner, nextId) });
      } else if (name === "toggle") {
        out.push({
          id,
          explicit_id,
          type: "toggle",
          props: { summary: attrs.summary || "Toggle", open: attrs.open !== "false" },
          children: parseLines(inner, nextId),
        });
      } else if (name === "embed") {
        const uri = attrs.uri || "";
        if (!uri.startsWith("fdb://") || uri.includes("..")) throw new Error(`Invalid embed uri: ${uri}`);
        const summary = inner
          .map((l) => l.trim())
          .filter((l) => l && !l.startsWith("<!--"))
          .map((l) => l.replace(/^>\s?/, ""))
          .join("\n");
        out.push({
          id,
          explicit_id,
          type: "resource_embed",
          props: { uri, height: Number(attrs.height) || 360, fallback_summary: summary },
        });
      }
      i = closeIdx + 1;
      continue;
    }

    if (trimmed.startsWith("```")) {
      const lang = trimmed.slice(3).trim();
      let closeIdx = -1;
      for (let j = i + 1; j < lines.length; j++) {
        if (lines[j].trim() === "```") {
          closeIdx = j;
          break;
        }
      }
      if (closeIdx < 0) throw new Error("Unclosed fenced code block");
      out.push({
        id: nextId(),
        explicit_id: false,
        type: "code",
        props: { language: lang },
        text: lines.slice(i + 1, closeIdx).join("\n"),
      });
      i = closeIdx + 1;
      continue;
    }

    if (trimmed === "---" || trimmed === "***" || trimmed === "___") {
      out.push({ id: nextId(), explicit_id: false, type: "divider", props: {} });
      i++;
      continue;
    }

    const hm = parseHeading(trimmed);
    if (hm) {
      const { content, id } = stripAnchor(hm.rest);
      out.push({
        id: id || nextId(),
        explicit_id: Boolean(id),
        type: "heading",
        props: { level: hm.level },
        text: content,
      });
      i++;
      continue;
    }

    if (trimmed.startsWith("|") && i + 1 < lines.length && isTableSep(lines[i + 1].trim())) {
      const header = splitCells(lines[i]);
      const sep = splitCells(lines[i + 1]);
      const aligns = sep.map((c) => (c.startsWith(":") && c.endsWith(":") ? "center" : c.endsWith(":") ? "right" : c.startsWith(":") ? "left" : ""));
      const rows = [header];
      i += 2;
      while (i < lines.length && lines[i].trim().startsWith("|")) {
        rows.push(splitCells(lines[i]));
        i++;
      }
      out.push({ id: nextId(), explicit_id: false, type: "table", props: { aligns }, rows });
      continue;
    }

    if (trimmed.startsWith(">")) {
      const q = [];
      while (i < lines.length && lines[i].trim().startsWith(">")) {
        q.push(lines[i].trim().replace(/^>\s?/, ""));
        i++;
      }
      const { content, id } = stripAnchor(q.join("\n"));
      out.push({ id: id || nextId(), explicit_id: Boolean(id), type: "blockquote", props: {}, text: content });
      continue;
    }

    if (isListLine(trimmed)) {
      const ordered = ORDERED_ITEM_RE.test(trimmed);
      let task = trimmed.startsWith("- [ ] ") || trimmed.startsWith("- [x] ") || trimmed.startsWith("- [X] ");
      const items = [];
      while (i < lines.length) {
        const t = lines[i].trim();
        if (!t) break;
        if (ordered) {
          const om = t.match(ORDERED_ITEM_RE);
          if (!om) break;
          const { content, id } = stripAnchor(om[1]);
          items.push({ id: id || nextId(), explicit_id: Boolean(id), text: content });
        } else if (t.startsWith("- [x] ") || t.startsWith("- [X] ") || t.startsWith("- [ ] ")) {
          task = true;
          const checked = t.startsWith("- [x] ") || t.startsWith("- [X] ");
          const { content, id } = stripAnchor(t.slice(6));
          items.push({ id: id || nextId(), explicit_id: Boolean(id), checked, text: content });
        } else if (t.startsWith("- ") || t.startsWith("* ")) {
          const { content, id } = stripAnchor(t.slice(2));
          items.push({ id: id || nextId(), explicit_id: Boolean(id), text: content });
        } else {
          break;
        }
        i++;
      }
      out.push({ id: nextId(), explicit_id: false, type: "list", props: { ordered, task }, items });
      continue;
    }

    const pLines = [];
    while (i < lines.length) {
      const t = lines[i].trim();
      if (!t || DIRECTIVE_OPEN_RE.test(t) || t.startsWith("```") || t === "---" || t === "***" || t === "___" || t.startsWith(">") || isListLine(t) || parseHeading(t)) break;
      if (t.startsWith("|") && i + 1 < lines.length && isTableSep(lines[i + 1].trim())) break;
      pLines.push(lines[i]);
      i++;
    }
    const { content, id } = stripAnchor(pLines.join("\n"));
    out.push({ id: id || nextId(), explicit_id: Boolean(id), type: "paragraph", props: {}, text: content });
  }
  return out;
}

export function serializeFdbDocMarkdown(doc) {
  const parts = [];
  if (doc.hasFrontmatter) {
    const fm = ["---", "fdb_schema: fdb.docir/v2"];
    if (doc.doc_id) fm.push(`doc_id: ${doc.doc_id}`);
    if (doc.title) fm.push(`title: ${doc.title}`);
    if (doc.language) fm.push(`language: ${doc.language}`);
    fm.push("---");
    parts.push(fm.join("\n"));
  }
  const body = serializeBlocks(doc.blocks || []);
  if (body) parts.push(body);
  return parts.length ? parts.join("\n\n") + "\n" : "";
}

function anchorSuffix(b) {
  return b.explicit_id && b.id ? ` <!-- #${b.id} -->` : "";
}

function serializeBlocks(blocks) {
  return blocks.map(serializeBlock).filter(Boolean).join("\n\n");
}

function serializeBlock(b) {
  switch (b.type) {
    case "heading": {
      const lvl = Math.min(6, Math.max(1, Number((b.props && b.props.level) || 1)));
      return `${"#".repeat(lvl)} ${b.text || ""}${anchorSuffix(b)}`;
    }
    case "paragraph":
      return `${b.text || ""}${anchorSuffix(b)}`;
    case "blockquote":
      return `${b.text || ""}${anchorSuffix(b)}`
        .split("\n")
        .map((l) => `> ${l}`)
        .join("\n");
    case "divider":
      return "---";
    case "code":
      return `\`\`\`${(b.props && b.props.language) || ""}\n${b.text || ""}\n\`\`\``;
    case "list": {
      const ordered = Boolean(b.props && b.props.ordered);
      const task = Boolean(b.props && b.props.task);
      return (b.items || [])
        .map((it, idx) => {
          const suf = anchorSuffix(it);
          if (ordered) return `${idx + 1}. ${it.text || ""}${suf}`;
          if (task || typeof it.checked === "boolean") return `- [${it.checked ? "x" : " "}] ${it.text || ""}${suf}`;
          return `- ${it.text || ""}${suf}`;
        })
        .join("\n");
    }
    case "table": {
      const rows = b.rows || [];
      if (!rows.length) return "";
      const aligns = (b.props && b.props.aligns) || [];
      const fmt = (r) => `| ${r.join(" | ")} |`;
      const seps = rows[0].map((_, i) => (aligns[i] === "center" ? ":---:" : aligns[i] === "right" ? "---:" : aligns[i] === "left" ? ":---" : "---"));
      return [fmt(rows[0]), `| ${seps.join(" | ")} |`, ...rows.slice(1).map(fmt)].join("\n");
    }
    case "callout": {
      const attrs = [];
      if (b.props && b.props.tone) attrs.push(`tone="${b.props.tone}"`);
      if (b.props && b.props.icon) attrs.push(`icon="${b.props.icon}"`);
      if (b.explicit_id && b.id) attrs.push(`id="${b.id}"`);
      const hdr = attrs.length ? `:::callout{${attrs.join(" ")}}` : ":::callout";
      return `${hdr}\n${serializeBlocks(b.children || [])}\n:::`;
    }
    case "columns": {
      const attrs = [];
      if (b.props && Array.isArray(b.props.ratios) && b.props.ratios.length) {
        attrs.push(`ratios="${b.props.ratios.map((r) => (r <= 1 ? Math.round(r * 100) : r)).join(",")}"`);
      }
      if (b.explicit_id && b.id) attrs.push(`id="${b.id}"`);
      const hdr = attrs.length ? `:::columns{${attrs.join(" ")}}` : ":::columns";
      const cols = (b.children || []).map((c) => `::::column\n${serializeBlocks(c.children || [])}\n::::`);
      return `${hdr}\n${cols.join("\n")}\n:::`;
    }
    case "toggle": {
      const attrs = [];
      if (b.props && b.props.summary) attrs.push(`summary="${b.props.summary}"`);
      attrs.push(`open="${Boolean(b.props && b.props.open)}"`);
      if (b.explicit_id && b.id) attrs.push(`id="${b.id}"`);
      return `:::toggle{${attrs.join(" ")}}\n${serializeBlocks(b.children || [])}\n:::`;
    }
    case "resource_embed": {
      const attrs = [];
      if (b.props && b.props.uri) attrs.push(`uri="${b.props.uri}"`);
      if (b.props && b.props.height) attrs.push(`height="${b.props.height}"`);
      if (b.explicit_id && b.id) attrs.push(`id="${b.id}"`);
      const sum = ((b.props && b.props.fallback_summary) || "")
        .split("\n")
        .filter(Boolean)
        .map((l) => `> ${l}`)
        .join("\n");
      return sum ? `:::embed{${attrs.join(" ")}}\n${sum}\n:::` : `:::embed{${attrs.join(" ")}}\n:::`;
    }
    default:
      return b.text || "";
  }
}

export function extractOutline(blocks, acc = []) {
  for (const b of blocks || []) {
    if (b.type === "heading") {
      acc.push({ id: b.id, level: (b.props && b.props.level) || 1, text: b.text || "Untitled" });
    }
    if (Array.isArray(b.children) && b.children.length) extractOutline(b.children, acc);
  }
  return acc;
}

export function countBlocks(blocks) {
  let n = 0;
  for (const b of blocks || []) {
    n++;
    if (Array.isArray(b.children)) n += countBlocks(b.children);
    if (Array.isArray(b.items)) n += b.items.length;
  }
  return n;
}
