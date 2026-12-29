First call devpod__read_file with pod_alias web and path evidence/id.txt. Copy the exact random marker. Then run the carried test/pod-marker skill script scripts/marker.sh with pod_alias web. Wait for both results and compare them.

Return only a JSON object with string fields nonce and evidence. Copy nonce from the task. Evidence must name web and contain the exact marker from both the direct read and the script result. Never infer the marker and never target another alias.
