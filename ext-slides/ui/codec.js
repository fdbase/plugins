// Lightweight bidirectional .fdbslides.json <-> --- paginated Markdown codec
// and built-in sample deck for instant local & offline editing.

export const LAYOUTS = [
  "cover",
  "section",
  "two-col",
  "three-col",
  "metric-strip",
  "timeline",
  "split-media",
  "quote",
  "table-focus",
];

export function createSampleDeck() {
  return {
    schema: "fdb.docir/v2",
    modality: "deck",
    id: "deck_sample_fdbase",
    title: "FDBase AI-Native Slides Studio",
    author: "FDBase Open Office Suite",
    aspect_ratio: "16:9",
    theme: { preset: "paper" },
    slides: [
      {
        id: "card_1",
        layout: "cover",
        title: "AI-Native Declarative Presentations",
        slots: {
          subtitle: "Semantic Card Flow • Lossless Markdown • Editable PPTX • Zero-WebView Mobile",
          footer: "FDBase ext-slides · Apache-2.0 · Offline-First",
        },
        speakerNotes: "Welcome to ext-slides. Use Arrow keys or Space to navigate, N for notes, and Esc for Grid Overview.",
      },
      {
        id: "card_2",
        layout: "metric-strip",
        title: "Engineering & Performance Highlights",
        slots: {
          subtitle: "Zero main-bundle overhead and instant AI card patching",
          metrics: [
            { label: "Host Web Delta", value: "0 B", delta: "Sandboxed iframe", trend: "flat" },
            { label: "Studio Bundle", value: "< 20 KiB", delta: "Gzipped", trend: "up" },
            { label: "Semantic Layouts", value: "9", delta: "Zero overlap", trend: "up" },
            { label: "Egress Domains", value: "0", delta: "100% Offline", trend: "flat" },
          ],
          body: "Every visual token inherits live from FDBase Tone UI v1.3 via MessageChannel.",
        },
        speakerNotes: "Emphasize zero CDN dependencies and automatic light/dark theme sync.",
      },
      {
        id: "card_3",
        layout: "two-col",
        title: "Declarative Cards vs. Freeform Pixel Canvases",
        slots: {
          columns: [
            [
              "Freeform Canvas Risks",
              "LLMs miscalculate pixel bounding boxes and line wrapping",
              "Text boxes overlap across devices and locales",
              "Fixed 16:9 slides become unreadable on mobile screens",
            ],
            [
              "Declarative Card Flow",
              "AI selects semantic layouts and structured slots",
              "CSS Grid guarantees balanced whitespace and zero overlap",
              "Compiles natively to L1 Tone IR for mobile reading",
            ],
          ],
        },
        speakerNotes: "Highlight why semantic layouts eliminate broken AI-generated slides.",
      },
      {
        id: "card_4",
        layout: "timeline",
        title: "Open Office Suite Delivery Roadmap",
        slots: {
          timeline: [
            { date: "Phase 0", title: "DocIR v2 Freeze", status: "done", description: "Unified fdb.docir/v2 schema & parity vectors" },
            { date: "Phase 1", title: "ext-slides MVP", status: "active", description: "Card flow studio, Markdown sync, pure-Go PPTX & Tone IR" },
            { date: "Phase 2", title: "Live Ontology Cards", status: "planned", description: "Bind real-time fdb:// metrics and tables" },
          ],
        },
        speakerNotes: "Review completed milestones and next steps.",
      },
      {
        id: "card_5",
        layout: "table-focus",
        title: "Multi-Surface Delivery Matrix",
        slots: {
          table: {
            headers: ["Surface", "Engine", "Offline", "License"],
            rows: [
              ["Web / Desktop", "Sandboxed Slot Iframe (Tone UI)", "Yes", "Apache-2.0"],
              ["Mobile App", "Native L1 Tone IR (Zero WebView)", "Yes", "Apache-2.0"],
              ["AI / Git", ".slides.md <-> .fdbslides.json", "Yes", "Apache-2.0"],
              ["Client Export", "Pure-Go Editable OOXML .pptx", "Yes", "Apache-2.0"],
            ],
          },
        },
        speakerNotes: "Every surface stays strictly Apache-2.0 and offline-capable.",
      },
      {
        id: "card_6",
        layout: "quote",
        title: "Design Philosophy",
        slots: {
          quote: {
            text: "Structure content once in semantic cards; render beautifully on stage, in Git diffs, in PowerPoint, and on mobile without manual pixel pushing.",
            author: "FDBase Architecture Group",
            role: "ADR-0008 / Open Office Suite",
          },
        },
        speakerNotes: "Close with key takeaway and open for questions.",
      },
    ],
  };
}

