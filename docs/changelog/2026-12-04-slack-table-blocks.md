# Summary

A markdown table pasted into a Slack message now reaches the agent. Slack keeps the typed words in `text` and a `rich_text` block, and puts the table in a separate `table` block that `text` leaves out. The renderer had no case for `table`, so the agent got only the words around the table.

# Design

`renderBlock` renders a `table` block as a markdown table, with the first row as the header, the way Slack shows a pasted table. The `rich_text` rule is unchanged: when `text` is present it still stands in for `rich_text`, and the table renders after it like any other non-rich_text block.

| Cell | Rendered as |
|---|---|
| `rich_text` | Its sections rendered as elsewhere, so a mention stays `<@U…>` |
| `raw_text` | Its text |
| `raw_number` | Its `text` when set, otherwise the value |
| `null` | Empty |

Each cell is kept to one line, and a `|` inside a cell is escaped so it can't split a column. A short row is padded to the widest row.
