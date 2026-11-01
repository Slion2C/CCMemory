import { useState } from "react";
import { api, type AuthStatus } from "./api";

type Props = {
  onLoggedIn: (status: AuthStatus) => void;
};

/** Hub login. The dialog cannot be dismissed: an unauthenticated hub has no catalog. */
export default function LoginDialog({ onLoggedIn }: Props) {
  const [value, setValue] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  const submit = async () => {
    const text = value.trim();
    if (!text) {
      setError("请填写管理口令或访问令牌");
      return;
    }
    setBusy(true);
    setError("");
    const body = text.startsWith("ars_")
      ? { token: text }
      : { password: text };
    try {
      onLoggedIn(await api<AuthStatus>("/auth/login", "POST", body));
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : "登录失败");
    } finally {
      setBusy(false);
    }
  };

  return (
    <div
      className="new-session-dialog login-dialog"
      role="dialog"
      aria-modal="true"
      aria-labelledby="login-title"
    >
      <div className="new-session-head">
        <div>
          <h2 id="login-title">登录 Hub</h2>
          <p>
            管理口令登录后可管理全部仓库与设备。以 ars_
            开头的访问令牌只拥有签发时限定的仓库范围。
          </p>
        </div>
      </div>
      <form
        className="new-session-form"
        onSubmit={(event) => {
          event.preventDefault();
          void submit();
        }}
      >
        <label>
          管理口令或访问令牌
          <input
            type="password"
            autoComplete="current-password"
            value={value}
            autoFocus
            onChange={(event) => setValue(event.target.value)}
          />
        </label>
        {error && (
          <p className="banner error" role="alert">
            {error}
          </p>
        )}
        <button className="primary" type="submit" disabled={busy}>
          {busy ? "正在登录…" : "登录"}
        </button>
      </form>
    </div>
  );
}
