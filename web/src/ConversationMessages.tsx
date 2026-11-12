import { Children, isValidElement, useState, type ReactNode } from "react";
import {
  Bot,
  CircleAlert,
  Info,
  LoaderCircle,
  SquareTerminal,
  UserRound,
} from "lucide-react";
import ReactMarkdown from "react-markdown";
import remarkGfm from "remark-gfm";
import type { Message } from "./api";
import { groupMessages, type ChatItem } from "./chatItems";
import ToolCard from "./ToolCard";

type Props = {
  messages: readonly Message[];
  /** Actual display name, e.g. Codex or Claude Code. */
  agentName: string;
  running?: boolean;
  messageTestId?: string;
};

/** All displayed times use the reader's local timezone. The full local date,
 * time and zone remain available to assistive technology and as a tooltip. */
export function ConversationTime({ value }: { value?: string }) {
  if (!value) return null;
  const date = new Date(value);
  if (!Number.isFinite(date.getTime()))
    return (
      <time className="chat-time" title={value}>
        {value}
      </time>
    );
  const full = new Intl.DateTimeFormat(undefined, {
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
    timeZoneName: "short",
  }).format(date);
  return (
    <time
      className="chat-time"
      dateTime={date.toISOString()}
      title={full}
      aria-label={full}
    >
      {new Intl.DateTimeFormat(undefined, {
        hour: "2-digit",
        minute: "2-digit",
      }).format(date)}
    </time>
  );
}

function safeLink(href?: string): string | undefined {
  if (!href) return undefined;
  // Permit only explicit web/mail links and local document anchors. Never
  // navigate to javascript:, data:, file: or protocol-relative external URLs.
  if (
    /^(https?:|mailto:)/i.test(href) ||
    href.startsWith("#") ||
    /^\/(?!\/)/.test(href) ||
    /^\.\.?\//.test(href)
  )
    return href;
  return undefined;
}

function codeText(node: ReactNode): string {
  return Children.toArray(node)
    .map((child): string => {
      if (typeof child === "string" || typeof child === "number")
        return String(child);
      return isValidElement<{ children?: ReactNode }>(child)
        ? codeText(child.props.children)
        : "";
    })
    .join("");
}

function CodeBlock({ children }: { children?: ReactNode }) {
  const [status, setStatus] = useState("");
  const code = Children.toArray(children).find((child) =>
    isValidElement(child),
  );
  const language = isValidElement<{ className?: string }>(code)
    ? code.props.className?.match(/language-([^\s]+)/)?.[1]
    : undefined;
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(codeText(children));
      setStatus("已复制");
    } catch {
      setStatus("复制失败，请手动选择代码");
    }
  };
  return (
    <div className="conversation-code-block">
      <div className="conversation-code-actions">
        <span className="conversation-code-language">{language ?? "代码"}</span>
        <span role="status">{status}</span>
        <button type="button" onClick={() => void copy()} aria-label="复制代码">
          复制代码
        </button>
      </div>
      <pre>{children}</pre>
    </div>
  );
}

function AgentMarkdown({ text }: { text: string }) {
  return (
    <div className="conversation-markdown">
      <ReactMarkdown
        remarkPlugins={[remarkGfm]}
        skipHtml
        urlTransform={(url) => safeLink(url) ?? ""}
        components={{
          pre: ({ children }) => <CodeBlock>{children}</CodeBlock>,
          a: ({ href, children }) => {
            const safe = safeLink(href);
            return safe ? (
              <a
                href={safe}
                target={/^https?:/i.test(safe) ? "_blank" : undefined}
                rel="noopener noreferrer"
              >
                {children}
              </a>
            ) : (
              <span>{children}</span>
            );
          },
          // A remote image must never cause an automatic request when reading a
          // transcript. Keep its description and destination visible as text.
          img: ({ alt }) => (
            <span className="conversation-image-placeholder">
              [图片：{alt || "未提供说明"}]
            </span>
          ),
          table: ({ children }) => (
            <div className="conversation-table">
              <table>{children}</table>
            </div>
          ),
        }}
      >
        {text}
      </ReactMarkdown>
    </div>
  );
}

