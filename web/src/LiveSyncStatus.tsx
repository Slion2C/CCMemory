import { useCallback, useEffect, useState } from "react";
import { api } from "./api";
import { isAbortError } from "./authView";
import { useLiveRefresh } from "./liveRefresh";

type Channel = {
  pending: string;
  sourceOffset: number;
  ackOffset: number;
  lastAckObservedAt?: string;
  errorCode: string;
};
type Head = { offset: number; generation: number };
type View = {
  status: "missing" | "stale" | "current";
  receivedAt?: string;
  report?: { observedAt?: string; projection: Channel; delta: Channel };
  projectionHead?: Head;
  deltaHead?: Head;
  projectionBacklog?: number;
  deltaBacklog?: number;
};
const budgetErrorNames: Record<string, string> = {
  budget: "本窗口预算已用尽，等待下个窗口重试",
  budget_capacity: "预算容量不足：单次上传预留超过上限，需要调整配置",
  quota: "服务端限流：上传配额暂时用尽，到时间后自动重试",
};
const pendingNames: Record<string, string> = {
  none: "无待确认任务",
  unacknowledged: "等待上传确认",
  "baseline-required": "需要原生基线",
};

function validView(value: unknown): value is View {
  if (!value || typeof value !== "object") return false;
  const candidate = value as Partial<View>;
  if (!["missing", "stale", "current"].includes(candidate.status ?? "")) return false;
  if (candidate.status === "missing") return candidate.report == null;
  const channelValid = (channel: Channel | undefined) => !!channel &&
    typeof channel.pending === "string" && typeof channel.errorCode === "string" &&
    Number.isFinite(channel.sourceOffset) && channel.sourceOffset >= 0 &&
    Number.isFinite(channel.ackOffset) && channel.ackOffset >= 0;
  return !!candidate.report && channelValid(candidate.report.projection) && channelValid(candidate.report.delta);
}

// The diagnostics panel is only mounted while its disclosure is open. It also
// reuses the shared refresh loop, so a hidden tab stops polling, overlapping
// requests never stack, and a visible tab refreshes immediately after focus.
export default function LiveSyncStatus({ lineageId }: { lineageId: string }) {
  const [view, setView] = useState<View | null>(null);
  const [error, setError] = useState(false);
  useEffect(() => {
    setView(null);
    setError(false);
  }, [lineageId]);
  const load = useCallback(
    async (current: () => boolean) => {
      try {
        const next = await api<unknown>(
          `/hub/protocol/lineages/${encodeURIComponent(lineageId)}/live-status`,
        );
        if (!current()) return;
        if (!validView(next)) throw new Error("Invalid diagnostic response");
        setView(next);
        setError(false);
      } catch (cause) {
        if (!current() || isAbortError(cause)) return;
        setView(null);
        setError(true);
      }
    },
    [lineageId],
  );
  useLiveRefresh(load, "executions history", true, 30000);
  return <section className="session-checkpoint" aria-label="实时同步诊断">
    <strong>实时同步诊断</strong>
    <p>仅反映历史投影（默认停发，需 --live-projection 开启）与事件增量；这些状态不构成原生恢复证明。</p>
    <p role="status" aria-label="同步诊断状态">{error ? "诊断暂时不可用" : !view ? "正在读取诊断" : view.status === "missing" ? "尚无当前 Runner 报告" : view.status === "stale" ? "报告已过期，仅供参考" : "已收到当前 Runner 报告"}</p>
    {view?.report && (["projection", "delta"] as const).map((kind) => {
      const channel = view.report![kind];
      const accepted = kind === "projection" ? view.projectionHead : view.deltaHead;
      const backlog = kind === "projection" ? view.projectionBacklog : view.deltaBacklog;
      return <div key={kind}>
        <strong>{kind === "projection" ? "历史投影" : "事件增量"}</strong>
        <p>{pendingNames[channel.pending] ?? "状态未知"} · Runner 自报确认 {channel.ackOffset.toLocaleString()} B / 源 {channel.sourceOffset.toLocaleString()} B</p>
        <p>Hub 已接受：{accepted ? `${accepted.offset.toLocaleString()} B` : "未知"} · 待上传源字节：{backlog == null ? "未知（位置不可比较）" : `${backlog.toLocaleString()} B`}</p>
        <p>Runner 自报确认时间：{channel.lastAckObservedAt ? new Date(channel.lastAckObservedAt).toLocaleString("zh-CN") : "未知"} · 错误码：{channel.errorCode}{budgetErrorNames[channel.errorCode] ? ` · ${budgetErrorNames[channel.errorCode]}` : ""}</p>
      </div>;
    })}
    {view?.report?.observedAt && <p>Runner 自报采样时间：{new Date(view.report.observedAt).toLocaleString("zh-CN")}</p>}
    {view?.receivedAt && <p>Hub 收到报告：{new Date(view.receivedAt).toLocaleString("zh-CN")}</p>}
  </section>;
}
