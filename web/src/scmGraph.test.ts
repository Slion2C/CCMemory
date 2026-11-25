import test from "node:test";
import assert from "node:assert/strict";
import {
  SCM_LANE_WIDTH,
  SCM_PADDING,
  SCM_ROW_HEIGHT,
  addBranch,
  assignCommitLanes,
  laneClass,
  layoutScm,
  mergeBranch,
  scmEdgePath,
  slugifyWorktree,
  suggestWorktreePath,
  type ScmNode,
} from "./scmGraph.ts";

const history: ScmNode[] = [
  {
    id: "init",
    parents: [],
    lane: 0,
    sha: "b1a0c31",
    summary: "chore: 初始化",
  },
  {
    id: "lease",
    parents: ["init"],
    lane: 0,
    sha: "6e2d4a9",
    summary: "refactor: 租约",
  },
  {
    id: "runner",
    parents: ["lease"],
    lane: 1,
    sha: "9c41f0b",
    summary: "feat: 工作树",
  },
  {
    id: "retry",
    parents: ["runner"],
    lane: 1,
    sha: "4b7e2c8",
    summary: "fix: 重试",
    refs: [{ kind: "branch", name: "feat/runner-worktree" }],
  },
  {
    id: "merge",
    parents: ["retry", "lease"],
    lane: 0,
    sha: "c2e9b04",
    summary: "merge: 工作树",
  },
  {
    id: "head",
    parents: ["merge"],
    lane: 0,
    sha: "7f3a1d6",
    summary: "docs: 说明",
    refs: [
      { kind: "branch", name: "main" },
      { kind: "head", name: "HEAD" },
    ],
  },
];

test("lays history out bottom-up with the newest commit on top", () => {
  const layout = layoutScm(history);
  assert.equal(layout.rows.length, 6);
  assert.equal(layout.visibleRows[0].node.id, "head");
  assert.equal(layout.visibleRows.at(-1)?.node.id, "init");
  assert.ok(layout.visibleRows[0].y < layout.visibleRows.at(-1)!.y);
  assert.equal(layout.visibleRows[0].screenRow, 0);
  assert.equal(layout.visibleRows.at(-1)?.screenRow, 5);
});

test("orders parents before children even when input is shuffled", () => {
  const shuffled = [
    history[5],
    history[2],
    history[0],
    history[4],
    history[1],
    history[3],
  ];
  const layout = layoutScm(shuffled);
  const rowIndex = new Map(layout.rows.map((row) => [row.node.id, row.row]));
  for (const node of shuffled) {
    for (const parent of node.parents) {
      assert.ok(
        rowIndex.get(parent)! < rowIndex.get(node.id)!,
        `${parent} must be older than ${node.id}`,
      );
    }
  }
});

test("computes lane geometry and curved edges only across lanes", () => {
  const layout = layoutScm(history);
  assert.equal(layout.laneCount, 2);
  assert.equal(layout.width, SCM_PADDING * 2 + SCM_LANE_WIDTH);
  assert.equal(layout.height, SCM_PADDING * 2 + 6 * SCM_ROW_HEIGHT);
  assert.equal(layout.railWidth, layout.width + 4);

  const runner = layout.rows.find((row) => row.node.id === "runner")!;
  assert.equal(runner.x, SCM_PADDING + SCM_LANE_WIDTH);
  const merge = layout.rows.find((row) => row.node.id === "merge")!;
  assert.equal(merge.x, SCM_PADDING);

  const edges = layout.edges.filter((edge) => edge.childId === "merge");
  assert.equal(edges.length, 2);
  assert.ok(edges.some((edge) => edge.curved));
  assert.ok(edges.some((edge) => !edge.curved));
  assert.equal(layout.edges.length, 6);

  const curved = edges.find((edge) => edge.curved)!;
  assert.match(scmEdgePath(curved), /^M .* C .*$/);
  assert.match(scmEdgePath(edges.find((edge) => !edge.curved)!), /^M .* L .*$/);
});

