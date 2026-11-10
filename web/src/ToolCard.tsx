import { useState } from "react";
import {
  CircleCheck,
  Circle,
  FileDiff,
  CircleHelp,
  LoaderCircle,
  ShieldAlert,
  SquareTerminal,
} from "lucide-react";
import type { PlanStep, StructuredMeta } from "./api";

type Props = {
  meta: StructuredMeta;
  /** Decoded body of the block; empty when the projection omitted it. */
  text?: string;
  /** A tool result has not arrived yet: the call is still running. */
  pending?: boolean;
  resultKnown?: boolean;
};

function countLabel(additions?: number, deletions?: number): string {
  const parts: string[] = [];
  if (additions) parts.push(`+${additions}`);
  if (deletions) parts.push(`-${deletions}`);
  return parts.join(" ");
}

function planIcon(status: string) {
  if (status === "completed") return <CircleCheck size={14} aria-hidden />;
  if (status === "in_progress")
    return <LoaderCircle size={14} className="spin" aria-hidden />;
  return <Circle size={14} aria-hidden />;
}

function planLabel(status: string): string {
  if (status === "completed") return "已完成";
  if (status === "in_progress") return "进行中";
  return "待办";
}

/**
 * ToolCard renders one structured block: a tool invocation with its bounded
 * diff preview, an Agent task list, a structured question or a pending
 * permission request. It never offers to answer a terminal prompt; an approval
 * card points back at the terminal, because that state lives only on screen.
 */
export default function ToolCard({
  meta,
  text,
  pending = false,
  resultKnown = false,
}: Props) {
  const [open, setOpen] = useState(false);
  const expanded = open || !!meta.isError;
  const body = text ?? "";
  const expandable = body !== "" || (meta.files?.length ?? 0) > 0;
  const title = meta.toolName || "工具";

  if (meta.kind === "plan") {
    return (
      <section className="chat-card plan" data-testid="chat-plan">
        <header>
          <strong>任务清单</strong>
          <span className="chat-card-note">{meta.summary ?? ""}</span>
        </header>
        <ol className="plan-list">
          {(meta.plan ?? []).map((step: PlanStep, index: number) => (
            <li key={`${index}-${step.step}`} className={step.status}>
              {planIcon(step.status)}
              <span>{step.step}</span>
              <em>{planLabel(step.status)}</em>
            </li>
          ))}
        </ol>
      </section>
    );
  }

  if (meta.kind === "question") {
    return (
      <section className="chat-card question" data-testid="chat-question">
        <header>
          <CircleHelp size={15} aria-hidden />
          <strong>{meta.questions?.[0]?.header || "Agent 提问"}</strong>
        </header>
        {(meta.questions ?? []).map((question, index) => (
          <div key={index} className="question-item">
            <p>{question.prompt}</p>
            {question.options && question.options.length > 0 && (
              <ul className="question-options">
                {question.options.map((option) => (
                  <li key={option}>{option}</li>
                ))}
              </ul>
            )}
          </div>
        ))}
        <p className="chat-card-note">
          在终端中回答这个问题；对话视图不会代你选择。
        </p>
      </section>
    );
  }

  if (meta.kind === "approval_request") {
    return (
      <section
        className="chat-card approval"
        data-testid="chat-approval"
        role="status"
      >
        <header>
          <ShieldAlert size={15} aria-hidden />
          <strong>审批记录</strong>
        </header>
        <p className="chat-card-summary">
          {meta.summary ?? "Agent 请求执行一项需要确认的操作。"}
        </p>
        <p className="chat-card-note">
          这是已记录的审批事件；当前是否仍需确认，以终端和实时状态为准。
        </p>
      </section>
    );
  }

  return (
    <section
      className={`chat-card tool ${meta.isError ? "error" : ""}`}
      data-testid="chat-tool"
      data-call-id={meta.callId ?? ""}
    >
      <button
        type="button"
        className="chat-card-head"
        aria-expanded={expanded}
        onClick={() => expandable && setOpen((value) => !value)}
      >
        <SquareTerminal size={15} aria-hidden />
        <span className="chat-card-tool">{title}</span>
        <code className="chat-card-summary">{meta.summary ?? ""}</code>
        {pending && !meta.isError && (
          <span className="chat-card-state running">运行中</span>
        )}
        {!pending && !meta.isError && (
          <span className="chat-card-state">
            {resultKnown ? "已完成" : "结果未同步"}
          </span>
        )}
        {meta.isError && <span className="chat-card-state failed">失败</span>}
        {meta.bodyOmitted && (
          <span className="chat-card-state omitted">长输出已省略</span>
        )}
      </button>
      {expanded && (
        <div className="chat-card-body">
          {(meta.files ?? []).map((file) => (
            <div key={file.path} className="chat-diff">
              <div className="chat-diff-head">
                <FileDiff size={14} aria-hidden />
                <code>{file.path}</code>
                <span className="chat-diff-count">
                  {countLabel(file.additions, file.deletions)}
                </span>
              </div>
              {file.preview && (
                <pre className="chat-diff-body">{file.preview}</pre>
              )}
            </div>
          ))}
          {body && <pre className="chat-card-text">{body}</pre>}
          {meta.bodyOmitted && (
            <p className="chat-card-note">
              低带宽投影已省略长输出 · 在终端或规范历史中查看完整内容
            </p>
          )}
        </div>
      )}
    </section>
  );
}
