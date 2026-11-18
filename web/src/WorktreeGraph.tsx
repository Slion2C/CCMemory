import { useMemo, useState, type FormEvent } from "react";
import { GitBranch, Plus } from "lucide-react";
import {
  SCM_PADDING,
  SCM_ROW_HEIGHT,
  addBranch,
  layoutScm,
  mergeBranch,
  scmEdgePath,
  type ScmNode,
} from "./scmGraph";

const laneLabels = ["main", "feat/runner-worktree"];

const initialGraph: ScmNode[] = [
  {
    id: "init",
    parents: [],
    lane: 0,
    sha: "b1a0c31",
    summary: "chore: 初始化工作树与调度基线",
  },
  {
    id: "lease",
    parents: ["init"],
    lane: 0,
    sha: "6e2d4a9",
    summary: "refactor: 统一锁租约与执行边界",
  },
  {
    id: "runner",
    parents: ["lease"],
    lane: 1,
    sha: "9c41f0b",
    summary: "feat: Runner 隔离工作树",
  },
  {
    id: "retry",
    parents: ["runner"],
    lane: 1,
    sha: "4b7e2c8",
    summary: "fix: worktree 并发写入重试",
    refs: [{ kind: "branch", name: "feat/runner-worktree" }],
  },
  {
    id: "merge",
    parents: ["retry", "lease"],
    lane: 0,
    sha: "c2e9b04",
    summary: "merge: Runner 隔离工作树",
  },
  {
    id: "head",
    parents: ["merge"],
    lane: 0,
    sha: "7f3a1d6",
    summary: "docs: 补充工作树状态说明",
    refs: [
      { kind: "branch", name: "main" },
      { kind: "head", name: "HEAD" },
    ],
  },
];

const laneName = (lane: number) => laneLabels[lane] ?? `lane ${lane}`;

