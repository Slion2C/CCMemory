# 仓库内置的 Matt Pocock 技能

本仓库把 [mattpocock/skills](https://github.com/mattpocock/skills) 的技能以源码形式收录在 `.claude/skills/`，随仓库版本化。

## 来源与位置

- 上游：`https://github.com/mattpocock/skills`
- 收录时间：2026-10-31，共 38 个技能
- 运行位置：`.claude/skills/<技能名>/SKILL.md`
- 技能必须是 `.claude/skills/` 的**直接子目录**。多余的层级不会被发现。

## 更新方式

上游新版本先同步到本机 `~/.agents/skills/`，再重新复制。复制时必须解引用符号链接（本机个人级技能是符号链接，Windows 下 `core.symlinks=false`，直接 `cp` 会把链接存成坏文件）：

```bash
for s in ask-matt claude-handoff code-review ...; do
  cp -rL "$HOME/.agents/skills/$s" ".claude/skills/$s"
done
```

复制后执行 `git status` / `git diff` 检查变更再提交。

## 已收录技能

| 上游分类 | 技能 |
| --- | --- |
| engineering (18) | `ask-matt` `code-review` `codebase-design` `diagnosing-bugs` `domain-modeling` `grill-with-docs` `implement` `improve-codebase-architecture` `prototype` `research` `resolving-merge-conflicts` `setup-matt-pocock-skills` `tdd` `to-spec` `to-tickets` `triage` `wayfinder` `wizard` |
| in-progress (9) | `claude-handoff` `implement-spec` `loop-me` `pr` `retro` `setup-ts-deep-modules` `writing-beats` `writing-fragments` `writing-shape` |
| misc (4) | `git-guardrails-claude-code` `migrate-to-shoehorn` `scaffold-exercises` `setup-pre-commit` |
| productivity (7) | `grill-me` `grilling` `handoff` `teach` `to-questionnaire` `wait-what` `writing-for-agents` |

## 重要：个人级优先于项目级

Claude Code 的技能解析顺序是 Enterprise → Personal → Project。如果本机 `~/.claude/skills/` 里存在同名技能，**运行的是个人级那份**，仓库里的副本不会生效。

想让本机也跑仓库版本，需要二选一：

- 删除 `~/.claude/skills/` 下的同名链接（源文件在 `~/.agents/skills/`，删除后可恢复）；或
- 在个人 `settings.json` 中用 `skillOverrides` 把同名技能设为 `off`。

## 配置约定

依赖本仓库 `docs/agents/` 的配置：

- 问题跟踪：[issue-tracker.md](issue-tracker.md)
- Triage 标签：[triage-labels.md](triage-labels.md)
- 领域文档：[domain.md](domain.md)
