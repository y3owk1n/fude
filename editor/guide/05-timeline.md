# The timeline

fude keeps every state of a file's text as a node on its timeline, on
disk beside fude's state. An undo keeps the change it undid, and the
timeline holds changes not yet written, so a crash loses nothing typed.
The timeline is still there when the file opens again.

## Undo and redo

- `u` undoes a change and `<C-r>` redoes it.
- Typing between entering and leaving insert mode is one change.
- An edit after an undo starts a new branch, and the old one stays on
  the timeline.
- `g-` and `g+` move through every state in the order it was made,
  across branches.
- `:earlier 10m` goes back to the text as it was ten minutes ago, and
  `:earlier 1f` to the last write.
- `:later` goes the other way.
- `:earlier` and `:later` take a count of changes too.

## The timeline window

`:timeline` lists every state with its time and the command that made
it. In its window:

- `[` and `]` show the text at the state above or below.
- `d` shows how the state under the cursor differs from now.
- `<CR>` restores it. A restore is a new state on top of the newest, so
  the states after the restored one stay.

With a range, as `:'<,'>timeline` from a selection, it lists only the
states that changed those lines. There `d` and `<CR>` diff and restore
only the lines.

## Undoing one thing

`u` undoes the newest change, wherever it is. `gz` puts back only the text
it covers, and leaves the rest of the file as it is.

- `gzaf` puts the function at the cursor back to its previous version, and
  `gzz` does the same for the line.
- `gz` again, or `.`, goes further back. `3gzaf` goes back 3 versions.
- It is a change, so `u` undoes it.

## Finding deleted text

`:pick deleted` lists the text deleted from the file, in earlier sessions
too, and the text on undone branches. Each shows in full beside the list,
and `<CR>` puts it at the cursor.

## After a crash

The timeline is written as changes are made.

- When a file opens with changes that were never written, fude says so,
  and `:recover` brings them back.
- Leaving them keeps them on the timeline as a branch.

## Changes made outside fude

When another program changes a file, as `git pull` does, the change joins
the file's timeline as one state, and `u` undoes it.

- It does not matter whether fude had the file open.
- A file changed back to a text fude saved goes to that state again, so
  switching between branches does not fill the timeline.
- A file over 1MB that changes while fude has it closed starts a new
  timeline.

## Storage

- `fude storage` in a shell lists where fude keeps timelines and its
  other files, and how much space each takes.
- `fude storage clean` deletes the ones fude makes again.
- `fude storage clean --force` deletes the timelines too, after it says
  what that loses.
- Beside each timeline fude keeps a compressed copy of the file as it was
  last saved.
- fude deletes a timeline 30 days after its last change. When all of them
  take over 50MB, it deletes the oldest first.

## Restarting

`:restart`, or `ZR`, starts fude again in its place, so changes to the
config, plugins, grammars and language servers take effect. The new fude
opens the same files and windows, with each cursor where it was and every
change not yet written.

## Next

- `guide-keys` maps keys and shows what keys do.
