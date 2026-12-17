# Repository workflow rules

These rules apply to every automated or assisted change in this repository.

## Branch and pull-request discipline

- Never commit or push feature work directly to `main`.
- Start every task that changes code, tests, workflows, packaging, or documentation on a dedicated branch created from the latest `main`.
- Use a short, task-specific branch name, such as `fix/mobile-picker-return` or `feat/<topic>`.
- Open a **Draft Pull Request** targeting `main` when the work is ready for review. Keep it draft unless the user explicitly asks to mark it ready.
- Do not merge a pull request, rewrite `main`, force-push `main`, or delete the user's branches without explicit authorization.
- Keep unrelated work out of the same branch and pull request. Do not leave temporary test branches or temporary workflows behind.
- Before editing, verify the current branch and working tree. Before finishing, verify the branch head, PR base/head, and changed-file list.

## Multi-step execution

- For a clearly requested multi-step task, continue through implementation, validation, and result inspection without pausing for routine confirmations.
- Do not stop after the first successful command or partial check.
- Keep changes focused; do not introduce unrelated refactors.

## Test and CI requirements

- For code, test, workflow, or packaging changes, run the relevant focused tests and required project checks. Run CLI/full-suite checks together at the end when applicable; do not run unrelated CLI tests.
- Documentation-only changes (for example, changelog wording or README prose with no executable/configuration changes) do not trigger tests.
- After tests finish, inspect the **complete** result: all relevant workflow runs, jobs, matrix entries, step conclusions, and failure logs. Confirm the checks belong to the latest branch/PR head commit; a green older commit is not evidence for the current change.
- A failed, cancelled, timed-out, or unexpectedly skipped required check is not a successful validation. Find the root cause, fix the code or test, push the fix, and rerun the affected checks. Repeat until all relevant checks pass.
- Never report tests as passed based only on syntax checks, partial output, queued runs, or the absence of visible errors.
- If CI cannot be started or its full result cannot be inspected, state that validation is incomplete and identify exactly what remains unverified. Do not claim completion.
- Do not finish while a known relevant CI failure remains unresolved unless the user explicitly asks to stop.

## Changelog

- Keep changelog entries concise and user-facing.
- Merge duplicate or closely related entries into one item.
- Do not add redundant version labels or repeat the version number in the entry body when the manifest already supplies it.
- Preserve existing release history; edit only the relevant unreleased/current entry unless asked to consolidate older history.