export function ScmGraph({ onCreate }: { onCreate: () => void }) {
  const [nodes, setNodes] = useState<ScmNode[]>(initialGraph);
  const [selected, setSelected] = useState("head");
  const [branching, setBranching] = useState(false);
  const [branchName, setBranchName] = useState("");
  const [notice, setNotice] = useState("");
  const [mergedBranches, setMergedBranches] = useState<string[]>([]);
  const [mergeCount, setMergeCount] = useState(0);

  const layout = useMemo(() => layoutScm(nodes), [nodes]);
  const laneById = useMemo(
    () => new Map(layout.rows.map((row) => [row.node.id, row.node.lane])),
    [layout.rows],
  );
  const row =
    layout.rows.find((item) => item.node.id === selected) ??
    layout.visibleRows[0];
  const headId = layout.rows.find((item) =>
    item.node.refs?.some((ref) => ref.kind === "head"),
  )?.node.id;
  const mergeableBranch = row.node.refs?.find(
    (ref) => ref.kind === "branch" && ref.name !== "main",
  );
  const mergeBlockedReason = !mergeableBranch
    ? "该提交没有可合并的分支"
    : mergedBranches.includes(mergeableBranch.name)
      ? "该分支已合并"
      : row.node.id === headId
        ? "不能合并当前 HEAD"
        : "";
  const parents = row.node.parents.flatMap((id) => {
    const found = layout.rows.find((item) => item.node.id === id);
    return found ? [found] : [];
  });

  const startBranch = () => {
    setBranching(true);
    setBranchName(`feat/${row.node.sha.slice(0, 7)}`);
    setNotice("");
  };

  const submitBranch = (event: FormEvent) => {
    event.preventDefault();
    try {
      setNodes(addBranch(nodes, row.node.id, branchName));
      setNotice(`已创建分支 ${branchName.trim()}（示例操作，不执行本机 Git）`);
      setBranching(false);
    } catch (error) {
      setNotice(error instanceof Error ? error.message : String(error));
    }
  };

  const merge = () => {
    if (!mergeableBranch) return;
    const next = mergeCount + 1;
    try {
      const result = mergeBranch(nodes, row.node.id, {
        id: `merge-${next}`,
        sha: `c0de${String(next).padStart(3, "0")}`,
      });
      setNodes(result.nodes);
      setMergeCount(next);
      setMergedBranches([...mergedBranches, mergeableBranch.name]);
      setSelected(result.mergeId);
      setNotice(
        `已将 ${mergeableBranch.name} 合并到 main（示例操作，不执行本机 Git）`,
      );
      setBranching(false);
    } catch (error) {
      setNotice(error instanceof Error ? error.message : String(error));
    }
  };

  const reset = () => {
    setNodes(initialGraph);
    setSelected("head");
    setBranching(false);
    setBranchName("");
    setMergedBranches([]);
    setMergeCount(0);
    setNotice("已重置示例图");
  };

  return (
    <section className="scm" aria-label="示例提交图">
      <div className="scm-head">
        <p className="scm-sample" role="note">
          示例数据，不是本机仓库状态。底部为起点，向上为更新；点击节点可创建分支或合并。
        </p>
        <div className="scm-toolbar">
          <span className="scm-title">
            <GitBranch size={14} aria-hidden />
            示例提交图 · {layout.rows.length} 个节点
          </span>
          <button
            type="button"
            className="scm-new"
            onClick={onCreate}
            data-testid="scm-new-session"
          >
            <Plus size={13} aria-hidden />
            新建会话
          </button>
        </div>
        <div className="scm-legend" aria-label="分支图例">
          {laneLabels.map((label, lane) => (
            <span className="scm-legend-item" key={label}>
              <i className={`scm-dot lane-${lane}`} aria-hidden />
              {label}
            </span>
          ))}
        </div>
      </div>

      <div className="scm-scroll">
        <div
          className="scm-graph"
          data-testid="scm-graph"
          style={{ minWidth: layout.width, height: layout.height }}
        >
          <svg
            className="scm-svg"
            width={layout.width}
            height={layout.height}
            aria-hidden
          >
            {layout.edges.map((edge) => (
              <path
                key={`${edge.childId}-${edge.parentId}`}
                d={scmEdgePath(edge)}
                className={`scm-edge lane-${laneById.get(edge.childId) ?? 0}`}
              />
            ))}
            {layout.visibleRows.map((item) => (
              <circle
                key={item.node.id}
                cx={item.x}
                cy={item.y}
                r={5}
                className={`scm-node lane-${item.node.lane}${
                  item.node.id === selected ? " selected" : ""
                }`}
              />
            ))}
          </svg>
          <div className="scm-rows" style={{ paddingTop: SCM_PADDING }}>
            {layout.visibleRows.map((item) => (
              <button
                key={item.node.id}
                type="button"
                className={`scm-row${
                  item.node.id === selected ? " selected" : ""
                }`}
                style={{ height: SCM_ROW_HEIGHT, paddingLeft: layout.railWidth }}
                aria-pressed={item.node.id === selected}
                aria-label={`${item.node.summary}，提交 ${item.node.sha}，第 ${
                  item.row + 1
                } 个`}
                data-node-id={item.node.id}
                onClick={() => setSelected(item.node.id)}
              >
                <span className="scm-row-refs">
                  {item.node.refs?.map((ref) => (
                    <span key={ref.name} className={`scm-ref ${ref.kind}`}>
                      {ref.name}
                    </span>
                  ))}
                </span>
                <span className="scm-row-summary" title={item.node.summary}>
                  {item.node.summary}
                </span>
                <code className="scm-row-sha">{item.node.sha}</code>
              </button>
            ))}
          </div>
        </div>
      </div>

      <div className="scm-detail" aria-label="提交详情">
        <div className="scm-detail-head">
          <strong>{row.node.summary}</strong>
          <code>{row.node.sha}</code>
        </div>
        <p>
          第 {row.row + 1} / {layout.rows.length} 个提交 · 轨道{" "}
          {laneName(row.node.lane)}
        </p>
        <p>
          父提交：
          {parents.length
            ? parents.map((item) => item.node.summary).join("、")
            : "无（起点）"}
          {parents.length > 1 ? `（合并 ${parents.length} 条历史）` : ""}
        </p>
        <p>
          引用：
          {row.node.refs?.length
            ? row.node.refs.map((ref) => ref.name).join("、")
            : "无"}
        </p>
        <div className="scm-actions">
          <button type="button" onClick={startBranch}>
            从此提交创建分支
          </button>
          <button
            type="button"
            disabled={mergeBlockedReason !== ""}
            title={mergeBlockedReason || "把该分支合并回 main"}
            onClick={merge}
          >
            合并到 main
          </button>
          <button type="button" className="scm-reset" onClick={reset}>
            重置示例
          </button>
        </div>
        {branching && (
          <form className="scm-branch-form" onSubmit={submitBranch}>
            <input
              aria-label="新分支名称"
              autoFocus
              value={branchName}
              onChange={(event) => setBranchName(event.target.value)}
            />
            <button type="submit">创建</button>
            <button
              type="button"
              onClick={() => {
                setBranching(false);
                setNotice("");
              }}
            >
              取消
            </button>
          </form>
        )}
        {notice && (
          <p className="scm-notice" role="status">
            {notice}
          </p>
        )}
      </div>
    </section>
  );
}
