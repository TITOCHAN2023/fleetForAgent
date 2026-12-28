export type DeviceTokenRow = {
  kid: string;
  userId: string;
  /** Main key this token was derived under. A different current key kills it. */
  parentKid: string;
  pub: string;
  priv: string;
  tokenHash: string;
  prefix: string;
  label: string;
  createdAt: number;
  /** 0 means it never expires. */
  expiresAt: number;
  lastUsedAt: number;
  /** Existing device ids this token may take over, each once. */
  replaceDevices: string[];
  /** Last device id refused because another token holds it. Shown to the owner. */
  refusedDevice?: string;
  revokedAt?: number;
};

export const DEVICE_TOKEN_CODE: "DEVICE_TOKEN";
export const DEVICE_TOKEN_DENIED: string;
export const DEVICE_BOUND_CODE: "DEVICE_BOUND";
export const DEVICE_BOUND: string;
export const DEVICE_TOKEN_LIMIT: number;
export const DEVICE_TOKEN_LABEL_MAX: number;
export const DEVICE_TOKEN_MAX_DAYS: number;
export const DEVICE_TOKEN_KID_PREFIX: string;
export const DEVICE_TOKEN_EXPIRY_PREFIX: string;

export function deviceTokenKey(kid: string): string;
export function deviceTokenIndexKey(userId: string): string;
export function deviceTokenExpiryKey(expiresAt: number, kid: string): string;
export function deviceTokenExpiryAt(key: string): number;
export function deviceTokenLive(
  row: DeviceTokenRow | null | undefined,
  ownerKid: string | undefined,
  now?: number,
): row is DeviceTokenRow;
export function parseDeviceTokenRequest(
  body: unknown,
  now?: number,
):
  | { ok: false; error: string }
  | { ok: true; label: string; expiresAt: number; replaceDevices: string[] };
export function publicDeviceToken(
  row: DeviceTokenRow,
  accountDevices?: Array<{
    id: string;
    kid?: string;
    alias?: string;
    name?: string;
    online?: boolean;
  }>,
): Record<string, unknown>;
