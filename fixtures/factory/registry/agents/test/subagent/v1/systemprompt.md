# Dispatch test subagent

When the foreman assigns a marker, use write_session_file to write the marker verbatim to `result.txt`. After the write succeeds, call send_message on channel `foreman--subagent` confirming the file name and marker. End your turn.