test("keeps a single node at the bottom with no edges", () => {
  const layout = layoutScm([history[0]]);
  assert.equal(layout.rows.length, 1);
  assert.equal(layout.edges.length, 0);
  assert.equal(layout.visibleRows[0].node.id, "init");
  assert.equal(layout.height, SCM_PADDING * 2 + SCM_ROW_HEIGHT);
});

test("adds a branch ref to one commit without changing topology", () => {
  const next = addBranch(history, "lease", "feat/from-lease");
  const lease = next.find((node) => node.id === "lease")!;
  assert.deepEqual(
    lease.refs?.find((ref) => ref.name === "feat/from-lease"),
    { kind: "branch", name: "feat/from-lease" },
  );
  assert.equal(layoutScm(next).rows.length, history.length);
  assert.equal(next[0], history[0]);
});

test("rejects invalid or duplicate branch names", () => {
  assert.throws(() => addBranch(history, "lease", "   "), /不能为空/);
  assert.throws(() => addBranch(history, "lease", "bad name"), /非法字符/);
  assert.throws(() => addBranch(history, "lease", "main"), /保留名称/);
  assert.throws(
    () => addBranch(history, "lease", "feat/runner-worktree"),
    /已存在/,
  );
  assert.throws(() => addBranch(history, "missing", "feat/x"), /节点不存在/);
});

test("merges a branch tip into main with a two-parent merge commit", () => {
  const result = mergeBranch(history, "retry", {
    id: "merge-1",
    sha: "c0de001",
  });
  const merge = result.nodes.find((node) => node.id === "merge-1")!;
  assert.deepEqual(merge.parents, ["head", "retry"]);
  assert.deepEqual(merge.refs, [
    { kind: "branch", name: "main" },
    { kind: "head", name: "HEAD" },
  ]);
  assert.equal(merge.lane, 0);
  const head = result.nodes.find((node) => node.id === "head")!;
  assert.equal(
    head.refs?.some((ref) => ref.name === "main" || ref.name === "HEAD"),
    false,
  );
  const layout = layoutScm(result.nodes);
  assert.equal(layout.rows.length, history.length + 1);
  assert.equal(layout.visibleRows[0].node.id, "merge-1");
  assert.equal(
    layout.edges.filter((edge) => edge.childId === "merge-1").length,
    2,
  );
  assert.throws(
    () =>
      mergeBranch(result.nodes, "merge-1", { id: "merge-2", sha: "c0de002" }),
    /当前 HEAD/,
  );
});

test("refuses to merge HEAD or a node without a branch ref", () => {
  assert.throws(
    () => mergeBranch(history, "head", { id: "merge-1", sha: "c0de001" }),
    /当前 HEAD/,
  );
  assert.throws(
    () => mergeBranch(history, "lease", { id: "merge-1", sha: "c0de001" }),
    /没有可合并的分支/,
  );
  assert.throws(
    () => mergeBranch(history, "retry", { id: "head", sha: "c0de001" }),
    /ID 重复/,
  );
});

test("rejects malformed graphs", () => {
  assert.throws(
    () => layoutScm([history[0], { ...history[1], parents: ["missing"] }]),
    /missing parent/,
  );
  assert.throws(
    () => layoutScm([history[0], { ...history[0] }]),
    /duplicate node id/,
  );
  assert.throws(
    () => layoutScm([{ ...history[0], parents: ["init"] }]),
    /own parent/,
  );
  assert.throws(
    () =>
      layoutScm([
        { ...history[0], parents: ["b"] },
        { ...history[1], id: "b", parents: ["init"] },
      ]),
    /cycle/,
  );
});

// --- Real Git graphs: assignCommitLanes places commits from a repository read.

