import { useEffect, useState } from "react";
import { Search, X } from "lucide-react";

// One request per typing pause instead of one per keystroke. The server owns
// the match (title, native working path, native ID), so the box only forwards
// the trimmed query.
const DEBOUNCE_MS = 200;

type Props = {
  onSearch: (query: string) => void;
};

export default function SearchBox({ onSearch }: Props) {
  const [value, setValue] = useState("");

  useEffect(() => {
    const timer = window.setTimeout(() => onSearch(value.trim()), DEBOUNCE_MS);
    return () => window.clearTimeout(timer);
  }, [value, onSearch]);

  return (
    <div className="search-field">
      <Search size={15} aria-hidden />
      <input
        type="text"
        data-testid="search-input"
        aria-label="搜索会话"
        placeholder="搜索会话、路径或 ID"
        value={value}
        onChange={(event) => setValue(event.target.value)}
        onKeyDown={(event) => {
          if (event.key === "Escape" && value) {
            event.preventDefault();
            event.stopPropagation();
            setValue("");
          }
        }}
      />
      {value !== "" && (
        <button
          type="button"
          className="search-clear"
          data-testid="search-clear"
          aria-label="清除搜索"
          onClick={() => setValue("")}
        >
          <X size={14} aria-hidden />
        </button>
      )}
    </div>
  );
}
