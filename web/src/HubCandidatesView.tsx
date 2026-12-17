import { useMemo, useState } from "react";
import { ChevronDown, Folder, Search, X } from "lucide-react";
import { agentName, type DeviceInfo } from "./api";
import { candidateTitle } from "./candidateTitle";
import {
  candidateDir,
  candidateGroupFolded,
  candidateKey,
  candidateStatus,
  candidateStatusLabel,
  groupCandidatesByDirectory,
  type Candidate,
  type CandidateGroup,
} from "./hubWorkspaceModel";

type Props = {
  candidates: Candidate[];
  devices: DeviceInfo[];
  autoListen: boolean;
  candidateFilter: "all" | "listening" | "unimported";
  setCandidateFilter: (filter: "all" | "listening" | "unimported") => void;
  candidateQuery: string;
  setCandidateQuery: (query: string) => void;
  candidateCounts: { all: number; listening: number; unimported: number };
  filteredCandidates: Candidate[];
  candidateText: string;
  device: string;
  setDevice: (deviceId: string) => void;
  toggleKey: string;
  candidateMenu: string;
  setCandidateMenu: (update: (open: string) => string) => void;
  rowErrors: Record<string, string>;
  toggle: (candidate: Candidate) => void;
  syncCandidate: (candidate: Candidate) => void;
  openCandidate: (candidate: Candidate) => void;
  deviceName: (id?: string) => string;
};

/** The Runner-local candidate page: status filters, Runner filter, search and
 * one primary action per card (extra operations live in the card menu).
 *
 * Candidates are grouped by working directory so the page reads as a set of
 * projects instead of one long list. Runner-managed directories hold private
 * copies of Hub sessions; they collect into their own section, which starts
 * folded whenever a real working directory is present. */