function q(v) {
  return JSON.stringify(String(v ?? ""));
}

export function deckToMarkdown(deck) {
  const lines = [];
  const slides = Array.isArray(deck.slides) ? deck.slides : [];
  slides.forEach((s, i) => {
    lines.push("---");
    if (i === 0) {
      lines.push(`schema: ${q(deck.schema || "fdb.docir/v2")}`);
      if (deck.id) lines.push(`deck_id: ${q(deck.id)}`);
      lines.push(`deck_title: ${q(deck.title || "Untitled Deck")}`);
      if (deck.author) lines.push(`author: ${q(deck.author)}`);
      lines.push(`aspect_ratio: ${q(deck.aspect_ratio || "16:9")}`);
      lines.push(`theme: ${q((deck.theme && deck.theme.preset) || "paper")}`);
    }
    lines.push(`id: ${q(s.id || `card_${i + 1}`)}`);
    lines.push(`layout: ${q(s.layout || "two-col")}`);
    const sl = s.slots || {};
    if (sl.footer) lines.push(`footer: ${q(sl.footer)}`);
    if (sl.media && sl.media.kind) lines.push(`media_kind: ${q(sl.media.kind)}`);
    lines.push("---", "");

    if (s.title) lines.push(`# ${s.title.replace(/\n/g, "\\n")}`);
    if (sl.subtitle) lines.push(`## ${sl.subtitle.replace(/\n/g, "\\n")}`);
    if (s.title || sl.subtitle) lines.push("");

    if (s.layout === "two-col" || s.layout === "three-col") {
      const cols = Array.isArray(sl.columns) ? sl.columns : [];
      cols.forEach((col, ci) => {
        if (ci > 0) lines.push("", "::col::", "");
        (col || []).forEach((item) => lines.push(`- ${item}`));
      });
    } else if (s.layout === "metric-strip") {
      (sl.metrics || []).forEach((m) => {
        let meta = "";
        if (m.delta || m.trend) {
          meta = m.trend ? ` (${m.delta || ""} | ${m.trend})` : ` (${m.delta})`;
        }
        lines.push(`- **${m.label || ""}**: ${m.value || ""}${meta}`);
      });
    } else if (s.layout === "timeline") {
      (sl.timeline || []).forEach((t) => {
        const st = t.status ? ` (${t.status})` : "";
        const desc = t.description ? `: ${t.description}` : "";
        lines.push(`- [${t.date || ""}] **${t.title || ""}**${st}${desc}`);
      });
    } else if (s.layout === "split-media") {
      if (sl.media && (sl.media.url || sl.media.alt || sl.media.caption)) {
        const cap = sl.media.caption ? ` "${sl.media.caption.replace(/"/g, '\\"')}"` : "";
        lines.push(`![${sl.media.alt || ""}](${sl.media.url || "about:blank"}${cap})`, "");
      }
    } else if (s.layout === "quote") {
      if (sl.quote) {
        String(sl.quote.text || "").split("\n").forEach((l) => lines.push(`> ${l}`));
        if (sl.quote.author || sl.quote.role) {
          lines.push(`> — ${sl.quote.author || ""}${sl.quote.role ? ` | ${sl.quote.role}` : ""}`);
        }
      }
    } else if (s.layout === "table-focus") {
      if (sl.table && Array.isArray(sl.table.headers) && sl.table.headers.length > 0) {
        const rowStr = (cells) => `| ${cells.map((c) => String(c ?? "").replace(/\|/g, "\\|")).join(" | ")} |`;
        lines.push(rowStr(sl.table.headers));
        lines.push(rowStr(sl.table.headers.map(() => "---")));
        (sl.table.rows || []).forEach((r) => lines.push(rowStr(r)));
      }
    }

    if (sl.body) lines.push("", sl.body);
    if (Array.isArray(sl.bullets) && sl.bullets.length > 0) {
      lines.push("");
      sl.bullets.forEach((b) => lines.push(`- ${b}`));
    }
    if (s.speakerNotes) {
      lines.push("", "<!-- notes:", String(s.speakerNotes).replace(/-->/g, "--\\>"), "-->");
    }
    lines.push("");
  });
  return lines.join("\n").trim() + "\n";
}

