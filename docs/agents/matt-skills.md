# 仓库内置的 Matt Pocock 技能

本仓库把 [mattpocock/skills](https://github.com/mattpocock/skills) 的技能以源码形式收录在 `.claude/skills/`，随仓库版本化。

## 来源与位置

- 上游：`https://github.com/mattpocock/skills`
- 收录时间：2026-10-31，最近同步 2026-10-31，对应上游 commit `a496f55`
- 上游技能共 38 个，仓库另有 1 个上游已删除的 `resolving-merge-conflicts`（见下）
- 运行位置：`.claude/skills/<技能名>/SKILL.md`
- 技能必须是 `.claude/skills/` 的**直接子目录**。多余的层级不会被发现。

## 更新方式

本机用 Skills CLI 管理，`~/.agents/skills/` 是真实文件，`~/.claude/skills/` 是符号链接。

1. 更新个人级技能：

   ```bash
   npx -y skills update -g -y
   ```

   安装上游新增技能：`npx -y skills add mattpocock/skills -s <技能名> -g -y`。
   该命令偶尔会超过 5 分钟被超时打断，但此时更新通常已写入，重新比对即可确认。

2. 比对并同步到仓库。必须解引用符号链接（Windows 下 `core.symlinks=false`，直接 `cp` 会把链接存成坏文件），并先删除旧目录，避免残留上游已删改的文件：

   ```bash
   for d in /tmp/matt-upstream/skills/*/*/; do
     name=$(basename "$d")
     rm -rf ".claude/skills/$name"
     cp -rL "$HOME/.agents/skills/$name" ".claude/skills/$name"
   done
   ```

3. `git status` / `git diff` 检查后提交。

## 上游已删除的技能

`resolving-merge-conflicts` 于上游 2026-09-24（`daa01d8`，说明为 "No longer needed"）删除，没有替代技能。本机 CLI 在非交互模式下跳过了删除，因此仓库仍保留该目录。

## 已收录技能

| 上游分类 | 技能 |
| --- | --- |
| engineering (20) | `ask-matt` `code-review` `codebase-design` `diagnosing-bugs` `domain-modeling` `grill-with-docs` `implement` `implement-spec` `improve-codebase-architecture` `pr` `prototype` `research` `retro` `setup-matt-pocock-skills` `tdd` `to-spec` `to-tickets` `triage` `wayfinder` `wizard` |
| in-progress (7) | `chief-of-staff` `claude-handoff` `loop-me` `setup-ts-deep-modules` `writing-beats` `writing-fragments` `writing-shape` |
| misc (4) | `git-guardrails-claude-code` `migrate-to-shoehorn` `scaffold-exercises` `setup-pre-commit` |
| productivity (7) | `grill-me` `grilling` `handoff` `teach` `to-questionnaire` `wait-what` `writing-for-agents` |
| 已弃用（仅仓库保留） | `resolving-merge-conflicts` |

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
