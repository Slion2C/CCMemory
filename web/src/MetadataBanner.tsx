/**
 * Warning banner shown while metadata.json cannot be read or parsed. The
 * server keeps serving the read-only catalog and refuses metadata writes, so
 * this banner only has to explain the state and how to recover.
 */
export default function MetadataBanner({ message }: { message: string }) {
  if (!message) return null;
  return (
    <div
      className="banner metadata-error"
      role="alert"
      data-testid="metadata-banner"
    >
      <strong>管理属性暂不可保存</strong>
      <p>{message}</p>
      <p>原生会话目录仍可正常浏览；修复或移走该文件后会自动恢复保存。</p>
    </div>
  );
}
