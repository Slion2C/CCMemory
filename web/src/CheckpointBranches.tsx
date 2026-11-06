import { useState } from "react";
import { GitBranch, Save, Trash2 } from "lucide-react";

export type BranchRow = {
  id: string;
  source: string;
  createdAt: string;
  records: number;
  baseRecords: number;
  checkpointLabel: string;
  savedRecords?: number;
  hasCode: boolean;
  saving: boolean;
  detail?: string;
};
export type BranchAction =
  "branch_promote" | "branch_discard" | "branch_checkpoint";

export default function CheckpointBranches({
  branches,
  admin,
  busy,
  onAction,
}: {
  branches: BranchRow[];
  admin: boolean;
  busy: boolean;
  onAction: (action: BranchAction, id: string) => Promise<void>;
}) {
  const [discarding, setDiscarding] = useState("");
  if (!branches.length) return null;
  return (
    <section
      className="session-checkpoint checkpoint-branches"
      aria-label="检查点分支"
    >
      <h3>检查点分支（{branches.length}）</h3>
      <p>
        其他副本产生了不同的会话历史，已单独保留。原会话继续同步；选择创建分支会话后，分歧内容才会出现在会话列表。
      </p>
      <ul>
        {branches.map((branch) => (
          <li key={branch.id}>
            <div className="branch-summary">
              <strong>{branch.source} 的分歧</strong>
              <time dateTime={branch.createdAt}>
                {new Date(branch.createdAt).toLocaleString()}
              </time>
            </div>
            <p>
              共同历史至第 {branch.baseRecords} 条 · 本分支已同步{" "}
              {branch.records} 条记录
            </p>
            <p>
              {branch.checkpointLabel}
              {branch.savedRecords !== undefined &&
                ` · 覆盖第 ${branch.savedRecords} 条 · ${branch.hasCode ? "含工作区代码" : "仅原生会话，不含工作区代码"}`}
            </p>
            {branch.detail && <p role="status">{branch.detail}</p>}
            {admin && (
              <div className="branch-actions">
                <button
                  disabled={busy}
                  onClick={() => void onAction("branch_promote", branch.id)}
                >
                  <GitBranch size={14} />
                  创建分支会话
                </button>
                <button
                  disabled={busy || branch.saving}
                  onClick={() => void onAction("branch_checkpoint", branch.id)}
                >
                  <Save size={14} />
                  {branch.saving ? "等待 Runner 保存" : "保存最新检查点"}
                </button>
                <button
                  disabled={busy}
                  onClick={() => setDiscarding(branch.id)}
                >
                  <Trash2 size={14} />
                  丢弃
                </button>
              </div>
            )}
            {admin && discarding === branch.id && (
              <div
                className="branch-discard"
                role="group"
                aria-label="确认丢弃检查点分支"
              >
                <p>
                  丢弃此分支的云端历史与检查点，暂停该副本同步。本地代码和原生会话文件保留。
                </p>
                <button
                  disabled={busy}
                  onClick={async () => {
                    await onAction("branch_discard", branch.id);
                    setDiscarding("");
                  }}
                >
                  确认丢弃
                </button>
                <button disabled={busy} onClick={() => setDiscarding("")}>
                  取消
                </button>
              </div>
            )}
          </li>
        ))}
      </ul>
    </section>
  );
}
