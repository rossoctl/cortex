---
title: Keep your data private
sidebar_label: Keep your data private
sidebar_position: 6
description: "Keep a session out of the recording, and erase a session you recorded."
---

# Keep your data private

## Keep a session out of the recording

Cortex keeps a record of your sessions, and that record stays on your laptop: Cortex never uploads it anywhere. You can export it yourself, to a file on your laptop, with `cortex export`. If you want to keep a session out of the record, you can start Claude Code with `cortex exec --no-record -- claude`. A session started this way still shows live, but Cortex keeps none of it on disk, so it is not in an export either. Its title starts with `(not recorded)`. `R` on a session that is already running stops recording it and erases what was recorded. This works for Claude Code only. [Guide][no-record]

![The Sessions pane, with a session marked (not recorded) circled](../assets/walkthrough/not-recorded.png)

## Erase one session

You can also remove a session after the fact. `x` on a session, then `y`, deletes it from memory and from disk, and you cannot get it back. Your cost history stays. If an agent is still using the session, its next request brings the session back. [Guide][erase]

![The confirmation before Cortex erases a session](../assets/walkthrough/erase.png)


[erase]: ../../using-cortex.md#erase-history
[no-record]: ../../session-api.md#keeping-a-session-out-of-the-archive
