/**
 * Zero-dependency FCM HTTP v1 sender for Cloudflare Workers / workerd.
 * Uses Web Crypto RS256 to exchange a Firebase Service Account JSON for an
 * OAuth2 access token and dispatches high-priority wake-only data messages.
 */

type ServiceAccount = {
  project_id: string;
  client_email: string;
  private_key: string;
};

type CachedAccessToken = {
  cacheKey: string;
  accessToken: string;
  expiresAtMs: number;
};

let cachedToken: CachedAccessToken | null = null;

function base64UrlEncode(bytes: Uint8Array): string {
  let binary = "";
  for (let i = 0; i < bytes.length; i += 1) {
    binary += String.fromCharCode(bytes[i]!);
  }
  return btoa(binary).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/g, "");
}

function base64UrlEncodeJson(obj: unknown): string {
  return base64UrlEncode(new TextEncoder().encode(JSON.stringify(obj)));
}

function pemToDer(pem: string): Uint8Array {
  const cleaned = pem
    .replace(/-----BEGIN [^-]+-----/g, "")
    .replace(/-----END [^-]+-----/g, "")
    .replace(/\s+/g, "");
  const bin = atob(cleaned);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i += 1) {
    out[i] = bin.charCodeAt(i);
  }
  return out;
}

function parseServiceAccount(raw: string): ServiceAccount | null {
  try {
    const parsed = JSON.parse(raw) as Partial<ServiceAccount>;
    if (
      typeof parsed.project_id === "string" &&
      parsed.project_id.trim() !== "" &&
      typeof parsed.client_email === "string" &&
      parsed.client_email.trim() !== "" &&
      typeof parsed.private_key === "string" &&
      parsed.private_key.includes("PRIVATE KEY")
    ) {
      return {
        project_id: parsed.project_id.trim(),
        client_email: parsed.client_email.trim(),
        private_key: parsed.private_key,
      };
    }
  } catch {
    // ignore malformed config
  }
  return null;
}

async function getAccessToken(sa: ServiceAccount): Promise<string> {
  const now = Date.now();
  const cacheKey = `${sa.project_id}:${sa.client_email}`;
  if (cachedToken && cachedToken.cacheKey === cacheKey && cachedToken.expiresAtMs > now + 60_000) {
    return cachedToken.accessToken;
  }

  const iat = Math.floor(now / 1000);
  const header = base64UrlEncodeJson({ alg: "RS256", typ: "JWT" });
  const claim = base64UrlEncodeJson({
    iss: sa.client_email,
    scope: "https://www.googleapis.com/auth/firebase.messaging",
    aud: "https://oauth2.googleapis.com/token",
    iat,
    exp: iat + 3600,
  });
  const signingInput = `${header}.${claim}`;
  const key = await crypto.subtle.importKey(
    "pkcs8",
    pemToDer(sa.private_key),
    { name: "RSASSA-PKCS1-v1_5", hash: "SHA-256" },
    false,
    ["sign"],
  );
  const sigBuf = await crypto.subtle.sign(
    "RSASSA-PKCS1-v1_5",
    key,
    new TextEncoder().encode(signingInput),
  );
  const assertion = `${signingInput}.${base64UrlEncode(new Uint8Array(sigBuf))}`;

  const res = await fetch("https://oauth2.googleapis.com/token", {
    method: "POST",
    headers: { "content-type": "application/x-www-form-urlencoded" },
    body: `grant_type=${encodeURIComponent("urn:ietf:params:oauth:grant-type:jwt-bearer")}&assertion=${encodeURIComponent(assertion)}`,
  });
  if (!res.ok) {
    throw new Error(`FCM OAuth token exchange failed: HTTP ${res.status}`);
  }
  const data = (await res.json()) as { access_token?: string; expires_in?: number };
  if (!data.access_token) {
    throw new Error("FCM OAuth response missing access_token");
  }
  const ttlSec = Math.max(60, Math.min(3600, Number(data.expires_in ?? 3000)));
  cachedToken = {
    cacheKey,
    accessToken: data.access_token,
    expiresAtMs: now + ttlSec * 1000,
  };
  return data.access_token;
}

export async function sendFcmWake(
  serviceAccountJson: string,
  fcmToken: string,
  deviceId: string,
): Promise<{ ok: boolean; status?: number; unregistered?: boolean; error?: string }> {
  const sa = parseServiceAccount(serviceAccountJson);
  if (!sa) return { ok: false, error: "invalid FCM service account configuration" };
  try {
    const accessToken = await getAccessToken(sa);
    const endpoint = `https://fcm.googleapis.com/v1/projects/${encodeURIComponent(sa.project_id)}/messages:send`;
    const res = await fetch(endpoint, {
      method: "POST",
      headers: {
        authorization: `Bearer ${accessToken}`,
        "content-type": "application/json; charset=utf-8",
      },
      body: JSON.stringify({
        message: {
          token: fcmToken,
          android: {
            priority: "HIGH",
            ttl: "30s",
          },
          data: {
            type: "fleet_wake",
            device_id: deviceId,
            ts: String(Date.now()),
          },
        },
      }),
    });
    if (res.ok) return { ok: true, status: res.status };
    const text = await res.text().catch(() => "");
    const unregistered = res.status === 404 || text.includes("UNREGISTERED");
    return { ok: false, status: res.status, unregistered, error: text.slice(0, 300) };
  } catch (err) {
    return { ok: false, error: err instanceof Error ? err.message : String(err) };
  }
}
