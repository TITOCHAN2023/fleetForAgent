export const SEED_SIZE: number;
export const FINGERPRINT_SIZE: number;
export const LOGIN_WINDOW_MS: number;

export function toBase64url(bytes: Uint8Array): string;
export function fromBase64url(text: string, what?: string): Uint8Array;

export class PublicKey {
  constructor(raw: Uint8Array);
  readonly bytes: Uint8Array;
  readonly fingerprint: Uint8Array;
}

export type Certificate = {
  role: "operator" | "enrol" | "device";
  key: PublicKey;
  deviceId: string;
  issuedAt: number;
  expires: number;
};

export class Root {
  constructor(pin: Uint8Array, key: Uint8Array);
  readonly key: PublicKey;
  revocationSeq: number;
  isRevoked(fingerprint: Uint8Array): boolean;
  revoked(): string[];
  verifyOperator(cert: Uint8Array, now?: number): Certificate;
  verifyEnrol(cert: Uint8Array, now?: number): Certificate;
  verifyDevice(enrolCert: Uint8Array, deviceCert: Uint8Array, now?: number): Certificate;
  updateRevocations(raw: Uint8Array): void;
}

export function verifyLogin(
  key: PublicKey,
  root: Uint8Array,
  origin: string,
  at: number,
  signature: Uint8Array,
  now?: number,
): void;
