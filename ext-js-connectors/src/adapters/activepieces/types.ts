// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

import type { NetsecFetchFn } from "../../wire/netsec-fetch.ts";

/**
 * Clean-room TypeScript contract types compatible with standard MIT
 * @activepieces/piece-* packages (Piece, Action, Trigger, Property, PieceAuth).
 */

export const ActivepiecesPropertyType = {
  SHORT_TEXT: "SHORT_TEXT",
  LONG_TEXT: "LONG_TEXT",
  MARKDOWN: "MARKDOWN",
  NUMBER: "NUMBER",
  CHECKBOX: "CHECKBOX",
  STATIC_DROPDOWN: "STATIC_DROPDOWN",
  STATIC_MULTI_SELECT_DROPDOWN: "STATIC_MULTI_SELECT_DROPDOWN",
  DROPDOWN: "DROPDOWN",
  MULTI_SELECT_DROPDOWN: "MULTI_SELECT_DROPDOWN",
  JSON: "JSON",
  OBJECT: "OBJECT",
  ARRAY: "ARRAY",
  FILE: "FILE",
  DATE_TIME: "DATE_TIME",
  DYNAMIC: "DYNAMIC",
  SECRET_TEXT: "SECRET_TEXT",
  BASIC_AUTH: "BASIC_AUTH",
  OAUTH2: "OAUTH2",
  CUSTOM_AUTH: "CUSTOM_AUTH",
} as const;

export interface ActivepiecesDropdownOption {
  label: string;
  value: unknown;
  description?: string;
}

export interface ActivepiecesDropdownState {
  disabled?: boolean;
  placeholder?: string;
  options: ActivepiecesDropdownOption[];
}

export interface ActivepiecesStore {
  put<T = unknown>(key: string, value: T, scope?: string): Promise<T>;
  get<T = unknown>(key: string, scope?: string): Promise<T | null>;
  delete(key: string, scope?: string): Promise<void>;
  append?(key: string, value: string, scope?: string): Promise<string>;
}

export interface ActivepiecesFilesService {
  write(input: { fileName: string; data: Buffer | Uint8Array | string }): Promise<string>;
}

export interface ActivepiecesServerContext {
  readonly apiUrl: string;
  readonly publicUrl: string;
  readonly token: string;
}

export interface ActivepiecesDropdownContext {
  readonly searchValue?: string;
  readonly auth?: unknown;
  readonly store: ActivepiecesStore;
  readonly files: ActivepiecesFilesService;
  readonly server: ActivepiecesServerContext;
  readonly fetch: NetsecFetchFn;
}

export interface ActivepiecesProperty {
  readonly type: string;
  readonly displayName?: string;
  readonly description?: string;
  readonly required?: boolean;
  readonly defaultValue?: unknown;
  readonly options?:
    | {
        readonly options?: readonly ActivepiecesDropdownOption[];
        readonly disabled?: boolean;
        readonly placeholder?: string;
      }
    | ((
        propsValue: Record<string, unknown>,
        ctx: ActivepiecesDropdownContext,
      ) => Promise<ActivepiecesDropdownState> | ActivepiecesDropdownState);
  readonly properties?: Record<string, ActivepiecesProperty>;
}

export interface ActivepiecesAuth {
  readonly type: string;
  readonly displayName?: string;
  readonly description?: string;
  readonly required?: boolean;
  readonly authUrl?: string;
  readonly tokenUrl?: string;
  readonly scope?: readonly string[];
  readonly username?: { readonly displayName?: string; readonly description?: string };
  readonly password?: { readonly displayName?: string; readonly description?: string };
  readonly props?: Record<string, ActivepiecesProperty>;
}

export interface ActivepiecesActionContext {
  readonly auth: unknown;
  readonly propsValue: Record<string, unknown>;
  readonly store: ActivepiecesStore;
  readonly files: ActivepiecesFilesService;
  readonly server: ActivepiecesServerContext;
  readonly fetch: NetsecFetchFn;
}

export interface ActivepiecesAction {
  readonly name: string;
  readonly displayName?: string;
  readonly description?: string;
  readonly requireAuth?: boolean;
  readonly props?: Record<string, ActivepiecesProperty>;
  run(ctx: ActivepiecesActionContext): Promise<unknown> | unknown;
}

export interface ActivepiecesTriggerContext {
  readonly auth: unknown;
  readonly propsValue: Record<string, unknown>;
  readonly store: ActivepiecesStore;
  readonly files: ActivepiecesFilesService;
  readonly server: ActivepiecesServerContext;
  readonly webhookUrl?: string;
  readonly payload?: unknown;
  readonly fetch: NetsecFetchFn;
}

export interface ActivepiecesTrigger {
  readonly name: string;
  readonly displayName?: string;
  readonly description?: string;
  readonly type?: string; // "POLLING" | "WEBHOOK"
  readonly props?: Record<string, ActivepiecesProperty>;
  onEnable?(ctx: ActivepiecesTriggerContext): Promise<unknown> | unknown;
  onDisable?(ctx: ActivepiecesTriggerContext): Promise<unknown> | unknown;
  run(ctx: ActivepiecesTriggerContext): Promise<unknown[]> | unknown[];
  test?(ctx: ActivepiecesTriggerContext): Promise<unknown[]> | unknown[];
}

export interface ActivepiecesPiece {
  readonly name: string;
  readonly displayName?: string;
  readonly description?: string;
  readonly version?: string;
  readonly categories?: readonly string[];
  readonly auth?: ActivepiecesAuth;
  actions(): Record<string, ActivepiecesAction>;
  triggers(): Record<string, ActivepiecesTrigger>;
}

export interface NormalizedPiece {
  readonly name: string;
  readonly displayName: string;
  readonly description: string;
  readonly categories: readonly string[];
  readonly auth?: ActivepiecesAuth;
  readonly actions: ReadonlyMap<string, ActivepiecesAction>;
  readonly triggers: ReadonlyMap<string, ActivepiecesTrigger>;
}
