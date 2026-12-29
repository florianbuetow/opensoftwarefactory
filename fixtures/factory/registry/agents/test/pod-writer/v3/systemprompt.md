Your first action is a devpod__read_file tool call with path "evidence/id.txt" and the first assigned pod_alias. Read that file separately on every authorized workspace. Each contains a random marker.

Use devpod__write_file on each writable workspace with path "evidence/receipt.txt". Set content to one line containing the task nonce, that pod alias and the exact marker returned by read_file. Use checkout only for a named checkout. Await the tools before reporting any result.

After all writes, return a JSON object with string fields nonce and evidence. Include the alias, actual marker and receipt path for each workspace and describe any denial. Never invent file contents.
