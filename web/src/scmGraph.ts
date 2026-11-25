export type ScmRefKind = "branch" | "head" | "tag";

export type ScmRef = {
  kind: ScmRefKind;
  name: string;
};

export type ScmNode = {
  id: string;
  parents: string[];
  lane: number;
  sha: string;
  summary: string;
  refs?: ScmRef[];
};

export type ScmPoint = { x: number; y: number };

export type ScmRow = {
  node: ScmNode;
  /** 0 = oldest commit (bottom), increasing towards the newest commit (top). */
  row: number;
  /** 0 = top (newest). */
  screenRow: number;
  x: number;
  y: number;
};

export type ScmEdge = {
  childId: string;
  parentId: string;
  from: ScmPoint;
  to: ScmPoint;
  curved: boolean;
};

export type ScmLayout = {
  rows: ScmRow[];
  visibleRows: ScmRow[];
  edges: ScmEdge[];
  laneCount: number;
  width: number;
  height: number;
  rowHeight: number;
  railWidth: number;
};

export const SCM_ROW_HEIGHT = 42;
export const SCM_LANE_WIDTH = 18;
export const SCM_PADDING = 10;

/**
 * Lays out a small commit DAG the way a Git Graph does: history grows upwards,
 * so the oldest commit sits at the bottom and the newest commit (HEAD) at the
 * top. Nodes keep their declared lane; parents must be older than their child.
 */
export function layoutScm(nodes: ScmNode[]): ScmLayout {
  if (nodes.length === 0) {
    return {
      rows: [],
      visibleRows: [],
      edges: [],
      laneCount: 0,
      width: SCM_PADDING * 2,
      height: SCM_PADDING * 2,
      rowHeight: SCM_ROW_HEIGHT,
      railWidth: SCM_PADDING * 2,
    };
  }

  const byId = new Map<string, ScmNode>();
  for (const node of nodes) {
    if (byId.has(node.id)) throw new Error(`duplicate node id: ${node.id}`);
    if (!Number.isInteger(node.lane) || node.lane < 0)
      throw new Error(`invalid lane for node: ${node.id}`);
    byId.set(node.id, node);
  }
  for (const node of nodes) {
    for (const parent of node.parents) {
      if (parent === node.id)
        throw new Error(`node cannot be its own parent: ${node.id}`);
      if (!byId.has(parent))
        throw new Error(`missing parent ${parent} for node ${node.id}`);
    }
  }

  // Stable depth-first ordering: parents always precede their children.
  const ordered: ScmNode[] = [];
  const state = new Map<string, "visiting" | "done">();
  const visit = (node: ScmNode) => {
    const seen = state.get(node.id);
    if (seen === "done") return;
    if (seen === "visiting")
      throw new Error(`cycle detected at node: ${node.id}`);
    state.set(node.id, "visiting");
    for (const parentId of node.parents) visit(byId.get(parentId)!);
    state.set(node.id, "done");
    ordered.push(node);
  };
  for (const node of nodes) visit(node);

  const rowById = new Map<string, number>();
  ordered.forEach((node, index) => rowById.set(node.id, index));

  const laneCount = ordered.reduce((max, node) => Math.max(max, node.lane + 1), 0);
  const rowHeight = SCM_ROW_HEIGHT;
  const height = SCM_PADDING * 2 + ordered.length * rowHeight;
  const width = SCM_PADDING * 2 + Math.max(0, laneCount - 1) * SCM_LANE_WIDTH;

  const rows: ScmRow[] = ordered.map((node, row) => {
    const screenRow = ordered.length - 1 - row;
    return {
      node,
      row,
      screenRow,
      x: SCM_PADDING + node.lane * SCM_LANE_WIDTH,
      y: SCM_PADDING + screenRow * rowHeight + rowHeight / 2,
    };
  });
  const rowByNode = new Map(rows.map((row) => [row.node.id, row]));

  const edges: ScmEdge[] = [];
  for (const row of rows) {
    for (const parentId of row.node.parents) {
      const parent = rowByNode.get(parentId);
      if (!parent) throw new Error(`missing parent row: ${parentId}`);
      edges.push({
        childId: row.node.id,
        parentId,
        from: { x: parent.x, y: parent.y },
        to: { x: row.x, y: row.y },
        curved: parent.node.lane !== row.node.lane,
      });
    }
  }

  return {
    rows,
    visibleRows: [...rows].reverse(),
    edges,
    laneCount,
    width,
    height,
    rowHeight,
    railWidth: width + 4,
  };
}

