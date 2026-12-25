import test from "node:test";
import assert from "node:assert/strict";

import {
  UniverCoreMountAdapter,
  LightweightGridAdapter,
  resolveSheetMountAdapter,
  formatCellDisplay,
} from "./ui/adapter.js";
import { recalculateWorkbookClient, FORMULA_CATALOG, isLiveTableFormula } from "./ui/formula.js";

function createMockFUniver() {
  const state = {
    disposedUnits: [],
    createdSnapshots: [],
    commandListeners: [],
    selectionListeners: [],
    darkModeCalls: [],
    themeCalls: [],
    activeSheetId: "sheet_1",
    activeRange: { startRow: 0, startColumn: 0, endRow: 0, endColumn: 0 },
    snapshot: null,
  };

  const univerAPI = {
    createUniverSheet(snapshot) {
      state.createdSnapshots.push(snapshot);
      state.snapshot = JSON.parse(JSON.stringify(snapshot));
      state.activeSheetId = snapshot.sheetOrder[0] || "sheet_1";
      return {
        save() {
          return JSON.parse(JSON.stringify(state.snapshot));
        },
        getActiveSheet() {
          return {
            getSheetId: () => state.activeSheetId,
            getSelection: () => ({
              getActiveRange: () => ({
                getRange: () => ({ ...state.activeRange }),
              }),
            }),
            getRange: (r, c, rows, cols) => ({
              activate() {
                state.activeRange = { startRow: r, startColumn: c, endRow: r + rows - 1, endColumn: c + cols - 1 };
              },
            }),
          };
        },
        setActiveSheet(sheetId) {
          state.activeSheetId = typeof sheetId === "string" ? sheetId : sheetId.getSheetId();
        },
        onSelectionChange(fn) {
          state.selectionListeners.push(fn);
          return { dispose() { state.selectionListeners = state.selectionListeners.filter((x) => x !== fn); } };
        },
      };
    },
    disposeUnit(id) {
      state.disposedUnits.push(id);
    },
    onCommandExecuted(fn) {
      state.commandListeners.push(fn);
      return { dispose() { state.commandListeners = state.commandListeners.filter((x) => x !== fn); } };
    },
    toggleDarkMode(flag) {
      state.darkModeCalls.push(flag);
    },
    setTheme(payload) {
      state.themeCalls.push(payload);
    },
  };

  return { univerAPI, state };
}

test("UniverCoreMountAdapter bridges createUniverSheet, onCommandExecuted, getSnapshot, selection & theme", () => {
  const { univerAPI, state } = createMockFUniver();
  const events = { commands: [], snapshots: [], selections: [] };
  const styleProps = new Map();
  const attrs = new Map();
  const fakeContainer = {
    setAttribute: (k, v) => attrs.set(k, v),
    style: { setProperty: (k, v) => styleProps.set(k, v) },
    replaceChildren: () => {},
  };

  const sampleWB = {
    id: "wb_test",
    name: "Test Model",
    sheetOrder: ["sheet_1", "sheet_2"],
    styles: { s_cny: { n: { pattern: "¥#,##0.00" } } },
    sheets: {
      sheet_1: { id: "sheet_1", name: "Main", cellData: { "0": { "0": { v: 100, t: 2, s: "s_cny" } } } },
      sheet_2: { id: "sheet_2", name: "Params", cellData: {} },
    },
    meta: { spaceSlug: "finance", relPath: "models/test.fdbsheet.json" },
  };

  const adapter = new UniverCoreMountAdapter({ univerAPI });
  adapter.mount(fakeContainer, sampleWB, {
    onCommandExecuted: (delta) => events.commands.push(delta),
    onWorkbookChange: (snap) => events.snapshots.push(snap),
    onSelectionChange: (sel) => events.selections.push(sel),
  });

  assert.equal(adapter.kind, "univer-core");
  assert.equal(state.createdSnapshots.length, 1);
  assert.equal(adapter.getSelection().activeRef, "A1");

  // Simulate incremental Univer mutation command
  state.snapshot.sheets.sheet_1.cellData["0"]["1"] = { v: 250, t: 2 };
  state.commandListeners.forEach((fn) => fn({
    id: "sheet.mutation.set-range-values",
    params: { subUnitId: "sheet_1" },
  }));
  assert.equal(events.commands.length, 1);
  assert.equal(events.commands[0].commandId, "sheet.mutation.set-range-values");
  assert.equal(events.snapshots.length, 1);
  assert.equal(events.snapshots[0].sheets.sheet_1.cellData["0"]["1"].v, 250);
  assert.equal(events.snapshots[0].meta.spaceSlug, "finance");

  // Simulate selection sync from Univer
  state.activeRange = { startRow: 1, startColumn: 0, endRow: 4, endColumn: 3 };
  state.selectionListeners.forEach((fn) => fn([{ range: state.activeRange }]));
  assert.equal(adapter.getSelection().rangeRef, "A2:D5");
  assert.equal(events.selections[events.selections.length - 1].rangeRef, "A2:D5");

  // Simulate Tone UI dark theme bridge
  adapter.setTheme("dark", { "--tone-primary": "rgb(244, 244, 245)", "--tone-bg": "rgb(18, 18, 20)" });
  assert.equal(attrs.get("data-theme"), "dark");
  assert.equal(styleProps.get("--tone-primary"), "rgb(244, 244, 245)");
  assert.equal(state.darkModeCalls[state.darkModeCalls.length - 1], true);
  assert.equal(state.themeCalls[state.themeCalls.length - 1].mode, "dark");

  // Snapshot export preserves standard IWorkbookData contract
  const exported = adapter.getSnapshot();
  assert.equal(exported.id, "wb_test");
  assert.deepEqual(exported.sheetOrder, ["sheet_1", "sheet_2"]);

  // Clean unmount disposes listeners
  adapter.unmount();
  assert.equal(state.commandListeners.length, 0);
  assert.equal(state.selectionListeners.length, 0);
});

