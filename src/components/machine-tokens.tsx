import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { toast } from "sonner";
import { SecretBox } from "@/components/secret-box";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { getMachineTokens, issueMachineToken, revokeMachineToken } from "@/lib/fleet/token-actions";
import { useI18n } from "@/lib/i18n/use-i18n";

const FIELD = "h-11 w-full rounded-md border border-border bg-surface px-3 text-sm";

/** Derive, list and revoke tokens that can only connect a machine. */
export function MachineTokens({
  hasMain,
  secret,
  onSecret,
}: {
  hasMain: boolean;
  secret: string;
  onSecret: (token: string) => void;
}) {
  const { t } = useI18n();
  const qc = useQueryClient();
  const [form, setForm] = useState({ label: "", days: 0, replace: "" });
  // null: nothing to confirm. An empty id means every token.
  const [revoking, setRevoking] = useState<string | null>(null);
  const query = useQuery({ queryKey: ["machine-tokens"], queryFn: () => getMachineTokens() });
  const { tokens = [], computers = [] } = query.data ?? {};
  const refresh = () => qc.invalidateQueries({ queryKey: ["machine-tokens"] });
  const onError = (error: Error) => toast.error(error.message);

  const issue = useMutation({
    mutationFn: () => issueMachineToken({ data: form }),
    onSuccess: (out) => {
      onSecret(out.token);
      setForm({ ...form, label: "", replace: "" });
      void refresh();
    },
    onError,
  });
  const revoke = useMutation({
    mutationFn: (id: string) => revokeMachineToken({ data: { id } }),
    onSuccess: () => {
      // The token on screen may be the one that just died.
      onSecret("");
      void refresh();
    },
    onError,
    onSettled: () => setRevoking(null),
  });

  const off = !hasMain || issue.isPending;
  const day = (value: string) => new Date(value).toLocaleDateString();

  return (
    <div className="grid gap-4">
      <div>
        <h3 className="text-sm font-medium">{t("machine.title")}</h3>
        <p className="mt-1 max-w-3xl text-sm text-muted">{t("machine.body")}</p>
      </div>
      {!hasMain && <p className="text-sm text-warn">{t("machine.needsMain")}</p>}
      <form
        className="grid gap-3"
        onSubmit={(event) => {
          event.preventDefault();
          issue.mutate();
        }}
      >
        <div className="grid gap-3 lg:grid-cols-3">
          <label className="grid gap-1 text-xs text-subtle">
            {t("machine.label")}
            <Input
              maxLength={64}
              disabled={off}
              value={form.label}
              placeholder={t("machine.labelHint")}
              onChange={(event) => setForm({ ...form, label: event.target.value })}
            />
          </label>
          <label className="grid gap-1 text-xs text-subtle">
            {t("machine.expiry")}
            <select
              className={FIELD}
              disabled={off}
              value={form.days}
              onChange={(event) => setForm({ ...form, days: Number(event.target.value) })}
            >
              <option value={0}>{t("machine.never")}</option>
              <option value={30}>{t("machine.days30")}</option>
              <option value={90}>{t("machine.days90")}</option>
            </select>
          </label>
          <label className="grid gap-1 text-xs text-subtle">
            {t("machine.replace")}
            <select
              className={FIELD}
              disabled={off}
              value={form.replace}
              onChange={(event) => setForm({ ...form, replace: event.target.value })}
            >
              <option value="">{t("machine.replaceNone")}</option>
              {computers.map((item) => (
                <option key={item.id} value={item.id}>
                  {item.label}
                </option>
              ))}
            </select>
          </label>
        </div>
        <p className="text-xs text-subtle">{t("machine.replaceHint")}</p>
        <div>
          <Button type="submit" disabled={off}>
            {t(issue.isPending ? "machine.creating" : "machine.create")}
          </Button>
        </div>
      </form>

      {secret && (
        <div className="grid gap-2">
          <p className="text-sm text-warn">{t("machine.ready")}</p>
          <SecretBox value={secret} />
        </div>
      )}

      {query.isError && <p className="text-sm text-bad">{query.error.message}</p>}
      <ul className="grid">
        {tokens.map((item) => (
          <li
            key={item.id}
            className="flex items-center justify-between gap-4 border-t border-border py-3"
          >
            <div className="min-w-0 break-words text-sm">
              <span className="font-medium">{item.label || t("machine.noLabel")}</span>{" "}
              <span className="font-mono text-xs text-subtle">{item.prefix}…</span>
              <p className="text-xs text-subtle">
                {t("machine.created")} {day(item.createdAt)}
                {" · "}
                {item.lastUsedAt
                  ? `${t("machine.used")} ${day(item.lastUsedAt)}`
                  : t("machine.unused")}
                {" · "}
                {t("machine.expires")} {item.expiresAt ? day(item.expiresAt) : t("machine.never")}
              </p>
              {item.devices.length > 0 && (
                <p className="text-sm text-muted">{item.devices.join(", ")}</p>
              )}
              {item.refused && (
                <p className="text-sm text-warn">
                  {item.refused} {t("machine.refused")}
                </p>
              )}
            </div>
            <Button
              type="button"
              size="sm"
              variant="danger"
              className="shrink-0"
              onClick={() => setRevoking(item.id)}
            >
              {t("machine.revoke")}
            </Button>
          </li>
        ))}
      </ul>
      {tokens.length > 1 && (
        <div>
          <Button type="button" size="sm" variant="danger" onClick={() => setRevoking("")}>
            {t("machine.revokeAll")}
          </Button>
        </div>
      )}

      {revoking !== null && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/45 p-5"
          role="dialog"
          aria-modal="true"
        >
          <div className="grid w-full max-w-lg gap-4 rounded-2xl border border-border bg-surface p-6 shadow-lg">
            <h3 className="text-base font-medium">
              {t(revoking ? "machine.revokeTitle" : "machine.revokeAllTitle")}
            </h3>
            <p className="text-sm text-muted">
              {t(revoking ? "machine.revokeBody" : "machine.revokeAllBody")}
            </p>
            <div className="flex justify-end gap-2">
              <Button type="button" variant="secondary" onClick={() => setRevoking(null)}>
                {t("hub.promptCancel")}
              </Button>
              <Button
                type="button"
                variant="danger"
                disabled={revoke.isPending}
                onClick={() => revoke.mutate(revoking)}
              >
                {t(revoking ? "machine.revoke" : "machine.revokeAll")}
              </Button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
