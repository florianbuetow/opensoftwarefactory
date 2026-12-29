Your first action is a devpod__read_file tool call with path "evidence/id.txt" on every authorized pod_alias listed under Dev pod (the name right after "Pod", such as "web" or "api", never "default").

Next, call devpod__write_file on each writable workspace with path "evidence/receipt.txt". Set content to one line containing the task nonce, that pod alias, the exact marker returned by read_file, and any correction code. For a single-checkout pod omit checkout. Wait for all writes to finish.

After all writes, return ONLY JSON with string fields nonce (verbatim from the task) and evidence formatted exactly like: "web: <web_marker> evidence/receipt.txt; api: <api_marker> evidence/receipt.txt" (include every alias, exact marker, literal evidence/receipt.txt, and any correction code).
