import { useCallback, useEffect, useRef, useState } from "react";
import {
  liveItems,
  liveSearch,
  type LiveItem,
  type LiveMessage,
  type LivePage,
} from "./api";
import FoldableText from "./FoldableText";
import { useLiveRefresh } from "./liveRefresh";

// One page per explicit user action. Never auto-walk the whole projection: the
// first screen shows the earliest records and the footer keeps the pager.
const PAGE = 128;
const SEARCH_LIMIT = 32;

function liveText(message: LiveMessage): string {
  if (message.text) return message.text;
  if (message.meta?.summary) return message.meta.summary;
  return message.meta?.kind ? "（结构化卡片，请在对话视图中查看）" : "";
}

const roleNames: Record<string, string> = {
  user: "你",
  assistant: "助手",
  tool: "工具",
};

function failure(cause: unknown): string {
  return cause instanceof Error ? cause.message : String(cause);
}

function stamp(value?: string): string {
  if (!value) return "";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value;
  return date.toLocaleString("zh-CN", {
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
  });
}

function short(value: string): string {
  return value.length > 12 ? value.slice(0, 12) : value;
}

function itemText(item: LiveItem): string {
  return (item.projection?.messages ?? []).map(liveText).join("\n");
}

function shouldFoldBatch(item: LiveItem): boolean {
  const messages = item.projection?.messages ?? [];
  return messages.length > 4 || itemText(item).length > 1200;
}

function emptyRecord(item: LiveItem): boolean {
  return !item.projection?.omitted && !item.projection?.messages?.length;
}

function emptyRecordText(item: LiveItem): string {
  if (!item.projection) {
    return "该记录是事件增量/非投影记录，仅包含位置与摘要，没有正文。";
  }
  return `该投影记录没有消息正文（会话元数据、上下文切换或工具结构等非消息事件）。位置 ${item.projection.offset}–${item.projection.endOffset} B。`;
}

function LiveMessageView({ message }: { message: LiveMessage }) {
  return (
    <div className={`live-text ${message.role}`}>
      <div className="live-text-meta">
        <span className="live-role">
          {roleNames[message.role] ?? message.role}
        </span>
        {message.timestamp && (
          <time dateTime={message.timestamp}>{stamp(message.timestamp)}</time>
        )}
      </div>
      <FoldableText
        text={liveText(message)}
        previewLines={6}
        className="live-fold-text"
      />
    </div>
  );
}

/**
 * Read-only history projection of one lineage. Projection items are the Runner's
 * redacted message text; they are history-only evidence and never advance the
 * canonical history head or prove recoverability. Delta items carry only byte
 * positions, so this view never fetches delta bodies.
 */
