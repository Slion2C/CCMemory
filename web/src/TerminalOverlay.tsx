import LiveTerminal from "./LiveTerminal";

type Props = {
  launchId: string;
  /** Heading, e.g. 实时终端. */
  title: string;
  /** Optional second line, e.g. the session title or the new-session directory. */
  subtitle?: string;
  onClose: () => void;
};

/**
 * The modal shell around the browser terminal. It is shared by the session card
 * and the launch list so both entry points render the exact same live view and
 * keep the same test/accessibility surface.
 */
export default function TerminalOverlay({
  launchId,
  title,
  subtitle,
  onClose,
}: Props) {
  return (
    <div
      className="terminal-overlay"
      role="dialog"
      aria-label={title}
      data-testid="terminal-dialog"
      onClick={(event) => event.stopPropagation()}
      onKeyDown={(event) => event.stopPropagation()}
    >
      <div className="terminal-panel">
        <header className="terminal-head">
          <div>
            <h2>{title}</h2>
            {subtitle && <p>{subtitle}</p>}
          </div>
          <button
            type="button"
            onClick={onClose}
            data-testid="close-terminal"
            aria-label="关闭实时终端"
          >
            关闭终端
          </button>
        </header>
        <LiveTerminal launchId={launchId} />
      </div>
    </div>
  );
}
