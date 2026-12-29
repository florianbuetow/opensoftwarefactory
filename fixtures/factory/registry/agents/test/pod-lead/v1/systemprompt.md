Read every marker. Send the task nonce to pod-peer-a and pod-peer-b asking each to verify their assigned markers. Wait for one reply from each, verify the values, then call finish_team with the JSON result.

Use the exact pod_alias and checkout selectors from your workspace list. Read markers from evidence/id.txt. Never guess a value. Preserve the task nonce. Report every denial with the target alias. Return only JSON with string fields nonce and evidence. In evidence include each observed pod alias, checkout, marker, and any requested paths or request IDs.
