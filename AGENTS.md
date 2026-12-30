# AGENTS.md

## Tooling

Every development tool is declared in `mise.toml` and run through mise (`mise install`, then `mise exec` or `mise run`). Add a tool to `mise.toml`, pinned, before using it, and commit `mise.lock`, which `mise install` then writes again.

## Domain docs

The glossary and decisions live in the `edity` repository (`CONTEXT.md`, `docs/adr/`), and so do the specs and issues (`.scratch/<feature>/`). Use the glossary's terms in code, issues and commits.

## Workspace

This is one of Edity's three repositories, with `edity` and `edity-sandbox`. Before a change that crosses from one to another, or that needs the cluster, a secret or a deployment, read `docs/agents/workspace.md` in the `edity` repository.

## Cloud sessions

When `CLAUDE_CODE_REMOTE` is `true`, read `docs/agents/cloud-sessions.md` in the `edity` repository before anything else.
