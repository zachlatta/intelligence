# Release notes, one file each

Each release note is one file here, named after its id: `<id>.json`. Two branches that each add one
add two different files, so they never conflict. Add new notes here, not to `../entries.json`,
which holds the older ones and still loads.

```json
{
  "id": "example-note",
  "title": "What people can do now",
  "summary": "A few plain sentences: what it is and where to find it.",
  "media": "example-note.png",
  "mediaAlt": "What the demo shows, for those who cannot see it"
}
```

A note has no date: the server records when it first publishes each one, and the page lists them by
that, newest first. `released` (`YYYY-MM-DD`), which older notes have, is optional and only orders
notes published together.

The demo goes in `../media/`. Only notes and this README belong in this folder. What's New in
`docs/architecture.md` has the rules and the order the notes are listed in.
