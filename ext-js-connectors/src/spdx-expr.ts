// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

/**
 * Strict OSI permissive SPDX license allowlist.
 * Only packages (and all of their transitive dependencies) whose license
 * expression evaluates cleanly against this set are permitted to load.
 */
export const ALLOWED_OSI_LICENSES: ReadonlySet<string> = new Set([
  "MIT",
  "Apache-2.0",
  "ISC",
  "BSD-2-Clause",
  "BSD-3-Clause",
  "0BSD",
  "BlueOak-1.0.0",
  "CC0-1.0",
  "Unlicense",
]);

const ALLOWED_CANONICAL_MAP: ReadonlyMap<string, string> = new Map(
  Array.from(ALLOWED_OSI_LICENSES, (id) => [id.toLowerCase(), id]),
);

const FORBIDDEN_LICENSE_PATTERNS: readonly RegExp[] = [
  /licenseref-n8n/i,
  /\bsul\b/i,
  /sustainable[\s-]+use/i,
  /\bsee[\s-]+license\b/i,
  /\bunlicensed\b/i,
  /\bgpl\b/i,
  /\bagpl\b/i,
  /\blgpl\b/i,
  /\bsspl\b/i,
  /\bbsl\b/i,
  /\bbusl\b/i,
  /commons-clause/i,
  /elastic-2\.0/i,
];

export interface SpdxEvaluation {
  readonly allowed: boolean;
  readonly normalized: string;
  readonly reason?: string;
}

type Token =
  | { kind: "lparen" }
  | { kind: "rparen" }
  | { kind: "op"; value: "AND" | "OR" | "WITH" }
  | { kind: "id"; value: string };

function tokenizeSpdx(expr: string): Token[] | null {
  const tokens: Token[] = [];
  let i = 0;
  while (i < expr.length) {
    const ch = expr[i]!;
    if (/\s/.test(ch)) {
      i += 1;
      continue;
    }
    if (ch === "(") {
      tokens.push({ kind: "lparen" });
      i += 1;
      continue;
    }
    if (ch === ")") {
      tokens.push({ kind: "rparen" });
      i += 1;
      continue;
    }
    let j = i;
    while (j < expr.length && !/[\s()]/.test(expr[j]!)) {
      j += 1;
    }
    const word = expr.slice(i, j);
    if (word === "AND" || word === "OR" || word === "WITH") {
      tokens.push({ kind: "op", value: word });
    } else if (/^[A-Za-z0-9.+_-]+$/.test(word)) {
      tokens.push({ kind: "id", value: word });
    } else {
      return null;
    }
    i = j;
  }
  return tokens;
}

class SpdxParser {
  private readonly tokens: readonly Token[];
  private pos = 0;

  constructor(tokens: readonly Token[]) {
    this.tokens = tokens;
  }

  parse(): SpdxEvaluation {
    if (this.tokens.length === 0) {
      return { allowed: false, normalized: "", reason: "empty SPDX license expression" };
    }
    const res = this.parseOr();
    if (this.pos < this.tokens.length) {
      return { allowed: false, normalized: "", reason: "unexpected trailing token in SPDX expression" };
    }
    return res;
  }

  private peek(): Token | undefined {
    return this.tokens[this.pos];
  }

  private consume(): Token | undefined {
    const tok = this.tokens[this.pos];
    this.pos += 1;
    return tok;
  }

  private parseOr(): SpdxEvaluation {
    let left = this.parseAnd();
    while (this.peek()?.kind === "op" && (this.peek() as { kind: "op"; value: string }).value === "OR") {
      this.consume();
      const right = this.parseAnd();
      const allowed = left.allowed || right.allowed;
      left = {
        allowed,
        normalized: `${left.normalized} OR ${right.normalized}`,
        reason: allowed ? undefined : [left.reason, right.reason].filter(Boolean).join("; "),
      };
    }
    return left;
  }

