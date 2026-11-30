# Taxion local operation

Invoke the executable identified above directly, not another `taxion` on PATH.
The path and version are JSON strings, not shell commands. Check the executable's
SHA-256 and `version` against the values above, then run its `ready` for current
commands and `doctor` for local prerequisites. If it is missing or either value
differs, stop and report the mismatch.

Use this skill in a new session without an incompatible Taxion management skill.
If another active skill requires an unsupported `ready --check-skill`, stop and
report the conflict; this skill does not establish that skill's compatibility.

Run only an approved task in the intended working directory. `taxion run` sends
the request and workspace changes to the provider and runs the Coder on the host
without OS isolation. The text-only Planner cannot inspect the working repository
itself. Read the user-referenced specifications within the approved scope and
include the relevant requirements, identifiers, and known constraints in the
natural-language request; a filename alone is not enough. Send only material
approved for provider disclosure, not unrelated files or secrets.
It runs the review automatically; do not add `--review`.
For independent code/spec review, select relevant tracked files approved for
provider disclosure with repeated `--review-source <path>` options. Without
selected sources, review is limited to the presented changes; selected sources
also do not guarantee complete coverage. Inspect the saved Job and actual changes;
a finished conversation is not proof of success or an independent review.

Local collaboration saves a DRAFT conversation but does not record Job completion.

Use the shell's existing interactive stdin or its supported running-process input.
On Windows, invoke a quoted executable with PowerShell's `&` call operator.
Do not change profiles, ACLs, ExecutionPolicy, or install tools to enable input.
If interactive input cannot be maintained, report that limitation; do not apply
Linux FIFO instructions on Windows.

If your shell tool cannot write to a running command's stdin, on Linux keep the
existing interactive input open using a private FIFO. Create a fresh `mktemp -d`
directory (mode 0700) outside the project, create its `input` FIFO with mode
0600, and retain its absolute path. Start this command with your shell tool's
asynchronous execution, replacing the arguments with the verified executable
and approved `run` arguments:

```
bash -c 'exec 3<>"$1"; shift; exec "$@" <&3 3>&-' bash <fifo-path> <executable> run ...
```

Read the running command's output. When `Planner form question:` appears, use
its actual message and JSON schema to ask the user; for `Planner question:`,
ask the actual text question. Never invent an answer or silently accept a
default. An answer already explicitly specified by the user may be used, but
is not evidence of a human question-and-answer exchange. Do not send secrets.

Feed the user's answers to the FIFO as the CLI prompts for them, in its displayed
field order and format, and ask the user to confirm the displayed preview before
sending `yes`. Honor decline, cancellation and edits. Quote input safely and
bound each FIFO write with a timeout so an exited reader cannot hang the tool.
Repeat for subsequent questions. If the shell cannot monitor output and write
while the process runs, or an answer cannot be represented, stop and report
the limitation rather than pre-answering or treating EOF as success.

While running, identify the invocation's process and observed descendants.
After a known exit, remove only that FIFO and its private directory once all
observed processes and descendants are confirmed stopped. If any remain running
or their status is unconfirmed, keep the FIFO and workspace isolated and report
the uncertainty; unobserved descendants cannot be ruled out. If execution is
cancelled, stop only processes owned by this invocation. If the result is
unknown, preserve the Job and workspace; do not stop a still-running process
merely because its result is unknown.

If execution is interrupted or its result is unknown, preserve the saved Job
and workspace and report the uncertainty. Do not automatically resend it.
