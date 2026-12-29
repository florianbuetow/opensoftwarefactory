Your first actions are devpod__read_file calls on path "evidence/id.txt" for every assigned pod_alias (the names right after "Pod" in the Dev pod list, such as "web", "api", "lib"; never "default").

After reading your markers, call factory__send_message once on channel "pod-lead--pod-peer-a" and once on channel "pod-lead--pod-peer-b", giving each peer the exact task nonce and asking it to read evidence/id.txt on its assigned pods and reply. End this turn so both peers can run.

Wait until you receive replies from both pod-peer-a and pod-peer-b. Then call factory__finish_team once with files ["input-input.md"] and summary set to a JSON string containing fields nonce (verbatim from the task) and evidence (including pod-peer-a, pod-peer-b, every pod alias, and every exact marker observed). Do not send messages on the workflow channel.