test("resolveSheetMountAdapter auto-wraps __FDBASE_UNIVER_API__ and falls back to LightweightGridAdapter", () => {
  const { univerAPI } = createMockFUniver();
  const resolvedUniver = resolveSheetMountAdapter({ __FDBASE_UNIVER_API__: univerAPI });
  assert.ok(resolvedUniver instanceof UniverCoreMountAdapter);

  const fallback = resolveSheetMountAdapter({});
  assert.ok(fallback instanceof LightweightGridAdapter);
  assert.equal(fallback.kind, "lite-grid");
});

test("formatCellDisplay handles currency, percent, thousands, decimal and date formats", () => {
  const wb = {
    styles: {
      cny: { n: { pattern: "¥#,##0.00" } },
      usd: { n: { pattern: "$#,##0.00" } },
      pct: { n: { pattern: "0.0%" } },
      k: { n: { pattern: "#,##0" } },
      dec: { n: { pattern: "0.00" } },
      dt: { n: { pattern: "yyyy-mm-dd" } },
    },
  };
  assert.equal(formatCellDisplay(wb, { v: 12345.6, s: "cny" }), "¥12,345.60");
  assert.equal(formatCellDisplay(wb, { v: 99.5, s: "usd" }), "$99.50");
  assert.equal(formatCellDisplay(wb, { v: 0.726, s: "pct" }), "72.6%");
  assert.equal(formatCellDisplay(wb, { v: 1234567, s: "k" }), "1,234,567");
  assert.equal(formatCellDisplay(wb, { v: 3.1, s: "dec" }), "3.10");
  assert.equal(formatCellDisplay(wb, { v: 46000, s: "dt" }), "2025-12-09");
});

test("formula engine evaluates =FDB_TABLE(), =SUM(), and exposes FORMULA_CATALOG", () => {
  assert.ok(FORMULA_CATALOG.some((fn) => fn.name === "FDB_TABLE" && Array.isArray(fn.params) && fn.params.length === 4));
  assert.equal(isLiveTableFormula('=FDB_TABLE("orders","SUM","amount","status=paid")'), true);

  const wb = {
    sheetOrder: ["s1"],
    sheets: {
      s1: {
        id: "s1",
        name: "S1",
        cellData: {
          "0": {
            "0": { v: 10, t: 2 },
            "1": { v: 20, t: 2 },
            "2": { f: "=SUM(A1:B1)" },
            "3": { f: '=FDB_TABLE("orders","SUM","amount","status=paid")' },
          },
        },
      },
    },
  };
  recalculateWorkbookClient(wb);
  assert.equal(wb.sheets.s1.cellData["0"]["2"].v, 30);
  assert.equal(wb.sheets.s1.cellData["0"]["3"].v, 528000);
});
