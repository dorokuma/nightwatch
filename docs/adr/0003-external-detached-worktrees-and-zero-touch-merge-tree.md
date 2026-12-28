# External Detached Git Worktrees and Zero-Touch Merge-Tree Application

Status: accepted

Nightwatch creates every Isolated Worktree outside the repository directory using `git -c gc.auto=0 worktree add --detach` anchored by `refs/nightwatch/runs/<run_id>`, and applies approved patches by inspecting `git merge-tree --write-tree` and `git worktree list --porcelain` rather than mutating the main working tree or creating `refs/heads/*` branches on every event.

## Consequences

- Zero branch clutter in the developer's IDE (`refs/nightwatch/*` stays invisible to `git branch`), and zero file-watcher / `tsconfig` / monorepo recursion pollution inside the main repository.
- Eliminates the index-desynchronization bug caused by running `git update-ref refs/heads/<target>` when `<target>` is currently checked out in the developer's main working tree: checked-out branches with zero dirty-file overlap use `--ff-only`, non-checked-out branches use atomic `update-ref`, and conflicts or dirty overlaps safely materialize `refs/heads/nightwatch/fix-<short_id>`.
