// Lightweight client-side spreadsheet formula engine (Apache-2.0, zero external deps).
// Mirrors ext-sheet Go evaluator: SUM, AVERAGE, COUNT, MIN, MAX, IF, ROUND, ABS, CONCAT, SUMIF, VLOOKUP, FDB_TABLE + cycle guard.

export function colIndexToName(idx) {
  let n = idx + 1;
  let s = "";
  while (n > 0) {
    n -= 1;
    s = String.fromCharCode(65 + (n % 26)) + s;
    n = Math.floor(n / 26);
  }
  return s;
}

export function colNameToIndex(name) {
  const s = String(name || "").toUpperCase();
  let val = 0;
  for (let i = 0; i < s.length; i += 1) {
    const code = s.charCodeAt(i);
    if (code < 65 || code > 90) return -1;
    val = val * 26 + (code - 64);
  }
  return val - 1;
}

export function formatA1(r, c) {
  return `${colIndexToName(c)}${r + 1}`;
}

export function parseA1(ref) {
  const m = /^\$?([A-Za-z]{1,3})\$?(\d+)$/.exec(String(ref || "").trim());
  if (!m) return null;
  const col = colNameToIndex(m[1]);
  const row = parseInt(m[2], 10) - 1;
  if (col < 0 || row < 0) return null;
  return { row, col };
}

