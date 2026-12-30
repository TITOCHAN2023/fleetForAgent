/**
 * Carries sealed messages between an operator and one machine. The hub cannot
 * read them, and keeps answers in memory only until the operator collects them.
 */

/** The agent reads frames of at most 256 KB. */
export const SEALED_MAX_CHARS = 240 << 10;
const PART_MAX_CHARS = 256 << 10;
const BOXES_MAX = 256;
const HELD_MAX_CHARS = 48 << 20;
const IDLE_MS = 2 * 60_000;
const WAIT_MAX_MS = 30_000;

const reply = (data, status = 200) =>
  new Response(JSON.stringify(data), {
    status,
    headers: { "content-type": "application/json", "cache-control": "no-store" },
  });

const validId = (id) => typeof id === "string" && /^[\w-]{16,64}$/.test(id);

export class SealedRelay {
  /** id -> { operator, parts, base, error, touched, waiters }; parts[0] has number `base`. */
  boxes = new Map();
  held = 0;

  /** deliver(id, box) tells whether the machine got it. */
  async send(body, deliver) {
    const { id, box, operator } = body;
    if (!validId(id) || typeof box !== "string" || !box) return reply({ error: "id and box required" }, 400);
    if (box.length > SEALED_MAX_CHARS) return reply({ error: "the command is too long" }, 413);
    this.sweep();
    if (this.boxes.has(id)) return reply({ error: "id already used" }, 409);
    if (this.boxes.size >= BOXES_MAX) return reply({ error: "too many open requests" }, 429);
    this.boxes.set(id, { operator, parts: [], base: 0, error: "", touched: Date.now(), waiters: new Set() });
    if (!(await deliver(id, box))) {
      this.drop(id);
      return reply({ error: "offline" }, 409);
    }
    return this.collect({ ...body, from: 0 });
  }

  /** Waits for part number `from`. Asking for it says that all before it arrived. */
  async collect({ id, from, wait_ms: wait, operator }) {
    const box = this.boxes.get(id);
    if (!box || box.operator !== operator) return reply({ error: "unknown request", code: "GONE" }, 404);
    const start = Number(from);
    if (!Number.isSafeInteger(start) || start < box.base) return reply({ error: "bad part number" }, 400);
    const done = box.parts.splice(0, start - box.base);
    box.base += done.length;
    this.held -= size(done);
    box.touched = Date.now();
    const ready = () => box.error || box.base + box.parts.length > start;
    const limit = Math.min(Math.max(Number(wait) || 0, 0), WAIT_MAX_MS);
    if (!ready() && limit > 0) {
      await new Promise((resolve) => {
        const wake = () => {
          clearTimeout(timer);
          box.waiters.delete(wake);
          resolve();
        };
        const timer = setTimeout(wake, limit);
        box.waiters.add(wake);
      });
    }
    box.touched = Date.now();
    return reply({ parts: box.parts.slice(start - box.base), ...(box.error ? { error: box.error } : {}) });
  }

  /** Takes what the machine sent. Answers nobody waits for are dropped. */
  receive(id, type, body) {
    const box = this.boxes.get(id);
    if (!box || box.error) return;
    if (type === "sealed_error") {
      box.error = String(body?.error ?? "refused").slice(0, 300);
    } else {
      const part = body?.box;
      if (typeof part !== "string" || part.length > PART_MAX_CHARS) return;
      if (this.held + part.length > HELD_MAX_CHARS) {
        box.error = "the hub cannot hold this answer; ask for less";
      } else {
        box.parts.push(part);
        this.held += part.length;
      }
    }
    box.touched = Date.now();
    for (const wake of [...box.waiters]) wake();
  }

  drop(id) {
    const box = this.boxes.get(id);
    if (!box) return;
    this.held -= size(box.parts);
    this.boxes.delete(id);
    for (const wake of [...box.waiters]) wake();
  }

  sweep(now = Date.now()) {
    for (const [id, box] of this.boxes) {
      if (box.waiters.size === 0 && now - box.touched > IDLE_MS) this.drop(id);
    }
  }
}

const size = (parts) => parts.reduce((sum, part) => sum + part.length, 0);
