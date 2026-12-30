import { useEffect, useState } from "react";
import { toast } from "sonner";
import { Button } from "@/components/ui/button";
import { useI18n } from "@/lib/i18n/use-i18n";

const APK =
  "https://github.com/TITOCHAN2023/fleetForAgent/releases/latest/download/FleetBridge-android.apk";

export function AndroidSetup() {
  const { t } = useI18n();
  const [origin, setOrigin] = useState("");
  useEffect(() => setOrigin(window.location.origin), []);

  const steps = [
    {
      title: t("android.1"),
      body: t("android.1b"),
      extra: (
        <Button asChild className="mt-3">
          <a href={APK}>{t("android.download")}</a>
        </Button>
      ),
    },
    {
      title: t("android.2"),
      body: t("android.2b"),
      extra: (
        <div className="mt-3 grid gap-2">
          <p className="text-xs text-subtle">{t("android.hub")}</p>
          <div className="flex gap-2">
            <code className="min-w-0 flex-1 truncate rounded-md border border-border bg-elevated px-3 py-2 font-mono text-sm">
              {origin || "…"}
            </code>
            <Button
              type="button"
              variant="secondary"
              disabled={!origin}
              onClick={() => {
                void navigator.clipboard
                  .writeText(origin)
                  .then(() => toast.message(t("hub.copied")));
              }}
            >
              {t("hub.copy")}
            </Button>
          </div>
          <p className="text-sm text-warn">{t("android.tokenHelp")}</p>
        </div>
      ),
    },
    {
      title: t("android.3"),
      body: t("android.3b"),
      extra: <p className="mt-2 text-sm leading-relaxed text-muted">{t("android.3c")}</p>,
    },
    { title: t("android.4"), body: t("android.4b") },
    { title: t("android.5"), body: t("android.5b") },
  ];

  return (
    <section id="android" className="scroll-mt-40 rounded-xl border border-border bg-surface p-5">
      <h2 className="text-base font-medium">{t("android.title")}</h2>
      <p className="mt-2 max-w-2xl text-sm leading-relaxed text-muted">{t("android.body")}</p>
      <ol className="mt-5 max-w-2xl list-decimal space-y-5 pl-5 text-sm">
        {steps.map((step) => (
          <li key={step.title}>
            <h3 className="font-medium">{step.title}</h3>
            <p className="mt-1 leading-relaxed text-muted">{step.body}</p>
            {step.extra}
          </li>
        ))}
      </ol>
      <p className="mt-5 max-w-2xl text-sm leading-relaxed text-muted">{t("android.stop")}</p>
      <p className="mt-2 max-w-2xl text-sm leading-relaxed text-muted">{t("android.update")}</p>
    </section>
  );
}
