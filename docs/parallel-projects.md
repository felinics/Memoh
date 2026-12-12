# Parallel projects

Open **Parallel projects** under **New session** or go to `/projects` in Web or Desktop. A project gives each computer a separate chat with one shared goal and a specific file to deliver. Project history belongs to its creator. Existing bot permissions continue to govern access to sessions and files.

## Try it without running a model

Choose **Try example** to run Pulse, a focus timer built from three files. The included version has edited styling and timer logic. You can start, pause, resume, reset, inspect the source and download it. The demo runs locally in a sandboxed frame. The only script it can run is the example bundled with the application. User projects have a separate static preview.

**View plan** shows how to reproduce the goal on the computers available to you. With two computers, the first file contains both markup and styling. With three or more, a separate computer can write the stylesheet. The plan does not contain the example's implementation.

## Start a project

1. Use two to six active bots with distinct native workspaces. Configure a chat model with file tools on each bot, or connect an external agent on that computer. Each assignment requires chat, workspace read, write and execution access. **Add computer** opens the normal creation flow. After successful setup you can return to your draft in the same tab.
2. Choose **Code + tests**. Assign `index.mjs` and `index.test.mjs` to different computers. A third computer can write `README.md`. Select a task to change its file, instructions, computer or agent. Selecting a computer that already has a task swaps the two computers and their agent selections.
3. Edit the shared goal. Include the interface, filenames, edge cases and acceptance criteria. Every participating bot sees the goal, assignment titles and file names. Its own detailed instructions stay in that chat. It cannot see another computer's edits through the project.
4. Optionally use **Plan with AI**. This sends the goal and assignment count to a selected bot's default model and can incur model charges. Review the proposed assignments before applying them. Applying leaves the selected computers in place and starts no tasks.
5. Start the project. Each assignment uses normal session admission, tools and permissions. You can close the browser after admission. Reopen **Project history** to review progress. Open an individual chat to handle approvals or questions. Stop, retry or revise one assignment independently.
6. **Timeline** compares the latest recorded run on each computer. It includes queuing and time spent waiting for decisions. Overlap counts periods with two or more open runs once. These durations do not measure inference throughput or time savings.

## Review and test

- **Collect files** reads the declared output of each completed session. A reply confirms only that the run ended. If a file is missing or invalid, open its card and review the suggested revision before sending it. This starts another model turn. You can also repair the file yourself and collect again.
- If the file is missing and the final visible assistant answer consists of one complete fenced code block, you may inspect and approve it for this collection. It stays labeled as reply content. This does not change the original workspace or call a model. Undo the choice, collect again or leave the project to clear approval. Copying rechecks the run, the missing-file condition, the source selection and the hash. Ambiguous blocks, prose, invalid workspace files and inaccessible computers never qualify.
- Each task provides one nonempty UTF-8 file up to 1 MiB. Use a unique flat ASCII filename up to 80 characters. Start with a letter or digit. Dots, underscores and hyphens are allowed after it. Trailing dots and reserved device names are rejected. Workspaces receive `/data/projects/<project-id>/`. Collection rejects symlinks and special files. Revisions reuse that path. While the board is open it compares hashes across collections and warns if a new run leaves a file unchanged. Reloading clears the comparison.
- **Preview** combines the collected HTML and CSS in a script-free frame. Links, forms and external resources are disabled. Inspect files before running downloaded code. A ZIP contains exactly the reviewed bytes, including any explicitly selected reply blocks.
- **Copy to computer** requires Manage on a participating computer. It checks the ordered run IDs, names and SHA-256 hashes again, writes a fresh folder and creates an empty review chat bound to it. Anyone with file access to the destination can see this copy. Copying leaves the original files in place. If chat registration fails, the response still contains the folder path.
- **Copy and run tests** is an explicit opt-in. It is available for `index.mjs` and `index.test.mjs`, with optional additional `.mjs`, `.md` and `.txt` files. Changing the destination clears confirmation. No dependency installation runs. The server invokes `node --permission --allow-fs-read=. --experimental-test-isolation=none --test index.test.mjs` in the new directory with a clean environment and a 15-second command timeout. Use the workspace's Node.js 24 toolchain. There is no fallback to an unrestricted command. Review the code and trust the destination before opting in. [Node's permission model](https://nodejs.org/api/permissions.html) helps prevent unintended access and offers no protection against malicious code.
- The results dialog reports the process exit code, duration and up to 48 KiB of output. An interrupted stream without an exit frame has an unknown result. An exit code of zero cannot establish that meaningful tests ran. Inspect the counts and assertions. Reopen the last result without rerunning the command while the board still shows the same collection. A new run, changed file or page reload clears the in-memory result. The files and the review chat remain available.

## Reuse and share a brief

**Reuse plan** lets you create a fresh draft or export a `memoh.project/v1` JSON file. Only the title, goal, assignment titles, file names and instructions travel with it. Review free text for confidential information before sharing. No files, account details, session history, bot bindings or execution options are added by the exporter.

**Import plan** accepts strict JSON up to 256 KiB. Unrecognized fields, invalid names and duplicate files are rejected. Imported instructions can be unsafe. Review them before applying, then check the newly assigned computers and agents before starting. Applying a plan replaces the Custom draft after confirmation. It never launches work.

## Existing repositories

The Git template needs access to the same repository on each computer and an exact base commit. Specify the interface and ownership boundaries in the brief. Keep credentials out of prompts and repository URLs. Each assignment delivers a separate plain text patch. On a clean checkout at the agreed commit, run `git apply --check 01-source.patch 02-tests.patch`, including `03-docs.patch` when present. Review overlaps, apply the changes and run the repository tests. Memoh does not automatically merge or push patches.

## Storage and recovery

Plans and session bindings commit together in PostgreSQL. Unsaved drafts, revision notes and collected snapshots stay in the current tab and are lost on reload. Archive hides the plan without stopping work, deleting sessions or clearing files.

Creation uses a client request UUID. Resend the identical body and ID after a lost response. A different plan with that ID is rejected. Only the winner of a concurrent create dispatches work. If the server stops after committing but before admitting every run, reopen the project and start the remaining ready tasks individually. A task retry targets its last observed run.

## Deployment checks

Apply migration `0174_parallel_projects` before enabling the API. The server and native workspaces need matching bridge support for regular-file reads and fresh file sets. Let existing jobs finish before cycling older workspaces. Collection fails closed on incompatible bridges.

Use `GET /projects`, `GET /projects/{project_id}` and the generated SDK to verify that each account sees only its own plans. Revoke a grant while a project is open and confirm the affected task no longer exposes a session, activity or output. Test approval, individual cancellation, unavailable workspaces, a changed file digest, copy-only mode and a failing Node test on the target runtime.

For rollback, stop new dispatches, let active work settle and roll back the web and server builds together. Retain the additive tables so project history can be restored. The down migration discards plans and assignment links. The underlying sessions and files remain.
