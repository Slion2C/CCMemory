import { useEffect, useMemo, useRef, useState } from "react";
import {
  ArrowUp,
  ChevronRight,
  Folder,
  FolderGit2,
  HardDrive,
  Home,
  Search,
  X,
} from "lucide-react";
import { api } from "./api";

type DirectoryEntry = {
  name: string;
  path: string;
  isGit?: boolean;
};

type BrowseResult = {
  requestId?: string;
  path?: string;
  parent?: string;
  roots?: string[];
  entries?: DirectoryEntry[];
  error?: string;
};

/** Read-only remote directory browser for a paired Hub Runner. Admin-only;
 * lists subdirectories via the Runner control channel without reading files. */
export default function RunnerDirectoryPicker({
  deviceId,
  deviceName,
  initialPath = "",
  onSelect,
  onClose,
}: {
  deviceId: string;
  deviceName: string;
  initialPath?: string;
  onSelect: (path: string) => void;
  onClose: () => void;
}) {
  const [currentPath, setCurrentPath] = useState(initialPath);
  const [parentPath, setParentPath] = useState("");
  const [roots, setRoots] = useState<string[]>([]);
  const [entries, setEntries] = useState<DirectoryEntry[]>([]);
  const [filter, setFilter] = useState("");
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const seqRef = useRef(0);

  const load = async (targetPath: string) => {
    const seq = ++seqRef.current;
    setLoading(true);
    setError("");
    try {
      const res = await api<BrowseResult>(
        `/hub/devices/${encodeURIComponent(deviceId)}/browse`,
        "POST",
        { path: targetPath },
      );
      if (seq !== seqRef.current) return;
      setCurrentPath(res.path || targetPath);
      setParentPath(res.parent || "");
      setRoots(res.roots || []);
      setEntries(res.entries || []);
      setFilter("");
    } catch (e) {
      if (seq !== seqRef.current) return;
      const msg = e instanceof Error ? e.message : String(e);
      setError(msg);
      // If initialPath doesn't exist yet on this Runner, fall back to home.
      if (targetPath && seq === 1) {
        void load("");
      }
    } finally {
      if (seq === seqRef.current) setLoading(false);
    }
  };

  useEffect(() => {
    void load(initialPath.trim());
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [deviceId]);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.preventDefault();
        onClose();
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [onClose]);

  const filtered = useMemo(() => {
    const needle = filter.trim().toLowerCase();
    if (!needle) return entries;
    return entries.filter((item) => item.name.toLowerCase().includes(needle));
  }, [entries, filter]);

  return (
    <div
      className="dialog-backdrop runner-dir-backdrop"
      role="presentation"
      onClick={(e) => {
        if (e.target === e.currentTarget) onClose();
      }}
    >
      <div
        className="dialog runner-dir-dialog"
        role="dialog"
        aria-modal="true"
        aria-label={`选择 ${deviceName} 上的目录`}
        data-testid="runner-dir-picker"
      >
        <header className="runner-dir-head">
          <div>
            <h3>选择 {deviceName} 上的目录</h3>
            <p className="panel-hint">只读浏览远程 Runner 子目录，点击进入目录后确认选择。</p>
          </div>
          <button
            type="button"
            className="icon-button"
            aria-label="关闭目录选择器"
            onClick={onClose}
          >
            <X size={16} aria-hidden />
          </button>
        </header>

        {roots.length > 0 && (
          <div className="runner-dir-roots" aria-label="快捷入口">
            {roots.map((root, idx) => {
              const active =
                currentPath.toLowerCase() === root.toLowerCase();
              return (
                <button
                  key={root}
                  type="button"
                  className={`runner-dir-root${active ? " selected" : ""}`}
                  disabled={loading}
                  onClick={() => void load(root)}
                  title={root}
                >
                  {idx === 0 && !/^[A-Za-z]:\\?$/.test(root) && root !== "/" ? (
                    <>
                      <Home size={12} aria-hidden />
                      <span>主目录</span>
                    </>
                  ) : (
                    <>
                      <HardDrive size={12} aria-hidden />
                      <span>{root}</span>
                    </>
                  )}
                </button>
              );
            })}
          </div>
        )}

        <div className="runner-dir-toolbar">
          <button
            type="button"
            className="runner-dir-up"
            disabled={loading || !parentPath}
            aria-label="返回上一级目录"
            title={parentPath ? `返回 ${parentPath}` : "已在根目录"}
            onClick={() => parentPath && void load(parentPath)}
          >
            <ArrowUp size={14} aria-hidden />
            上一级
          </button>
          <code className="runner-dir-current" title={currentPath}>
            {currentPath || "正在读取…"}
          </code>
        </div>

        <label className="hub-search-field runner-dir-filter">
          <Search size={14} aria-hidden />
          <input
            aria-label="筛选当前目录"
            placeholder="筛选当前目录下的子文件夹…"
            value={filter}
            onChange={(e) => setFilter(e.target.value)}
          />
          {filter && (
            <button
              type="button"
              className="hub-search-clear"
              aria-label="清空筛选"
              onClick={() => setFilter("")}
            >
              <X size={13} aria-hidden />
            </button>
          )}
        </label>

        {error && (
          <p role="alert" className="banner error runner-dir-error">
            {error}
          </p>
        )}

        <div className="runner-dir-list" role="list">
          {loading ? (
            <p className="runner-dir-empty">正在读取 {deviceName} 目录…</p>
          ) : filtered.length === 0 ? (
            <p className="runner-dir-empty">
              {filter ? "没有匹配的子目录。" : "该目录下没有子目录。"}
            </p>
          ) : (
            filtered.map((entry) => (
              <div
                key={entry.path}
                className="runner-dir-item"
                role="listitem"
              >
                <button
                  type="button"
                  className="runner-dir-enter"
                  onClick={() => void load(entry.path)}
                  title={entry.path}
                >
                  {entry.isGit ? (
                    <FolderGit2
                      size={15}
                      className="runner-dir-git-icon"
                      aria-hidden
                    />
                  ) : (
                    <Folder size={15} aria-hidden />
                  )}
                  <span className="runner-dir-name">{entry.name}</span>
                  {entry.isGit && (
                    <span className="runner-dir-git-tag">Git</span>
                  )}
                  <ChevronRight
                    size={13}
                    className="runner-dir-chevron"
                    aria-hidden
                  />
                </button>
                <button
                  type="button"
                  className="runner-dir-pick-row"
                  onClick={() => onSelect(entry.path)}
                >
                  选择
                </button>
              </div>
            ))
          )}
        </div>

        <footer className="runner-dir-foot">
          <span className="runner-dir-selected-hint" title={currentPath}>
            当前：<code>{currentPath || "—"}</code>
          </span>
          <div className="runner-dir-foot-actions">
            <button type="button" onClick={onClose}>
              取消
            </button>
            <button
              type="button"
              className="primary"
              disabled={!currentPath || loading}
              onClick={() => currentPath && onSelect(currentPath)}
            >
              选择当前目录
            </button>
          </div>
        </footer>
      </div>
    </div>
  );
}