function ExecutionGroup({
  item,
}: {
  item: Extract<ChatItem, { kind: "execution_group" }>;
}) {
  const names = [
    ...new Set(item.tools.map((tool) => tool.meta.toolName || "工具")),
  ]
    .slice(0, 3)
    .join(" · ");
  const previewTool = item.tools.find(
    (tool) => tool.meta.files?.[0]?.path || tool.meta.summary,
  );
  const preview = (
    previewTool?.meta.files?.[0]?.path ||
    previewTool?.meta.summary ||
    ""
  ).slice(0, 90);
  return (
    <details
      className={`conversation-execution ${item.isError ? "has-error" : ""}`}
      open={item.isError || item.pending ? true : undefined}
      data-testid="chat-execution-group"
      data-conversation-key={item.viewKey}
    >
      <summary>
        {item.isError ? (
          <CircleAlert size={15} aria-hidden />
        ) : item.pending ? (
          <LoaderCircle size={15} className="spin" aria-hidden />
        ) : (
          <SquareTerminal size={15} aria-hidden />
        )}
        <strong>
          {item.isError
            ? "执行出现错误"
            : item.pending
              ? "正在执行"
              : "执行记录"}
        </strong>
        <span>{item.tools.length} 项工具操作</span>
        <span className="conversation-execution-preview">
          {names}
          {preview ? ` — ${preview}` : ""}
        </span>
      </summary>
      <div className="conversation-execution-body">
        {item.tools.map((tool, index) => (
          <ToolCard
            key={`${tool.meta.callId ?? "tool"}-${index}`}
            meta={tool.meta}
            text={tool.text}
            pending={tool.pending}
            resultKnown={tool.resultKnown}
          />
        ))}
      </div>
    </details>
  );
}

/** Shared presentation for local native transcripts and remote projections.
 * Transport, activity authority, composer and scroll following belong to callers. */
export default function ConversationMessages({
  messages,
  agentName,
  running = false,
  messageTestId = "chat-message",
}: Props) {
  const items = groupMessages(messages, running);
  return (
    <div className="conversation-messages">
      {items.map((item, index) => {
        if (item.kind === "notice")
          return (
            <details
              className="conversation-system"
              key={item.viewKey ?? index}
              data-conversation-key={item.viewKey}
              data-testid="chat-notice"
            >
              <summary>
                <Info size={14} aria-hidden />
                <span>
                  {item.text.length <= 160 && !/^\s*</.test(item.text)
                    ? item.text
                    : "系统信息"}
                </span>
                <ConversationTime value={item.time} />
              </summary>
              <pre>{item.text}</pre>
            </details>
          );
        if (item.kind === "execution_group")
          return <ExecutionGroup key={item.viewKey ?? index} item={item} />;
        if (item.kind === "tool")
          return (
            <div
              key={item.viewKey ?? index}
              data-conversation-key={item.viewKey}
            >
              <ToolCard
                meta={item.meta}
                text={item.text}
                pending={item.pending}
                resultKnown={item.resultKnown}
              />
            </div>
          );
        const user = item.role === "user";
        const assistant = item.role === "assistant";
        const role = user ? "user" : assistant ? "assistant" : "neutral";
        const label = user
          ? "你"
          : assistant
            ? agentName
            : `其他消息（${item.role || "未知来源"}）`;
        const Icon = user ? UserRound : assistant ? Bot : Info;
        return (
          <article
            key={item.viewKey ?? index}
            className={`chat-message ${role}`}
            data-testid={messageTestId}
            data-conversation-key={item.viewKey}
            aria-label={`${label}的消息`}
          >
            <header>
              <span className="chat-role">
                <Icon size={15} aria-hidden />
                {label}
              </span>
              <ConversationTime value={item.time} />
            </header>
            {assistant ? (
              <AgentMarkdown text={item.text} />
            ) : (
              <p className="chat-text">{item.text}</p>
            )}
          </article>
        );
      })}
    </div>
  );
}
