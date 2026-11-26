import { agentName, type DeviceInfo } from "./api";
import { candidateTitle } from "./candidateTitle";
import {
  candidateDir,
  candidateKey,
  candidateStatus,
  candidateStatusNames,
  type Candidate,
} from "./hubWorkspaceModel";

type Props = {
  candidates: Candidate[];
  devices: DeviceInfo[];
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
  openCandidate: (candidate: Candidate) => void;
  deviceName: (id?: string) => string;
};

/** The Runner-local candidate page: status filters, Runner filter, search and
 * one primary action per row (extra operations live in the row menu). */
export default function HubCandidatesView({
  candidates,
  devices,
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
  openCandidate,
  deviceName,
}: Props) {
  return (
            <>
              <h2>Runner 本地会话</h2>
              <div className="candidate-toolbar">
                <div
                  className="candidate-filters"
                  role="group"
                  aria-label="候选筛选"
                >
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
                    监听中 <small>{candidateCounts.listening}</small>
                  </button>
                  <button
                    type="button"
                    aria-pressed={candidateFilter === "unimported"}
                    onClick={() => setCandidateFilter("unimported")}
                  >
                    未导入 <small>{candidateCounts.unimported}</small>
                  </button>
                </div>
                <input
                  className="candidate-search"
                  type="search"
                  aria-label="搜索本地会话"
                  placeholder="搜索标题、路径或会话 ID"
                  value={candidateQuery}
                  onChange={(e) => setCandidateQuery(e.target.value)}
                />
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
              </div>
              <div className="hub-candidates">
                {filteredCandidates.map((c) => {
                  const key = candidateKey(c);
                  const status = candidateStatus(c);
                  const pending = toggleKey === key;
                  const title = candidateTitle(c.title, c.nativeKey);
                  const offline =
                    devices.find((d) => d.id === c.deviceId)?.online === false;
                  return (
                    <article
                      key={key}
                      className="candidate-row"
                      data-candidate-state={status}
                    >
                      <div className="candidate-main">
                        <strong className="candidate-title" title={title}>
                          {title}
                        </strong>
                        <p className="candidate-meta">
                          <span>{agentName(c.agent)}</span>
                          <span>{deviceName(c.deviceId)}</span>
                          <code title={c.cwd}>{candidateDir(c.cwd)}</code>
                          {status === "listening" && (
                            <em>已同步 {c.syncedRecords ?? 0} 条</em>
                          )}
                          {!c.present && (
                            <em className="candidate-warning">本地暂未发现</em>
                          )}
                          {offline && (
                            <em className="candidate-warning">Runner 离线</em>
                          )}
                        </p>
                      </div>
                      <span className={`candidate-badge ${status}`}>
                        {candidateStatusNames[status]}
                      </span>
                      <div className="candidate-actions">
                        {status === "listening" ? (
                          <button
                            className="primary"
                            onClick={() => openCandidate(c)}
                          >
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
                            {pending ? "导入中…" : "导入并监听"}
                          </button>
                        )}
                        <button
                          type="button"
                          className="candidate-more-button"
                          aria-label={`更多操作：${title}`}
                          aria-expanded={candidateMenu === key}
                          title="更多操作"
                          onClick={() =>
                            setCandidateMenu((open) =>
                              open === key ? "" : key,
                            )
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
                          {status === "listening" && (
                            <button
                              disabled={pending}
                              onClick={() => void toggle(c)}
                            >
                              停止监听
                            </button>
                          )}
                          {status !== "listening" && c.lineageId && (
                            <button onClick={() => openCandidate(c)}>
                              查看会话
                            </button>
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
                        <p
                          className="banner error candidate-row-error"
                          role="alert"
                        >
                          {rowErrors[key]}
                        </p>
                      )}
                    </article>
                  );
                })}
                {!candidates.length && (
                  <p className="panel-hint">未发现本地会话。</p>
                )}
                {candidates.length > 0 && !filteredCandidates.length && (
                  <p className="panel-hint">
                    {candidateText
                      ? "没有匹配的本地会话。"
                      : "当前筛选下没有本地会话。"}
                  </p>
                )}
              </div>
            </>
  );
}