export default function HubLiveView({ lineageId }: { lineageId: string }) {
  const [items, setItems] = useState<LiveItem[]>([]);
  const [hasMore, setHasMore] = useState(false);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [query, setQuery] = useState("");
  const [searchedQuery, setSearchedQuery] = useState("");
  const [hits, setHits] = useState<LiveItem[]>([]);
  const [searchBusy, setSearchBusy] = useState(false);
  const [searchError, setSearchError] = useState("");
  const [showEmpty, setShowEmpty] = useState(false);
  // Search has no relationship to the sequential list's cursor or busy state.
  // Its request serial also fences a cleared/replaced query in the same lineage.
  const searchRequest = useRef(0);
  const resetSearch = useCallback(() => {
    searchRequest.current++;
    setQuery("");
    setSearchedQuery("");
    setHits([]);
    setSearchBusy(false);
    setSearchError("");
  }, []);

  // token invalidates every in-flight response after a lineage switch or unmount.
  const token = useRef(0);
  const seen = useRef<Set<number>>(new Set());
  const cursor = useRef(0);
  const hasMoreRef = useRef(false);
  const busyRef = useRef(false);

  // Append only records this view has not shown yet. A replay or an overlapping
  // page must not duplicate a seq. The cursor never regresses: an empty page
  // keeps the position it was requested from.
  const apply = useCallback((page: LivePage) => {
    const fresh = page.items.filter((item) => !seen.current.has(item.seq));
    for (const item of fresh) seen.current.add(item.seq);
    setItems((current) => current.concat(fresh));
    cursor.current = Math.max(cursor.current, page.next);
    hasMoreRef.current = page.hasMore;
    setHasMore(page.hasMore);
  }, []);

  const fetchPage = useCallback(
    async (after: number, id: number): Promise<LivePage | null> => {
      try {
        const page = await liveItems(lineageId, "projection", after, PAGE);
        return token.current === id ? page : null;
      } catch (cause) {
        if (token.current === id)
          setError(`无法读取历史投影：${failure(cause)}`);
        return null;
      }
    },
    [lineageId],
  );

  useEffect(() => {
    const id = ++token.current;
    seen.current = new Set();
    cursor.current = 0;
    hasMoreRef.current = false;
    busyRef.current = false;
    setItems([]);
    setHasMore(false);
    setBusy(false);
    setError("");
    setLoading(true);
    resetSearch();
    void (async () => {
      const page = await fetchPage(0, id);
      if (token.current !== id) return;
      setLoading(false);
      if (page) apply(page);
    })();
    return () => {
      token.current++;
      searchRequest.current++;
    };
  }, [fetchPage, apply, resetSearch]);

  const loadMore = useCallback(async () => {
    if (busyRef.current || !hasMoreRef.current) return;
    busyRef.current = true;
    setBusy(true);
    setError("");
    const id = token.current;
    const page = await fetchPage(cursor.current, id);
    if (token.current !== id) return;
    if (page) apply(page);
    busyRef.current = false;
    setBusy(false);
  }, [fetchPage, apply]);

  // Continuous refresh only runs after the reader reached the tail. While pages
  // remain, appending the latest items would jump over unread records.
  const refresh = useCallback(async () => {
    if (busyRef.current || hasMoreRef.current) return;
    busyRef.current = true;
    setBusy(true);
    setError("");
    const id = token.current;
    const page = await fetchPage(cursor.current, id);
    if (token.current !== id) return;
    if (page) apply(page);
    busyRef.current = false;
    setBusy(false);
  }, [fetchPage, apply]);

  const search = async () => {
    const nextQuery = query.trim();
    if (!nextQuery) {
      resetSearch();
      return;
    }
    const request = ++searchRequest.current;
    const identity = token.current;
    setSearchedQuery(nextQuery);
    setHits([]);
    setSearchError("");
    const forbidden = Array.from(nextQuery).some((char) =>
      [0, 10, 13].includes(char.charCodeAt(0)),
    );
    if (new TextEncoder().encode(nextQuery).length > 256 || forbidden) {
      setSearchBusy(false);
      setSearchError(
        "搜索内容最多 256 个 UTF-8 字节，且不能包含换行或空字符。",
      );
      return;
    }
    setSearchBusy(true);
    const current = () =>
      token.current === identity && searchRequest.current === request;
    try {
      const result = await liveSearch(lineageId, nextQuery, SEARCH_LIMIT);
      if (!current()) return;
      if (
        result.authority !== "history-only" ||
        result.query !== nextQuery ||
        result.hits.some((hit) => hit.kind !== "projection")
      ) {
        throw new Error("搜索响应不是当前查询的只读历史投影。");
      }
      setHits(result.hits.slice(0, SEARCH_LIMIT));
    } catch (cause) {
      if (current()) setSearchError(`无法搜索历史投影：${failure(cause)}`);
    } finally {
      if (current()) setSearchBusy(false);
    }
  };

  useLiveRefresh(
    refresh,
    "history",
    !loading && !hasMore && !searchedQuery,
    15000,
  );

  const generations = Array.from(
    new Set(items.map((item) => item.generation)),
  ).sort((a, b) => a - b);
  const copies = Array.from(new Set(items.map((item) => item.copyId)));
  const emptyCount = items.filter(emptyRecord).length;
  const visibleCount = items.length - emptyCount;

  return (
    <section className="hub-live" aria-label="实时投影">
      <div className="hub-live-head">
        <strong>实时投影</strong>
        <span className="live-badge live-history-only">仅实时投影</span>
        {!searchedQuery && (
          <button
            className="live-refresh"
            disabled={busy || loading || hasMore}
            title={
              hasMore
                ? "请先顺序加载完后续记录，避免跳过中间内容"
                : "只追加最新位置之后的新记录"
            }
            onClick={() => void refresh()}
          >
            刷新
          </button>
        )}
      </div>
      <p className="live-notice">
        这是 Runner
        实时上传的脱敏投影正文，只用于查看与搜索；不推进规范历史，不构成原生恢复证明。
        投影只包含消息正文；会话元数据、上下文切换、工具结构等记录没有正文，默认隐藏，可在列表上方显示。
        事件增量只有字节位置与摘要，本视图不会自动读取其正文。
      </p>
      <form
        className="live-search-form"
        aria-label="搜索历史投影"
        onSubmit={(event) => {
          event.preventDefault();
          void search();
        }}
      >
        <label htmlFor="live-projection-query">搜索投影正文</label>
        <input
          id="live-projection-query"
          type="search"
          value={query}
          maxLength={256}
          placeholder="输入关键词，只搜索已上传的投影"
          onChange={(event) => {
            const value = event.target.value;
            if (!value.trim()) {
              resetSearch();
              return;
            }
            // Editing is a new search identity; a reply for the old query must
            // not reappear after clearing or replacing the input.
            searchRequest.current++;
            setQuery(value);
            setSearchedQuery("");
            setHits([]);
            setSearchBusy(false);
            setSearchError("");
          }}
        />
        <button type="submit" disabled={searchBusy}>
          {searchBusy ? "正在搜索…" : "搜索"}
        </button>
        {(query || searchedQuery) && (
          <button type="button" onClick={resetSearch}>
            清除搜索
          </button>
        )}
      </form>
      {searchedQuery && (
        <section className="live-search-results" aria-label="投影搜索结果">
          <h3>投影搜索结果 · 仅实时投影</h3>
          <p className="live-hint">
            查询“{searchedQuery}” · 每次最多返回 {SEARCH_LIMIT}{" "}
            条已上传投影的命中。
            这是有限结果，不表示全会话已搜完；不包含未上传内容或事件增量正文。
            清除搜索可回到原顺序列表，不会用命中序号推进分页游标。
          </p>
          {searchError ? (
            <p className="banner error" role="alert">
              {searchError}
            </p>
          ) : searchBusy ? (
            <p role="status">正在搜索历史投影…</p>
          ) : hits.length === 0 ? (
            <p className="panel-hint" role="status">
              未找到匹配的已上传投影正文。
            </p>
          ) : (
            <>
              <p className="live-hint" role="status">
                本次返回 {hits.length} 条有限命中。
              </p>
              <ol className="live-messages" data-testid="live-search-hits">
                {hits.map((item) => (
                  <li
                    className="live-message"
                    data-testid="live-search-hit"
                    key={item.seq}
                  >
                    <div className="live-message-meta">
                      <span>#{item.seq}</span>
                      <span>generation {item.generation}</span>
                      <span title={item.copyId}>copy {short(item.copyId)}</span>
                    </div>
                    {item.projection?.messages?.map((message, index) => (
                      <LiveMessageView message={message} key={index} />
                    ))}
                    <details className="live-provenance">
                      <summary>命中来源</summary>
                      <dl>
                        <div>
                          <dt>copy</dt>
                          <dd>{item.copyId}</dd>
                        </div>
                        <div>
                          <dt>batch</dt>
                          <dd>{item.batchId}</dd>
                        </div>
                        <div>
                          <dt>manifest</dt>
                          <dd>{item.manifestSha256}</dd>
                        </div>
                      </dl>
                    </details>
                  </li>
                ))}
              </ol>
            </>
          )}
        </section>
      )}
      <section aria-label="顺序投影列表" hidden={!!searchedQuery}>
        {items.length > 0 && (
          <p className="live-source">
            来源：
            {generations
              .map((generation) => `generation ${generation}`)
              .join("、")}
            {copies.length > 0
              ? ` · copy ${copies.map((copy) => short(copy)).join("、")}`
              : ""}
          </p>
        )}
        {!loading && items.length > 0 && (
          <div className="live-empty-summary">
            <span>
              本页 {items.length} 条记录：{visibleCount} 条有正文，{emptyCount}{" "}
              条无正文（非消息事件）。
            </span>
            {emptyCount > 0 && (
              <button
                type="button"
                data-testid="live-empty-toggle"
                onClick={() => setShowEmpty((value) => !value)}
              >
                {showEmpty ? "隐藏无正文记录" : "显示无正文记录"}（{emptyCount}
                ）
              </button>
            )}
          </div>
        )}
        {error && (
          <p className="banner error" role="alert">
            {error}
          </p>
        )}
        {loading ? (
          <p className="loading">正在读取历史投影…</p>
        ) : items.length === 0 ? (
          <p className="panel-hint">
            暂无历史投影内容。Runner 尚未上传投影，或该会话还没有可投影的正文。
          </p>
        ) : (
          <ol className="live-messages" data-testid="live-messages">
            {items.map((item) => {
              if (emptyRecord(item) && !showEmpty) return null;
              return (
                <li
                  className="live-message"
                  data-testid="live-message"
                  key={item.seq}
                >
                  <div className="live-message-meta">
                    <span>#{item.seq}</span>
                    <span>generation {item.generation}</span>
                    <span title={item.copyId}>copy {short(item.copyId)}</span>
                  </div>
                  {item.projection?.omitted ? (
                    <p className="live-omitted" data-testid="live-omitted">
                      记录过长，仅保留位置与哈希，未上传正文。
                    </p>
                  ) : item.projection?.messages?.length ? (
                    shouldFoldBatch(item) ? (
                      <details className="live-batch" data-testid="live-batch">
                        <summary>
                          展开 {item.projection.messages.length} 条消息 ·{" "}
                          {itemText(item).length} 字
                        </summary>
                        {item.projection.messages.map((message, index) => (
                          <LiveMessageView message={message} key={index} />
                        ))}
                      </details>
                    ) : (
                      item.projection.messages.map((message, index) => (
                        <LiveMessageView message={message} key={index} />
                      ))
                    )
                  ) : (
                    <p className="live-empty-record">{emptyRecordText(item)}</p>
                  )}
                  {item.projection && (
                    <details className="live-provenance">
                      <summary>来源</summary>
                      <dl>
                        <div>
                          <dt>generation</dt>
                          <dd>{item.generation}</dd>
                        </div>
                        <div>
                          <dt>copy</dt>
                          <dd>{item.copyId}</dd>
                        </div>
                        <div>
                          <dt>batch</dt>
                          <dd>{item.batchId}</dd>
                        </div>
                        <div>
                          <dt>manifest</dt>
                          <dd>{item.manifestSha256}</dd>
                        </div>
                        <div>
                          <dt>原生范围</dt>
                          <dd>
                            {item.projection.offset}–{item.projection.endOffset}{" "}
                            B
                          </dd>
                        </div>
                        <div>
                          <dt>记录哈希</dt>
                          <dd>{item.projection.rawHash}</dd>
                        </div>
                      </dl>
                    </details>
                  )}
                </li>
              );
            })}
          </ol>
        )}
        {!loading && items.length > 0 && visibleCount === 0 && !showEmpty && (
          <p className="panel-hint">
            当前页没有带正文的投影记录；{emptyCount}{" "}
            条无正文记录已隐藏，可点击上方按钮查看其位置与哈希。
          </p>
        )}
        {!loading && items.length > 0 && (
          <div className="live-footer">
            {hasMore ? (
              <>
                <p className="live-hint" role="status">
                  按时间顺序从最早一条开始，每次加载 {PAGE}{" "}
                  条；后续记录尚未读取，刷新暂不追加。
                </p>
                <button
                  className="live-more"
                  disabled={busy}
                  onClick={() => void loadMore()}
                >
                  {busy ? "正在加载…" : "加载更多"}
                </button>
              </>
            ) : (
              <p className="live-hint" role="status">
                {busy ? "正在刷新…" : "已读取到最新位置；刷新只追加新记录。"}
              </p>
            )}
          </div>
        )}
      </section>
    </section>
  );
}