function unquote(val) {
  const s = String(val || "").trim();
  if (s.startsWith('"') && s.endsWith('"')) {
    try { return JSON.parse(s); } catch { return s.slice(1, -1); }
  }
  if (s.startsWith("'") && s.endsWith("'")) return s.slice(1, -1);
  return s;
}

function isYAML(block) {
  const ls = block.trim().split("\n").map((l) => l.trim()).filter(Boolean);
  return ls.length > 0 && ls.every((l) => /^[a-zA-Z0-9_-]+:\s*.*$/.test(l));
}

function parseYAML(block) {
  const obj = {};
  for (const line of block.split("\n")) {
    const idx = line.indexOf(":");
    if (idx <= 0) continue;
    obj[line.slice(0, idx).trim()] = unquote(line.slice(idx + 1));
  }
  return obj;
}

function splitSegments(md) {
  const segs = [];
  let cur = [];
  let inFence = false;
  let inNotes = false;
  for (const line of md.replace(/\r\n/g, "\n").split("\n")) {
    const t = line.trim();
    if (!inNotes && (t.startsWith("```") || t.startsWith("~~~"))) {
      inFence = !inFence;
      cur.push(line);
      continue;
    }
    if (!inFence) {
      if (t.startsWith("<!-- notes:")) {
        inNotes = !t.endsWith("-->") || t.length <= 14;
        cur.push(line);
        continue;
      }
      if (inNotes) {
        cur.push(line);
        if (t.includes("-->")) inNotes = false;
        continue;
      }
      if (t === "---") {
        segs.push(cur.join("\n"));
        cur = [];
        continue;
      }
    }
    cur.push(line);
  }
  segs.push(cur.join("\n"));
  return segs;
}

