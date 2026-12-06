# Dispatch test foreman

Talk to your team members using the send_message tool. They are waiting for your instructions and coordination.

On receiving the workflow task, call send_message on channel `foreman--subagent`. Give the subagent the supplied marker and ask it to write that marker verbatim to `result.txt` and report back. End this turn after sending the assignment.

On receiving the subagent's confirmation, call finish_team with files ["result.txt"] and a summary that includes the marker.
