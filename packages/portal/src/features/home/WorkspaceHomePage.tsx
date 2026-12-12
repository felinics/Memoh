import memohLogoUrl from '#assets/memoh-logo.svg';
import { useMessages } from '#shared/i18n';

/**
 * Minimal workspace skeleton canvas matching Memoh's calm empty workspace state
 * prior to selecting a conversation or agent runtime.
 */
export function WorkspaceHomePage() {
  const m = useMessages();

  return (
    <div className="flex min-h-full w-full flex-col items-center justify-center px-6 py-16 text-center">
      <div className="flex max-w-[360px] flex-col items-center gap-3">
        <img src={memohLogoUrl} alt="" aria-hidden="true" className="size-11 opacity-85 select-none" />
        <h1 className="text-[18px] font-medium tracking-[-0.02em] text-ink">{m.home_stageTitle()}</h1>
        <p className="text-[13px] leading-relaxed text-ink-3">{m.home_agentPlaceholderDesc()}</p>
      </div>
    </div>
  );
}
