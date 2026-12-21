import { InlineCopyText } from '@memoh/ui';
import { toast } from 'sonner';
import { useMessages } from '#shared/i18n';

export interface EntityIdFooterRowProps {
  /** Localized static label (e.g. "User ID" or "Team ID"); unmasked for session replay. */
  readonly label: string;
  /** Dynamic opaque entity identifier; kept masked by default. */
  readonly id: string;
}

export function EntityIdFooterRow({ label, id }: EntityIdFooterRowProps) {
  const m = useMessages();

  return (
    <div className="flex flex-wrap items-center justify-between gap-2 px-3.5 text-[12.5px] text-ink-3">
      <span data-sentry-unmask="">{label}</span>
      <InlineCopyText
        value={id}
        copyLabel={m.common_copy()}
        copiedLabel={m.common_copied()}
        onCopyResult={(ok) => {
          if (ok) toast.success(m.common_copied());
        }}
        className="max-w-[18rem] text-[12.5px] max-md:max-w-[13rem]"
      >
        {id}
      </InlineCopyText>
    </div>
  );
}