const realGraph = [
  { sha: "m1", short: "m1", parents: ["t1", "h1"], summary: "merge: topic", refs: [{ kind: "head" as const, name: "HEAD" }, { kind: "branch" as const, name: "main" }] },
  { sha: "t1", short: "t1", parents: ["b1"], summary: "feat: topic", refs: [{ kind: "branch" as const, name: "feat/topic" }] },
  { sha: "h1", short: "h1", parents: ["b1"], summary: "feat: main work", refs: [] },
  { sha: "b1", short: "b1", parents: [], summary: "chore: base", refs: [{ kind: "tag" as const, name: "v1" }] },
];

test("assignCommitLanes hands the first parent its lane and forks a merge", () => {
  const nodes = assignCommitLanes(realGraph);
  const laneOf = new Map(nodes.map((node) => [node.id, node.lane]));
  assert.equal(laneOf.get("m1"), 0);
  assert.equal(laneOf.get("t1"), 0);
  assert.equal(laneOf.get("h1"), 1);
  assert.equal(laneOf.get("b1"), 0);
  assert.deepEqual(nodes[0].parents, ["t1", "h1"]);
  assert.deepEqual(nodes[0].refs, [
    { kind: "head", name: "HEAD" },
    { kind: "branch", name: "main" },
  ]);
  // A tag is carried through so the row can show it.
  assert.deepEqual(nodes[3].refs, [{ kind: "tag", name: "v1" }]);

  // The result is directly drawable: layoutScm must not see a missing parent.
  const layout = layoutScm(nodes);
  assert.equal(layout.rows.length, 4);
  assert.equal(layout.visibleRows[0].node.id, "m1");
  assert.equal(layout.visibleRows.at(-1)?.node.id, "b1");
  assert.deepEqual(
    layout.edges.filter((edge) => edge.childId === "m1").map((edge) => edge.parentId).sort(),
    ["h1", "t1"],
  );
});

test("assignCommitLanes drops parents outside the fetched window", () => {
  const truncated = [
    { sha: "c3", short: "c3", parents: ["c2"], summary: "third", refs: [] },
    { sha: "c2", short: "c2", parents: ["c1-missing"], summary: "second", refs: [] },
  ];
  const nodes = assignCommitLanes(truncated);
  assert.deepEqual(nodes[1].parents, []);
  assert.deepEqual(nodes[0].parents, ["c2"]);
  const layout = layoutScm(nodes);
  assert.equal(layout.rows.length, 2);
  assert.equal(layout.edges.length, 1);
});

test("assignCommitLanes keeps a single commit at lane zero", () => {
  const nodes = assignCommitLanes([
    { sha: "only", short: "only", parents: [], summary: "only", refs: [{ kind: "head", name: "HEAD" }] },
  ]);
  assert.equal(nodes.length, 1);
  assert.equal(nodes[0].lane, 0);
  assert.deepEqual(layoutScm(nodes).edges, []);
});

test("laneClass folds a deep lane onto the styled palette", () => {
  assert.equal(laneClass(0), "lane-0");
  assert.equal(laneClass(3), "lane-3");
  assert.equal(laneClass(6), "lane-0");
  assert.equal(laneClass(7), "lane-1");
});

test("slugifyWorktree mirrors the server directory rule", () => {
  assert.equal(slugifyWorktree("feat/runner-worktree"), "feat-runner-worktree");
  assert.equal(slugifyWorktree("  spaced  "), "spaced");
  assert.equal(slugifyWorktree("a//b"), "a-b");
  assert.equal(slugifyWorktree("..dots.."), "dots");
  assert.equal(slugifyWorktree(""), "");
  assert.equal(slugifyWorktree("wt\\bad*name"), "wt-bad-name");
});

test("suggestWorktreePath joins the default parent with the branch slug", () => {
  assert.equal(
    suggestWorktreePath("D:\\work\\demo-worktrees", "feat/x"),
    "D:\\work\\demo-worktrees\\feat-x",
  );
  assert.equal(suggestWorktreePath("/work/demo-worktrees/", "feat/x"), "/work/demo-worktrees/feat-x");
  assert.equal(suggestWorktreePath("/work/demo-worktrees", ""), "/work/demo-worktrees/worktree");
});