export default function HubCandidatesView({
  candidates,
  devices,
  autoListen,
  candidateFilter,
  setCandidateFilter,
  candidateQuery,
  setCandidateQuery,
  candidateCounts,
  filteredCandidates,
  candidateText,
  device,
  setDevice,
  toggleKey,
  candidateMenu,
  setCandidateMenu,
  rowErrors,
  toggle,
  syncCandidate,
  openCandidate,
  deviceName,
}: Props) {
  const [folded, setFolded] = useState<Record<string, boolean>>({});
  const groups = useMemo(
    () => groupCandidatesByDirectory(filteredCandidates),
    [filteredCandidates],
  );
  const searching = candidateQuery.trim() !== "";
  const hasRealGroups = groups.some((group) => !group.managed);
  const isFolded = (group: (typeof groups)[number]) =>
    candidateGroupFolded(group, folded, searching, hasRealGroups);
  const allFolded = groups.length > 0 && groups.every(isFolded);

  const renderCandidate = (c: Candidate, group: CandidateGroup) => {
    const key = candidateKey(c);
    const status = candidateStatus(c, autoListen);
    const pending = toggleKey === key;
    const title = candidateTitle(c.title, c.nativeKey);
    const offline = devices.find((d) => d.id === c.deviceId)?.online === false;
    const dirLabel =
      group.kind === "generated"
        ? candidateDir(c.cwd).slice(0, 8)
        : group.kind === "managed" || group.kind === "singletons"
          ? candidateDir(c.cwd)
          : "";
    return (
      <article
        key={key}
        className="candidate-row candidate-card"
        data-candidate-state={status}
      >
        <div className="candidate-card-head">
          <strong className="candidate-title" title={title}>
            {title}
          </strong>
          <span className={`candidate-badge ${status}`}>
            {candidateStatusLabel(status, autoListen)}
          </span>
        </div>
        <p className="candidate-meta">
          <span>{agentName(c.agent)}</span>
          <span>{deviceName(c.deviceId)}</span>
          {dirLabel && <code title={c.cwd}>{dirLabel}</code>}
          {status === "listening" && <em>已同步 {c.syncedRecords ?? 0} 条</em>}
          {!c.present && <em className="candidate-warning">本地暂未发现</em>}
          {offline && <em className="candidate-warning">Runner 离线</em>}
        </p>
        <div className="candidate-actions">
          {status === "listening" ? (
            <button className="primary" onClick={() => openCandidate(c)}>
              查看会话
            </button>
          ) : status === "stopped" ? (
            <button
              className="primary"
              disabled={pending}
              onClick={() => void toggle(c)}
            >
              {pending ? "处理中…" : "恢复监听"}
            </button>
          ) : (
            <button
              className="primary"
              disabled={pending || !c.present}
              onClick={() => void toggle(c)}
            >
              {pending ? "导入中…" : autoListen ? "导入并监听" : "导入"}
            </button>
          )}
          <button
            type="button"
            className="candidate-more-button"
            aria-label={`更多操作：${title}`}
            aria-expanded={candidateMenu === key}
            title="更多操作"
            onClick={() =>
              setCandidateMenu((open) => (open === key ? "" : key))
            }
          >
            ⋯
          </button>
        </div>
        {candidateMenu === key && (
          <div
            className="candidate-menu"
            role="group"
            aria-label={`更多操作：${title}`}
          >
            {autoListen && status === "listening" && (
              <button disabled={pending} onClick={() => void toggle(c)}>
                停止监听
              </button>
            )}
            {!autoListen && c.lineageId && (
              <button
                disabled={pending || offline || !c.present}
                onClick={() => void syncCandidate(c)}
              >
                {pending ? "同步中…" : "同步更新"}
              </button>
            )}
            {status !== "listening" && c.lineageId && (
              <button onClick={() => openCandidate(c)}>查看会话</button>
            )}
            <dl>
              <div>
                <dt>路径</dt>
                <dd>
                  <code>{c.cwd}</code>
                </dd>
              </div>
              <div>
                <dt>会话 ID</dt>
                <dd>
                  <code>{c.id}</code>
                </dd>
              </div>
              <div>
                <dt>原生键</dt>
                <dd>
                  <code>{c.nativeKey}</code>
                </dd>
              </div>
            </dl>
          </div>
        )}
        {rowErrors[key] && (
          <p className="banner error candidate-row-error" role="alert">
            {rowErrors[key]}
          </p>
        )}
      </article>
    );
  };

  return (
    <div className="hub-candidates-page">
      <h2>Runner 本地会话</h2>
      <div className="candidate-toolbar">
        <div className="candidate-filters" role="group" aria-label="候选筛选">
          <button
            type="button"
            aria-pressed={candidateFilter === "all"}
            onClick={() => setCandidateFilter("all")}
          >
            全部 <small>{candidateCounts.all}</small>
          </button>
          <button
            type="button"
            aria-pressed={candidateFilter === "listening"}
            onClick={() => setCandidateFilter("listening")}
          >
            {autoListen ? "监听中" : "已导入"}{" "}
            <small>{candidateCounts.listening}</small>
          </button>
          <button
            type="button"
            aria-pressed={candidateFilter === "unimported"}
            onClick={() => setCandidateFilter("unimported")}
          >
            未导入 <small>{candidateCounts.unimported}</small>
          </button>
        </div>
        <label className="hub-search-field candidate-search-field">
          <Search size={14} aria-hidden />
          <input
            type="search"
            aria-label="搜索本地会话"
            placeholder="搜索标题、路径或会话 ID"
            value={candidateQuery}
            onChange={(e) => setCandidateQuery(e.target.value)}
          />
          {candidateQuery && (
            <button
              type="button"
              className="hub-search-clear"
              aria-label="清空本地会话搜索"
              onClick={() => setCandidateQuery("")}
            >
              <X size={13} aria-hidden />
            </button>
          )}
        </label>
        <select
          className="candidate-device"
          aria-label="按 Runner 筛选"
          value={device}
          onChange={(e) => setDevice(e.target.value)}
        >
          <option value="">全部 Runner</option>
          {devices.map((d) => (
            <option key={d.id} value={d.id}>
              {d.name || d.id}
              {d.online ? " · 在线" : " · 离线"}
            </option>
          ))}
        </select>
        {groups.length > 1 && (
          <button
            type="button"
            className="candidate-fold-toggle"
            aria-label={allFolded ? "展开全部目录" : "折叠全部目录"}
            onClick={() =>
              setFolded(
                Object.fromEntries(
                  groups.map((group) => [group.key, !allFolded]),
                ),
              )
            }
          >
            {allFolded ? "展开目录" : "折叠目录"}
          </button>
        )}
      </div>
      <div className="hub-candidates">
        {groups.map((group) => {
          const hidden = isFolded(group);
          const single = group.items.length === 1;
          const tag =
            group.kind === "managed"
              ? "Hub/Runner 自动目录"
              : group.kind === "generated"
                ? "自动子目录"
                : group.kind === "singletons"
                  ? "单会话目录"
                  : "";
          return (
            <section
              className={`candidate-group is-${group.kind}`}
              key={group.key}
              aria-label={`目录 ${group.label}`}
            >
              <div className="candidate-group-header">
                <button
                  type="button"
                  className="candidate-group-heading"
                  aria-expanded={!hidden}
                  aria-label={`${hidden ? "展开" : "折叠"}目录 ${group.label}`}
                  title={group.fullPath ?? group.label}
                  onClick={() =>
                    setFolded((previous) => ({
                      ...previous,
                      [group.key]: !hidden,
                    }))
                  }
                >
                  <ChevronDown
                    size={13}
                    className={hidden ? "folded" : ""}
                    aria-hidden
                  />
                  <Folder size={14} aria-hidden />
                  <span className="candidate-group-name">{group.label}</span>
                  {tag && <span className="candidate-group-tag">{tag}</span>}
                  {group.listeningCount > 0 && (
                    <span
                      className="candidate-group-active"
                      title={`${group.listeningCount} 个${autoListen ? "监听中" : "已导入"}`}
                    />
                  )}
                  <span className="candidate-group-count">
                    {group.items.length}
                  </span>
                </button>
                {group.fullPath && (
                  <code className="candidate-group-path" title={group.fullPath}>
                    {group.fullPath}
                  </code>
                )}
              </div>
              {!hidden && (
                <div className={`candidate-grid${single ? " is-single" : ""}`}>
                  {group.items.map((candidate) =>
                    renderCandidate(candidate, group),
                  )}
                </div>
              )}
            </section>
          );
        })}
        {!candidates.length && <p className="panel-hint">未发现本地会话。</p>}
        {candidates.length > 0 && !filteredCandidates.length && (
          <p className="panel-hint">
            {candidateText
              ? "没有匹配的本地会话。"
              : "当前筛选下没有本地会话。"}
          </p>
        )}
      </div>
    </div>
  );
}
