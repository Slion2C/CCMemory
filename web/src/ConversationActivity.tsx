import ActivitySpinner from "./ActivitySpinner";

/** One in-progress Agent turn: the CLI-style spinner and the current verb. */
export default function ConversationActivity({
  label,
  agentLabel = "Agent",
  testId = "conversation-activity",
}: {
  label: string;
  agentLabel?: string;
  testId?: string;
}) {
  return (
    <div
      className="hub-turn agent hub-activity"
      role="status"
      aria-live="polite"
      data-testid={testId}
    >
      <div className="hub-turn-avatar" aria-hidden>
        A
      </div>
      <div className="hub-turn-main">
        <div className="hub-turn-head">
          <strong>{agentLabel}</strong>
        </div>
        <div className="hub-turn-body">
          <p className="hub-activity-line">
            <ActivitySpinner />
            <span>{label}</span>
          </p>
        </div>
      </div>
    </div>
  );
}
