---
title: See where the time went
sidebar_label: Where the time went
sidebar_position: 3
description: "The Timeline pane shows what the agent and its subagents were doing, and which calls were slowest."
---

# See where the time went

## Open the timeline

When a session feels slow, the **Timeline** shows why: whether the time went to the model, to tools, to subagents or to waiting on you. `T` opens it from Sessions, Events or Detail. It has a row for the main agent, a row under it for each subagent, and a row for each host that the session sent requests to. The legend under the chart says what each color means. At the right of each agent row are its model time, its tool time and its output tokens per second.

`w` changes the window: the whole session, or its last 5 minutes, hour or 24 hours when the session is longer than that. `←` and `→` pick a moment, and the line under the chart lists the tools that ran then and how long each one took. `Enter` opens Events at that moment's first tool.

![The Timeline pane: the main agent, its two subagents, and the hosts that the session sent requests to](../assets/walkthrough/timeline.png)

## Sort by slowest call

You can sort the events by any column, which is a quick way to find the slowest or the most expensive calls. For example, to sort by duration, you open the column picker with `c`, move to `DURATION` and press `s`. The picker lists every column and what it shows, including the columns that do not fit on the screen, and it can also hide or show them.

![The column picker over the Events pane](../assets/walkthrough/column-picker.png)

The slowest calls then come first, and the footer shows `[sort: DURATION▼]`.

![The Events pane sorted by duration, with the sort circled in the footer](../assets/walkthrough/sort-duration.png)