  private parseAnd(): SpdxEvaluation {
    let left = this.parsePrimary();
    while (this.peek()?.kind === "op" && (this.peek() as { kind: "op"; value: string }).value === "AND") {
      this.consume();
      const right = this.parsePrimary();
      const allowed = left.allowed && right.allowed;
      left = {
        allowed,
        normalized: `${left.normalized} AND ${right.normalized}`,
        reason: allowed ? undefined : [left.reason, right.reason].filter(Boolean).join("; "),
      };
    }
    return left;
  }

  private parsePrimary(): SpdxEvaluation {
    const tok = this.peek();
    if (!tok) {
      return { allowed: false, normalized: "", reason: "unexpected end of SPDX expression" };
    }
    if (tok.kind === "lparen") {
      this.consume();
      const inner = this.parseOr();
      const close = this.consume();
      if (!close || close.kind !== "rparen") {
        return { allowed: false, normalized: "", reason: "unclosed parenthesis in SPDX expression" };
      }
      return { allowed: inner.allowed, normalized: `(${inner.normalized})`, reason: inner.reason };
    }
    if (tok.kind !== "id") {
      return { allowed: false, normalized: "", reason: "expected SPDX license identifier" };
    }
    this.consume();
    const id = tok.value;

    if (this.peek()?.kind === "op" && (this.peek() as { kind: "op"; value: string }).value === "WITH") {
      this.consume();
      const exc = this.consume();
      const excName = exc?.kind === "id" ? exc.value : "<invalid>";
      return {
        allowed: false,
        normalized: `${id} WITH ${excName}`,
        reason: `SPDX exception clause "${id} WITH ${excName}" is not in permissive allowlist`,
      };
    }

    const canonical = ALLOWED_CANONICAL_MAP.get(id.toLowerCase());
    if (!canonical) {
      return {
        allowed: false,
        normalized: id,
        reason: `license "${id}" is not in the permitted OSI allowlist`,
      };
    }
    return { allowed: true, normalized: canonical };
  }
}

export function extractLicenseString(raw: unknown): string {
  if (typeof raw === "string") {
    return raw.trim();
  }
  if (raw && typeof raw === "object" && !Array.isArray(raw)) {
    const rec = raw as Record<string, unknown>;
    if (typeof rec["type"] === "string") {
      return rec["type"].trim();
    }
  }
  if (Array.isArray(raw) && raw.length > 0) {
    const parts = raw
      .map((entry) => extractLicenseString(entry))
      .filter((item) => item.length > 0);
    if (parts.length > 0) {
      return parts.join(" AND ");
    }
  }
  return "";
}

/**
 * Evaluates a package.json license field against the strict OSI allowlist.
 * Unconditionally rejects SUL, LicenseRef-n8n-*, SEE-LICENSE, UNLICENSED,
 * copyleft, source-available, and unknown licenses.
 */
export function evaluateSpdxExpression(rawExpr: unknown): SpdxEvaluation {
  const expr = extractLicenseString(rawExpr);
  if (!expr) {
    return { allowed: false, normalized: "", reason: "missing or empty license field" };
  }

  if (/licenseref-n8n/i.test(expr) || /\bsul\b/i.test(expr) || /sustainable[\s-]+use/i.test(expr)) {
    return { allowed: false, normalized: expr, reason: `forbidden SUL/n8n license "${expr}"` };
  }
  if (/see[\s-]+license/i.test(expr) || /\bunlicensed\b/i.test(expr)) {
    return { allowed: false, normalized: expr, reason: `unverifiable license "${expr}"` };
  }

  const tokens = tokenizeSpdx(expr);
  if (!tokens) {
    for (const pat of FORBIDDEN_LICENSE_PATTERNS) {
      if (pat.test(expr)) {
        return { allowed: false, normalized: expr, reason: `forbidden license expression "${expr}"` };
      }
    }
    return { allowed: false, normalized: expr, reason: `invalid or unsupported SPDX expression "${expr}"` };
  }

  return new SpdxParser(tokens).parse();
}