export function isLiveTableFormula(f) {
  return typeof f === "string" && /\bFDB_TABLE\s*\(/i.test(f);
}

export const FORMULA_CATALOG = [
  {
    name: "FDB_TABLE",
    signature: 'FDB_TABLE("table", "agg", "field", "filter")',
    summary: "实时聚合 FDBase 多维表数据 (SUM/AVG/COUNT/MIN/MAX/GET)",
    template: '=FDB_TABLE("orders", "SUM", "amount", "status=paid")',
    params: [
      { label: "table", hint: '多维表 slug，如 "orders" / "expenses"' },
      { label: "agg", hint: '聚合方式："SUM" | "AVG" | "COUNT" | "MIN" | "MAX" | "GET"' },
      { label: "field", hint: '目标字段 key，如 "amount"' },
      { label: "filter", hint: '可选过滤条件，如 "status=paid" 或 "region=华东"' },
    ],
  },
  { name: "SUM", signature: "SUM(range, ...)", summary: "区域或数值求和", template: "=SUM(C3:C5)" },
  { name: "AVERAGE", signature: "AVERAGE(range, ...)", summary: "区域算术平均值", template: "=AVERAGE(D3:D5)" },
  { name: "COUNT", signature: "COUNT(range, ...)", summary: "统计数值单元格个数", template: "=COUNT(C3:C5)" },
  { name: "MIN", signature: "MIN(range, ...)", summary: "返回最小值", template: "=MIN(C3:C5)" },
  { name: "MAX", signature: "MAX(range, ...)", summary: "返回最大值", template: "=MAX(C3:C5)" },
  { name: "IF", signature: "IF(cond, true_val, false_val)", summary: "条件分支判断", template: '=IF(E6>=600000, "达标", "待优化")' },
  { name: "IFERROR", signature: "IFERROR(expr, fallback)", summary: "公式错误时返回回退值", template: "=IFERROR(C3/D3, 0)" },
  { name: "ROUND", signature: "ROUND(number, digits)", summary: "按指定小数位四舍五入", template: "=ROUND(C3*D3, 2)" },
  { name: "ABS", signature: "ABS(number)", summary: "返回绝对值", template: "=ABS(C3-C4)" },
  { name: "CONCAT", signature: "CONCAT(a, b, ...)", summary: "拼接多个文本值", template: '=CONCAT(A3, "-", B3)' },
  { name: "SUMIF", signature: "SUMIF(criteria_range, criteria, sum_range)", summary: "按条件对区域求和", template: '=SUMIF(B3:B5, "华东", C3:C5)' },
  { name: "VLOOKUP", signature: "VLOOKUP(key, table_range, col_index)", summary: "首列查找并返回同行指定列值", template: '=VLOOKUP("企业知识引擎", A3:E5, 3)' },
];

function findSheet(wb, nameOrId) {
  if (!wb || !wb.sheets) return null;
  if (wb.sheets[nameOrId]) return wb.sheets[nameOrId];
  for (const sid of wb.sheetOrder || Object.keys(wb.sheets)) {
    const sh = wb.sheets[sid];
    if (sh && (sh.name === nameOrId || sh.name.toLowerCase() === String(nameOrId).toLowerCase())) {
      return sh;
    }
  }
  return null;
}

function getCell(sh, r, c) {
  if (!sh || !sh.cellData) return null;
  const row = sh.cellData[String(r)];
  return row ? row[String(c)] || null : null;
}

function tokenize(src) {
  const toks = [];
  let i = 0;
  const n = src.length;
  while (i < n) {
    const ch = src[i];
    if (/\s/.test(ch)) { i += 1; continue; }
    if ("(),:+-*/^&".includes(ch)) {
      toks.push({ k: ch === "(" ? "lp" : ch === ")" ? "rp" : ch === "," ? "cm" : ch === ":" ? "cl" : "op", t: ch });
      i += 1;
      continue;
    }
    if (ch === "=" || ch === "<" || ch === ">" || ch === "!") {
      const two = src.slice(i, i + 2);
      if (two === "<=" || two === ">=" || two === "<>" || two === "!=") {
        toks.push({ k: "op", t: two });
        i += 2;
      } else {
        toks.push({ k: "op", t: ch });
        i += 1;
      }
      continue;
    }
    if (ch === "\"") {
      i += 1;
      let s = "";
      while (i < n) {
        if (src[i] === "\"") {
          if (src[i + 1] === "\"") { s += "\""; i += 2; continue; }
          i += 1;
          break;
        }
        s += src[i];
        i += 1;
      }
      toks.push({ k: "str", t: s });
      continue;
    }
    if (/[0-9.]/.test(ch)) {
      let j = i;
      while (j < n && /[0-9.]/.test(src[j])) j += 1;
      let val = parseFloat(src.slice(i, j));
      if (src[j] === "%") { val /= 100; j += 1; }
      toks.push({ k: "num", t: val });
      i = j;
      continue;
    }
    let j = i;
    while (j < n && !/[\s(),:+\-*/^&=<>!"]/.test(src[j])) j += 1;
    const w = src.slice(i, j);
    if (w.includes("!") || parseA1(w)) toks.push({ k: "ref", t: w });
    else toks.push({ k: "id", t: w });
    i = j;
  }
  toks.push({ k: "eof", t: "" });
  return toks;
}

const DEMO_SNAPSHOTS = {
  orders: [
    { customer: "星核科技", amount: 218000, status: "paid", region: "华东" },
    { customer: "境舟制造", amount: 165000, status: "paid", region: "华北" },
    { customer: "云起生物", amount: 145000, status: "paid", region: "华东" },
    { customer: "远景能源", amount: 92000, status: "pending", region: "华南" },
  ],
  expenses: [
    { category: "cloud", amount: 48000, approved: true },
    { category: "ai_tokens", amount: 31500, approved: true },
    { category: "marketing", amount: 22000, approved: false },
  ],
};

function evalLocalFdbTable(table, agg, field, filter) {
  const rows = DEMO_SNAPSHOTS[String(table || "").toLowerCase()];
  if (!rows) return null;
  const preds = String(filter || "").trim() ? String(filter).split(/,|\s+AND\s+/i).map((x) => x.trim()).filter(Boolean) : [];
  const matched = rows.filter((r) => preds.every((pr) => {
    const m = /^([a-zA-Z_][a-zA-Z0-9_]*)\s*(!=|>=|<=|=|>|<)\s*(.+)$/.exec(pr);
    if (!m) return false;
    const lhs = r[m[1]];
    const op = m[2];
    const rhs = m[3].trim();
    const ln = Number(lhs);
    const rn = Number(rhs);
    if (!Number.isNaN(ln) && !Number.isNaN(rn) && typeof lhs === "number") {
      if (op === "=") return ln === rn;
      if (op === "!=") return ln !== rn;
      if (op === ">") return ln > rn;
      if (op === ">=") return ln >= rn;
      if (op === "<") return ln < rn;
      if (op === "<=") return ln <= rn;
    }
    const ls = String(lhs ?? "").toLowerCase();
    const rs = rhs.toLowerCase();
    return op === "=" ? ls === rs : op === "!=" ? ls !== rs : false;
  }));
  const op = String(agg || "").toUpperCase();
  if (op === "COUNT") return matched.length;
  if (op === "GET") return matched.length ? matched[0][field] ?? "" : "";
  const nums = matched.map((r) => Number(r[field])).filter((x) => !Number.isNaN(x));
  if (!nums.length) return 0;
  if (op === "SUM") return nums.reduce((a, b) => a + b, 0);
  if (op === "AVG") return nums.reduce((a, b) => a + b, 0) / nums.length;
  if (op === "MIN") return Math.min(...nums);
  if (op === "MAX") return Math.max(...nums);
  return "#VALUE!";
}

function isErrStr(v) {
  return typeof v === "string" && /^#(DIV\/0!|REF!|NAME\?|VALUE!|N\/A|CYCLE!|ERR!)$/.test(v);
}

export function recalculateWorkbookClient(wb) {
  if (!wb || !wb.sheets) return;
  const visiting = new Set();
  const cache = new Map();

  function parseQualRef(defSheet, raw) {
    let shName = defSheet;
    let cellPart = raw;
    const bang = raw.lastIndexOf("!");
    if (bang >= 0) {
      shName = raw.slice(0, bang).replace(/^'|'$/g, "");
      cellPart = raw.slice(bang + 1);
    }
    const coord = parseA1(cellPart);
    return coord ? { sheet: shName, ...coord } : null;
  }

  function evalCell(sheetName, r, c) {
    const sh = findSheet(wb, sheetName);
    if (!sh) return "#REF!";
    const key = `${sh.id}:${r}:${c}`;
    if (cache.has(key)) return cache.get(key);
    if (visiting.has(key)) return "#CYCLE!";
    const cell = getCell(sh, r, c);
    if (!cell) return "";
    if (cell.f && String(cell.f).trim().startsWith("=")) {
      visiting.add(key);
      const val = evalFormula(sh.name, cell.f, cell.v);
      visiting.delete(key);
      cache.set(key, val);
      return val;
    }
    const v = cell.v ?? "";
    cache.set(key, v);
    return v;
  }

  function evalFormula(sheetName, rawFormula, existingCached) {
    const expr = String(rawFormula || "").trim().replace(/^=/, "").trim();
    if (!expr) return "";
    let toks;
    try { toks = tokenize(expr); } catch { return "#VALUE!"; }
    let pos = 0;
    const peek = () => toks[pos] || { k: "eof", t: "" };
    const next = () => toks[pos++] || { k: "eof", t: "" };

    function toNum(v) {
      if (typeof v === "number") return v;
      if (typeof v === "boolean") return v ? 1 : 0;
      if (v === "" || v == null) return 0;
      const n = Number(String(v).replace(/,/g, ""));
      return Number.isNaN(n) ? NaN : n;
    }

    function parseCmp() {
      let l = parseConcat();
      while (peek().k === "op" && ["=", "<>", "!=", "<", "<=", ">", ">="].includes(peek().t)) {
        const op = next().t;
        const r = parseConcat();
        if (isErrStr(l)) return l;
        if (isErrStr(r)) return r;
        const ln = toNum(l);
        const rn = toNum(r);
        let cmp;
        if (typeof l === "number" && typeof r === "number") cmp = ln === rn ? 0 : ln < rn ? -1 : 1;
        else cmp = String(l).toLowerCase().localeCompare(String(r).toLowerCase());
        if (op === "=") l = cmp === 0;
        else if (op === "<>" || op === "!=") l = cmp !== 0;
        else if (op === "<") l = cmp < 0;
        else if (op === "<=") l = cmp <= 0;
        else if (op === ">") l = cmp > 0;
        else l = cmp >= 0;
      }
      return l;
    }

    function parseConcat() {
      let l = parseAdd();
      while (peek().k === "op" && peek().t === "&") {
        next();
        const r = parseAdd();
        if (isErrStr(l)) return l;
        if (isErrStr(r)) return r;
        l = String(l) + String(r);
      }
      return l;
    }

    function parseAdd() {
      let l = parseMul();
      while (peek().k === "op" && (peek().t === "+" || peek().t === "-")) {
        const op = next().t;
        const r = parseMul();
        if (isErrStr(l)) return l;
        if (isErrStr(r)) return r;
        const a = toNum(l); const b = toNum(r);
        if (Number.isNaN(a) || Number.isNaN(b)) return "#VALUE!";
        l = op === "+" ? a + b : a - b;
      }
      return l;
    }

    function parseMul() {
      let l = parseUnary();
      while (peek().k === "op" && (peek().t === "*" || peek().t === "/" || peek().t === "^")) {
        const op = next().t;
        const r = parseUnary();
        if (isErrStr(l)) return l;
        if (isErrStr(r)) return r;
        const a = toNum(l); const b = toNum(r);
        if (Number.isNaN(a) || Number.isNaN(b)) return "#VALUE!";
        if (op === "/" && b === 0) return "#DIV/0!";
        l = op === "*" ? a * b : op === "/" ? a / b : Math.pow(a, b);
      }
      return l;
    }

    function parseUnary() {
      if (peek().k === "op" && (peek().t === "+" || peek().t === "-")) {
        const op = next().t;
        const v = parseUnary();
        if (isErrStr(v)) return v;
        const n = toNum(v);
        return Number.isNaN(n) ? "#VALUE!" : op === "-" ? -n : n;
      }
      return parsePrimary();
    }

    function parsePrimary() {
      const tk = peek();
      if (tk.k === "num") { next(); return tk.t; }
      if (tk.k === "str") { next(); return tk.t; }
      if (tk.k === "lp") { next(); const v = parseCmp(); if (peek().k === "rp") next(); return v; }
      if (tk.k === "ref") {
        next();
        const qr = parseQualRef(sheetName, tk.t);
        return qr ? evalCell(qr.sheet, qr.row, qr.col) : "#REF!";
      }
      if (tk.k === "id") {
        next();
        const up = tk.t.toUpperCase();
        if (peek().k === "lp") return parseCall(up);
        if (up === "TRUE") return true;
        if (up === "FALSE") return false;
        return "#NAME?";
      }
      return "#VALUE!";
    }

    function parseCall(name) {
      next(); // (
      const args = [];
      if (peek().k !== "rp") {
        while (true) {
          if (peek().k === "ref" && toks[pos + 1] && toks[pos + 1].k === "cl" && toks[pos + 2] && toks[pos + 2].k === "ref") {
            const s1 = parseQualRef(sheetName, next().t);
            next();
            const s2 = parseQualRef(s1 ? s1.sheet : sheetName, next().t);
            if (!s1 || !s2) args.push({ val: "#REF!" });
            else args.push({
              isRange: true,
              sheet: s2.sheet,
              r1: Math.min(s1.row, s2.row), c1: Math.min(s1.col, s2.col),
              r2: Math.max(s1.row, s2.row), c2: Math.max(s1.col, s2.col),
            });
          } else {
            args.push({ val: parseCmp() });
          }
          if (peek().k === "cm") { next(); continue; }
          break;
        }
      }
      if (peek().k === "rp") next();
      return evalFn(name, args);
    }

    function flatten(args) {
      const out = [];
      for (const a of args) {
        if (a.isRange) {
          for (let r = a.r1; r <= a.r2; r += 1) {
            for (let c = a.c1; c <= a.c2; c += 1) {
              const v = evalCell(a.sheet, r, c);
              if (isErrStr(v)) return { err: v };
              out.push(v);
            }
          }
        } else {
          if (isErrStr(a.val)) return { err: a.val };
          out.push(a.val);
        }
      }
      return { vals: out };
    }

    function evalFn(name, args) {
      if (name === "FDB_TABLE") {
        const res = evalLocalFdbTable(args[0]?.val, args[1]?.val, args[2]?.val, args[3]?.val);
        if (res !== null) return res;
        return existingCached !== undefined ? existingCached : "#N/A";
      }
      if (name === "IF") {
        if (isErrStr(args[0]?.val)) return args[0].val;
        return args[0]?.val ? (args[1]?.val ?? true) : (args[2]?.val ?? false);
      }
      if (name === "IFERROR") return isErrStr(args[0]?.val) ? (args[1]?.val ?? "") : (args[0]?.val ?? "");
      if (name === "ROUND") {
        const n = toNum(args[0]?.val); const d = toNum(args[1]?.val ?? 0);
        if (Number.isNaN(n) || Number.isNaN(d)) return "#VALUE!";
        const f = Math.pow(10, Math.trunc(d));
        return Math.round(n * f) / f;
      }
      if (name === "ABS") {
        const n = toNum(args[0]?.val);
        return Number.isNaN(n) ? "#VALUE!" : Math.abs(n);
      }
      if (name === "SUMIF") {
        const cr = args[0]; const crit = String(args[1]?.val ?? "").trim(); const sr = args[2] || cr;
        if (!cr || !cr.isRange || !sr.isRange) return "#VALUE!";
        let sum = 0;
        for (let dr = 0; dr <= cr.r2 - cr.r1; dr += 1) {
          for (let dc = 0; dc <= cr.c2 - cr.c1; dc += 1) {
            const cv = evalCell(cr.sheet, cr.r1 + dr, cr.c1 + dc);
            if (String(cv).toLowerCase() === crit.toLowerCase()) {
              const sv = evalCell(sr.sheet, sr.r1 + dr, sr.c1 + dc);
              if (typeof sv === "number") sum += sv;
            }
          }
        }
        return sum;
      }
      if (name === "VLOOKUP") {
        const key = args[0]?.val; const tbl = args[1]; const col = Math.trunc(toNum(args[2]?.val));
        if (!tbl || !tbl.isRange || col < 1 || col > tbl.c2 - tbl.c1 + 1) return "#REF!";
        for (let r = tbl.r1; r <= tbl.r2; r += 1) {
          const kv = evalCell(tbl.sheet, r, tbl.c1);
          if (String(kv).toLowerCase() === String(key).toLowerCase()) return evalCell(tbl.sheet, r, tbl.c1 + col - 1);
        }
        return "#N/A";
      }
      const fl = flatten(args);
      if (fl.err) return fl.err;
      const nums = fl.vals.filter((v) => typeof v === "number");
      if (name === "SUM") return nums.reduce((a, b) => a + b, 0);
      if (name === "AVERAGE" || name === "AVG") return nums.length ? nums.reduce((a, b) => a + b, 0) / nums.length : "#DIV/0!";
      if (name === "COUNT") return nums.length;
      if (name === "MIN") return nums.length ? Math.min(...nums) : 0;
      if (name === "MAX") return nums.length ? Math.max(...nums) : 0;
      if (name === "CONCAT" || name === "CONCATENATE") return fl.vals.map((v) => String(v ?? "")).join("");
      return "#NAME?";
    }

    return parseCmp();
  }

  for (const sid of wb.sheetOrder || Object.keys(wb.sheets)) {
    const sh = wb.sheets[sid];
    if (!sh || !sh.cellData) continue;
    for (const [rk, rowMap] of Object.entries(sh.cellData)) {
      const r = parseInt(rk, 10);
      for (const [ck, cell] of Object.entries(rowMap || {})) {
        if (!cell || !cell.f) continue;
        const c = parseInt(ck, 10);
        const val = evalCell(sh.name, r, c);
        cell.v = val;
        cell.t = typeof val === "number" ? 2 : typeof val === "boolean" ? 3 : 1;
      }
    }
  }
}
