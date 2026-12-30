export const HEARTBEAT_WAIT_DEFAULT_MS: 3000;
export const HEARTBEAT_WAIT_MAX_MS: 10000;
export const DESKTOP_WAIT_MS: 8000;
export const COMPUTER_USE_CAP: "computer_use";
export const DESKTOP_BATCH_CAP: "desktop_batch";
export const DESKTOP_BATCH_WAIT_MAX_MS: 90000;
export function desktopWaitBudgetMs(type: string, body: unknown, base?: number): number;
export function hasDesktopBatch(row: unknown): boolean;
export const CATALOG_PATHS: readonly string[];
export const DESKTOP_PATHS: readonly string[];
export const DESKTOP_TYPES: readonly ["desktop_screenshot", "desktop_action", "desktop_batch"];
export function desktopCapGap(row: unknown, type: string): ReturnType<typeof unsupportedCapBody<string>> | null;
export function desktopPlan(
  path: string,
  body: unknown,
): { type: "desktop_screenshot" | "desktop_action" | "desktop_batch"; body: Record<string, unknown> };
export const DESKTOP_TIMEOUT_BODY: Readonly<{ error: "timeout"; code: "TIMEOUT"; note: string }>;
export function agentVerFromBody(body: unknown): string | undefined;
export function archFromBody(body: unknown): string | undefined;
export function normalizeCaps(raw: unknown): string[];
export function normalizePermit(raw: unknown): "off" | "ask" | "allow" | null;
export function joinCaps(caps: unknown): string;
export function hasComputerUse(row: unknown): boolean;
export function unsupportedCapBody<M extends string = "computer_use">(row: unknown, missing?: M): {
  error: "unsupported";
  code: "UNSUPPORTED_CAP";
  missing: M;
  agentVer: string;
  os: string;
};
export function computerPublic(row: unknown): {
  id: string;
  alias: string;
  name: unknown;
  os: unknown;
  online: boolean;
  lastSeen: unknown;
  agentVer: unknown;
  caps: string[];
  permit: "off" | "ask" | "allow" | null;
} | null;
export function clampHeartbeatWaitMs(value: unknown): number;
