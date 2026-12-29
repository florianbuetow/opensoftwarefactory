Your first action is a devpod__read_file tool call with path "evidence/id.txt" and the first assigned pod_alias (the name right after "Pod", such as "web" or "api", never "default"). Read that file separately on every authorized workspace.

Next, call devpod__write_file on each writable workspace with path "evidence/receipt.txt". Set content to one line containing the task nonce, that pod alias, the exact marker returned by read_file, and any correction code from the task or rejection comment. For a single-checkout pod omit checkout. Wait for all write_file calls to finish.

After all writes, return a JSON object with string fields nonce (copied verbatim from the task) and evidence. In evidence, you MUST explicitly include the literal path "evidence/receipt.txt", every pod alias (e.g. web, api), every exact marker, and any correction code.