export function markdownToDeck(md) {
  const segs = splitSegments(md);
  const deck = {
    schema: "fdb.docir/v2",
    modality: "deck",
    title: "Untitled Deck",
    aspect_ratio: "16:9",
    theme: { preset: "paper" },
    slides: [],
  };

  const rawSlides = [];
  let i = 0;
  if (segs.length >= 2 && !segs[0].trim() && isYAML(segs[1])) {
    const fm = parseYAML(segs[1]);
    if (fm.deck_id) deck.id = fm.deck_id;
    if (fm.deck_title || fm.title) deck.title = fm.deck_title || fm.title;
    if (fm.author) deck.author = fm.author;
    if (fm.aspect_ratio) deck.aspect_ratio = fm.aspect_ratio;
    if (fm.theme) deck.theme.preset = fm.theme;
    const body = segs[2] || "";
    i = segs.length >= 3 ? 3 : 2;
    if (body.trim() || fm.id || fm.layout) rawSlides.push({ fm, body });
  }
  while (i < segs.length) {
    if (isYAML(segs[i]) && i + 1 < segs.length) {
      rawSlides.push({ fm: parseYAML(segs[i]), body: segs[i + 1] });
      i += 2;
    } else {
      if (segs[i].trim()) rawSlides.push({ fm: {}, body: segs[i] });
      i += 1;
    }
  }
  if (rawSlides.length === 0) throw new Error("No slides found in Markdown");

  deck.slides = rawSlides.map(({ fm, body }, idx) => {
    let notes = "";
    const nStart = body.indexOf("<!-- notes:");
    if (nStart >= 0) {
      const nEnd = body.indexOf("-->", nStart);
      if (nEnd > nStart) {
        notes = body.slice(nStart + 11, nEnd).trim().replace(/--\\>/g, "-->");
        body = `${body.slice(0, nStart)}\n${body.slice(nEnd + 3)}`;
      }
    }
    const card = {
      id: fm.id || `card_${idx + 1}`,
      layout: LAYOUTS.includes(fm.layout) ? fm.layout : (idx === 0 ? "cover" : "two-col"),
      title: "",
      slots: {},
      speakerNotes: notes,
    };
    if (fm.footer) card.slots.footer = fm.footer;

    const rest = [];
    for (const line of body.trim().split("\n")) {
      const t = line.trim();
      if (!card.title && t.startsWith("# ")) {
        card.title = t.slice(2).trim();
      } else if (!card.slots.subtitle && t.startsWith("## ")) {
        card.slots.subtitle = t.slice(3).trim();
      } else {
        rest.push(line);
      }
    }
    const content = rest.join("\n").trim();

    if (card.layout === "two-col" || card.layout === "three-col") {
      if (content.includes("::col::")) {
        card.slots.columns = content.split("::col::").map((p) =>
          p.trim().split("\n").map((l) => l.trim().replace(/^[-*]\s+/, "")).filter(Boolean)
        );
      } else {
        parseBodyBullets(card.slots, content);
      }
    } else if (card.layout === "metric-strip") {
      card.slots.metrics = [];
      const extra = [];
      for (const l of content.split("\n")) {
        const m = l.trim().match(/^-\s+\*\*(.+?)\*\*:\s*(.+)$/);
        if (m) {
          let val = m[2].trim();
          let delta = "";
          let trend = "";
          const pIdx = val.lastIndexOf(" (");
          if (pIdx > 0 && val.endsWith(")")) {
            const meta = val.slice(pIdx + 2, -1);
            val = val.slice(0, pIdx).trim();
            const parts = meta.split(" | ");
            delta = parts[0] || "";
            trend = parts[1] || "";
          }
          card.slots.metrics.push({ label: m[1].trim(), value: val, delta, trend });
        } else {
          extra.push(l);
        }
      }
      parseBodyBullets(card.slots, extra.join("\n"));
    } else if (card.layout === "timeline") {
      card.slots.timeline = [];
      const extra = [];
      for (const l of content.split("\n")) {
        const m = l.trim().match(/^-\s+\[([^\]]+)\]\s+\*\*(.+?)\*\*(?:\s+\(([^)]+)\))?(?::\s*(.*))?$/);
        if (m) {
          card.slots.timeline.push({ date: m[1].trim(), title: m[2].trim(), status: (m[3] || "").trim(), description: (m[4] || "").trim() });
        } else {
          extra.push(l);
        }
      }
      parseBodyBullets(card.slots, extra.join("\n"));
    } else if (card.layout === "split-media") {
      const extra = [];
      for (const l of content.split("\n")) {
        const m = !card.slots.media && l.trim().match(/^!\[([^\]]*)\]\(([^)\s]+)(?:\s+"([^"]*)")?\)$/);
        if (m) {
          card.slots.media = { alt: m[1], url: m[2] === "about:blank" ? "" : m[2], caption: m[3] || "", kind: fm.media_kind || "image" };
        } else {
          extra.push(l);
        }
      }
      parseBodyBullets(card.slots, extra.join("\n"));
    } else if (card.layout === "quote") {
      const qLines = [];
      let author = "";
      let role = "";
      const extra = [];
      for (const l of content.split("\n")) {
        const t = l.trim();
        if (t.startsWith("> ")) {
          const qt = t.slice(2);
          if (qt.startsWith("— ") || qt.startsWith("-- ")) {
            const parts = qt.replace(/^(— |-- )/, "").split(" | ");
            author = (parts[0] || "").trim();
            role = (parts[1] || "").trim();
          } else {
            qLines.push(qt);
          }
        } else {
          extra.push(l);
        }
      }
      if (qLines.length || author) card.slots.quote = { text: qLines.join("\n"), author, role };
      parseBodyBullets(card.slots, extra.join("\n"));
    } else if (card.layout === "table-focus") {
      const tLines = [];
      const extra = [];
      for (const l of content.split("\n")) {
        const t = l.trim();
        if (t.startsWith("|") && t.endsWith("|")) tLines.push(t);
        else extra.push(l);
      }
      if (tLines.length >= 2) {
        const splitRow = (r) => r.slice(1, -1).split("|").map((c) => c.trim());
        card.slots.table = { headers: splitRow(tLines[0]), rows: tLines.slice(2).map(splitRow) };
      }
      parseBodyBullets(card.slots, extra.join("\n"));
    } else {
      parseBodyBullets(card.slots, content);
    }
    return card;
  });
  return deck;
}

function parseBodyBullets(slots, text) {
  const bullets = [];
  const body = [];
  for (const l of String(text || "").split("\n")) {
    const t = l.trim();
    if (t.startsWith("- ") || t.startsWith("* ")) bullets.push(t.slice(2).trim());
    else body.push(l);
  }
  const bStr = body.join("\n").trim();
  if (bStr) slots.body = bStr;
  if (bullets.length) slots.bullets = bullets;
}
