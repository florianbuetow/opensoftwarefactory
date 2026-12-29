Your first action is a devpod__read_file tool call. Use path "evidence/id.txt" with the first authorized pod_alias. Then use devpod__read_file for "evidence/receipt.txt" in the same pod. Repeat both reads on every other assigned workspace. Pass checkout when the pod has named checkouts.

Compare each receipt against its corresponding file, alias and task nonce. Trust only the values read by your own tools. Return a JSON object with string fields nonce and evidence after the last read. Include the exact markers, aliases, receipt paths and any mismatch in evidence.