function normalizeBranchName(name: string): string {
  const branch = name.trim();
  if (!branch) throw new Error("分支名称不能为空");
  if (/(\s|~|\^|:|\?|\*|\[|\\)/.test(branch))
    throw new Error("分支名称包含非法字符");
  if (branch === "main" || branch.toUpperCase() === "HEAD")
    throw new Error("这是保留名称，请换一个分支名");
  return branch;
}

/** Creates a branch ref on one commit without changing the graph topology. */
export function addBranch(
  nodes: ScmNode[],
  nodeId: string,
  name: string,
): ScmNode[] {
  const branch = normalizeBranchName(name);
  const target = nodes.find((node) => node.id === nodeId);
  if (!target) throw new Error("节点不存在");
  const exists = nodes.some((node) =>
    (node.refs ?? []).some(
      (ref) => ref.kind === "branch" && ref.name === branch,
    ),
  );
  if (exists) throw new Error("分支已存在");
  return nodes.map((node) =>
    node.id === nodeId
      ? { ...node, refs: [...(node.refs ?? []), { kind: "branch", name: branch }] }
      : node,
  );
}

/** Merges the branch tip at sourceId into main, appending a merge commit. */
export function mergeBranch(
  nodes: ScmNode[],
  sourceId: string,
  merge: { id: string; sha: string },
): { nodes: ScmNode[]; mergeId: string } {
  const head = nodes.find((node) =>
    (node.refs ?? []).some((ref) => ref.kind === "head"),
  );
  const source = nodes.find((node) => node.id === sourceId);
  if (!head) throw new Error("找不到 HEAD");
  if (!source) throw new Error("节点不存在");
  if (source.id === head.id) throw new Error("不能合并当前 HEAD");
  const branch = (source.refs ?? []).find(
    (ref) => ref.kind === "branch" && ref.name !== "main",
  );
  if (!branch) throw new Error("该节点没有可合并的分支");
  if (nodes.some((node) => node.id === merge.id))
    throw new Error("合并节点 ID 重复");
  const mergeNode: ScmNode = {
    id: merge.id,
    parents: [head.id, source.id],
    lane: head.lane,
    sha: merge.sha,
    summary: `merge: ${branch.name} 到 main`,
    refs: [
      { kind: "branch", name: "main" },
      { kind: "head", name: "HEAD" },
    ],
  };
  const next = nodes.map((node) =>
    node.id === head.id
      ? {
          ...node,
          refs: (node.refs ?? []).filter(
            (ref) =>
              !(ref.kind === "head") &&
              !(ref.kind === "branch" && ref.name === "main"),
          ),
        }
      : node,
  );
  return { nodes: [...next, mergeNode], mergeId: mergeNode.id };
}

export function scmEdgePath(edge: ScmEdge): string {
  if (!edge.curved) {
    return `M ${edge.from.x} ${edge.from.y} L ${edge.to.x} ${edge.to.y}`;
  }
  const bend = Math.max(SCM_ROW_HEIGHT * 0.55, (edge.from.y - edge.to.y) * 0.4);
  return [
    `M ${edge.from.x} ${edge.from.y}`,
    `C ${edge.from.x} ${edge.from.y - bend}`,
    `${edge.to.x} ${edge.to.y + bend}`,
    `${edge.to.x} ${edge.to.y}`,
  ].join(" ");
}

/** One commit as the Local graph endpoint reports it. Declared structurally so
 * this module stays free of HTTP types. */
export type GraphCommit = {
  sha: string;
  short: string;
  parents: string[];
  summary: string;
  refs: Array<{ kind: ScmRefKind; name: string }>;
};

/**
 * Places real Git commits on lanes. Commits arrive newest first; a lane is
 * claimed by a commit and handed to its first parent, while extra merge parents
 * take the lowest free lane. A parent outside the fetched window is dropped,
 * because a graph cannot draw an edge to a row that is not there.
 */
export function assignCommitLanes(commits: GraphCommit[]): ScmNode[] {
  const inWindow = new Set(commits.map((commit) => commit.sha));
  const laneBySha = new Map<string, number>();
  // pending[lane] holds the commit that lane is still waiting to draw.
  const pending: Array<string | undefined> = [];
  const allocate = (): number => {
    const free = pending.findIndex((value) => value === undefined);
    if (free >= 0) return free;
    pending.push(undefined);
    return pending.length - 1;
  };

  for (const commit of commits) {
    let lane = laneBySha.get(commit.sha);
    if (lane === undefined) {
      lane = allocate();
      laneBySha.set(commit.sha, lane);
    }
    pending[lane] = undefined;
    const parents = commit.parents.filter((parent) => inWindow.has(parent));
    parents.forEach((parent, index) => {
      if (laneBySha.has(parent)) return;
      const parentLane = index === 0 ? lane : allocate();
      laneBySha.set(parent, parentLane);
      pending[parentLane] = parent;
    });
  }

  return commits.map((commit) => ({
    id: commit.sha,
    parents: commit.parents.filter((parent) => inWindow.has(parent)),
    lane: laneBySha.get(commit.sha) ?? 0,
    sha: commit.short,
    summary: commit.summary,
    refs: commit.refs.map((ref) => ({ kind: ref.kind, name: ref.name })),
  }));
}

/** Number of distinct rail colours the stylesheet defines. */
export const SCM_LANE_COLOURS = 6;

/** Keeps an arbitrarily deep lane inside the styled palette. */
export function laneClass(lane: number): string {
  return `lane-${((lane % SCM_LANE_COLOURS) + SCM_LANE_COLOURS) % SCM_LANE_COLOURS}`;
}

/**
 * Mirrors the server's directory slug rule so the form can preview the path the
 * server will pick: only letters, digits, dot, dash and underscore survive.
 */
export function slugifyWorktree(value: string): string {
  const cleaned = value
    .trim()
    .replace(/[^A-Za-z0-9._-]+/g, "-")
    .replace(/-{2,}/g, "-")
    .replace(/^[-.]+|[-.]+$/g, "");
  return cleaned;
}

/** Suggests the worktree directory below `defaultParent`, matching the server. */
export function suggestWorktreePath(defaultParent: string, branchOrSlug: string): string {
  const slug = slugifyWorktree(branchOrSlug) || "worktree";
  const separator = defaultParent.includes("\\") ? "\\" : "/";
  return `${defaultParent.replace(/[\\/]+$/, "")}${separator}${slug}`;
}
