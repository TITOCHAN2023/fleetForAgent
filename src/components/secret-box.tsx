import { toast } from "sonner";
import { Button } from "@/components/ui/button";
import { useI18n } from "@/lib/i18n/use-i18n";

/** A token shown once, with its copy button. */
export function SecretBox({ value }: { value: string }) {
  const { t } = useI18n();
  return (
    <div className="flex items-start gap-2">
      <code className="max-h-40 min-w-0 flex-1 overflow-auto break-all rounded-md border border-border bg-elevated px-3 py-2 font-mono text-xs">
        {value}
      </code>
      <Button
        type="button"
        variant="secondary"
        onClick={() => {
          void navigator.clipboard.writeText(value).then(() => toast.message(t("hub.copied")));
        }}
      >
        {t("hub.copy")}
      </Button>
    </div>
  );
}
